package database

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jeongSeungha/cloudinfra/internal/apierr"
	"github.com/jeongSeungha/cloudinfra/internal/config"
	"github.com/jeongSeungha/cloudinfra/internal/control"
)

// Maria is the MariaDB engine: 사용자 DB 하나가 스키마 하나와 전용 계정 하나다.
// 사용자 SQL은 그 전용 계정으로 실행한다. 남의 DB를 못 보게 막는 일은 MariaDB의 권한이 한다.
// 관리 계정은 DB와 계정을 만들고 지울 때, 권한을 바꿀 때, 시간이 지난 질의를 끊을 때만 쓴다.
type Maria struct {
	admin   *sql.DB
	cfg     *mysql.Config
	dataDir string    // 이 노드에서 보이는 MariaDB의 데이터 폴더. 없으면 크기를 MariaDB에 물어본다
	ctl     *mariaCtl // 서비스 전용 MariaDB일 때만 있다. 복제와 주 노드 교체를 맡는다

	// stmtTime은 DB 전용 계정에 거는 한 문장의 실행 시간 상한(초)이다. 0이면 걸지 않는다.
	// 직접 접속한 클라이언트에게도 걸리는 제한이라 계정에 둔다. HTTP API의 제한 시간은 따로 더 짧게 건다.
	stmtTime int
	// tlsCert가 있으면 이 MariaDB는 암호화한 접속을 받고, 직접 접속 계정은 암호화한 접속만 된다.
	tlsCert string
	tlsSeen time.Time // 마지막으로 읽어 들인 인증서 파일의 수정 시각
	// onDenied는 직접 접속의 로그인이 거절될 때마다 불린다 (주소와 시도한 계정 이름). MariaDB의 기록에서 읽는다.
	onDenied func(ip, user string)
	logFile  string // MariaDB의 기록 파일
	logAt    int64  // 여기까지 읽었다. -1이면 아직 읽기 시작하지 않았다

	mu     sync.Mutex
	narrow map[string]bool // DB id → 쓰기 권한을 거둔 상태인지. 없으면 아직 모른다
}

// 평소의 권한과, 크기 한도를 넘었을 때 남기는 권한. 넘었을 때는 읽고 지우는 것만 된다.
const (
	grantsFull   = "SELECT, INSERT, UPDATE, DELETE, CREATE, DROP, ALTER, INDEX, CREATE VIEW, SHOW VIEW"
	grantsNarrow = "SELECT, DELETE, DROP"
)

// OpenMaria는 관리 계정으로 MariaDB에 접속한다. dsn의 형식은 "계정:비밀번호@tcp(주소:포트)/" 또는 "계정@unix(소켓 경로)/"다.
func OpenMaria(dsn, dataDir string) (*Maria, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, errors.New("MARIADB_DSN을 읽을 수 없습니다") // 비밀번호가 들어 있으므로 원래 오류를 그대로 내보내지 않는다
	}
	cfg.DBName = ""
	cfg.MultiStatements = false
	cfg.InterpolateParams = false
	conn, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	admin := sql.OpenDB(conn)
	admin.SetMaxOpenConns(4)
	admin.SetConnMaxIdleTime(time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var version string
	if err := admin.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version); err != nil {
		admin.Close()
		return nil, errors.New("MariaDB에 접속하지 못했습니다: " + scrub(err))
	}
	if dataDir == "" {
		_ = admin.QueryRowContext(ctx, "SELECT @@datadir").Scan(&dataDir)
	}
	if st, err := os.Stat(dataDir); err != nil || !st.IsDir() {
		dataDir = ""
	}
	return &Maria{admin: admin, cfg: cfg, dataDir: dataDir, narrow: map[string]bool{}}, nil
}

// Close는 역할 맞추기를 멈추고 연결을 닫는다. 서비스 전용 MariaDB의 프로세스는 띄운 쪽이 내린다.
func (m *Maria) Close() {
	if m.ctl != nil {
		m.ctl.close()
		return
	}
	m.admin.Close()
}

// scrub은 오류 글에서 접속 정보가 새지 않게 MariaDB가 준 번호와 글만 남긴다.
func scrub(err error) string {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return "오류 " + strconv.Itoa(int(me.Number))
	}
	return "연결 오류"
}

// 스키마와 계정의 이름은 서버가 만든 id로만 조립한다. id는 16자리 16진수라 SQL에 그대로 넣어도 안전하다.
func schema(id string) string { return "t_" + id }
func user(id string) string   { return "u_" + id }

func (m *Maria) exec(ctx context.Context, q string) error {
	_, err := m.admin.ExecContext(ctx, q)
	return err
}

func (m *Maria) create(d *control.Database) error {
	if !idRe.MatchString(d.ID) || !hexRe.MatchString(d.Secret) {
		return errors.New("bad id")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if m.ctl != nil {
		m.ctl.createMu.Lock()
		defer m.ctl.createMu.Unlock()
		if err := m.ctl.writable(ctx); err != nil {
			return err
		}
	}
	steps := []string{
		"CREATE DATABASE `" + schema(d.ID) + "` CHARACTER SET utf8mb4",
		// Secret도 서버가 만든 16진수다
		"CREATE USER " + m.at(user(d.ID)) + " IDENTIFIED BY '" + d.Secret + "' WITH MAX_USER_CONNECTIONS 8 MAX_STATEMENT_TIME " + strconv.Itoa(m.stmtTime),
		"GRANT " + grantsFull + " ON `" + schema(d.ID) + "`.* TO " + m.at(user(d.ID)),
	}
	for _, q := range steps {
		if err := m.exec(ctx, q); err != nil {
			m.remove(d.ID)
			return errors.New("MariaDB에 데이터베이스를 만들지 못했습니다: " + scrub(err))
		}
	}
	m.mu.Lock()
	m.narrow[d.ID] = false
	m.mu.Unlock()
	return nil
}

// at은 계정을 SQL에 쓰는 꼴('이름'@'주소')로 돌려준다.
// 내부 계정(u_<id>)은 서비스가 이 기기 안에서 소켓으로만 쓴다. 서비스 전용 MariaDB에서는 'localhost'로 만들어
// 밖에서는 비밀번호를 알아도 붙지 못하게 한다. 사용자가 정한 직접 접속 계정은 어디서든 붙는다 ('%').
// 직접 접속 계정의 이름은 u_로 시작할 수 없으므로 이름만으로 가린다.
func (m *Maria) at(name string) string {
	if m.ctl != nil && strings.HasPrefix(name, "u_") {
		return "'" + name + "'@'localhost'"
	}
	return "'" + name + "'@'%'"
}

// dropUser는 계정을 지우는 문장이다. 내부 계정은 예전에 '%'로 만든 것이 남아 있을 수 있어 둘 다 지운다.
func (m *Maria) dropUser(name string) string {
	q := "DROP USER IF EXISTS '" + name + "'@'%'"
	if strings.HasPrefix(name, "u_") {
		q += ", '" + name + "'@'localhost'"
	}
	return q
}

// localize는 예전에 어디서든 붙을 수 있게('%') 만든 내부 계정을 이 기기 안에서만 붙게 바꾼다.
func (m *Maria) localize(ctx context.Context) {
	if m.ctl == nil || !m.primary() || m.ctl.writable(ctx) != nil {
		return
	}
	rows, err := m.admin.QueryContext(ctx, "SELECT User FROM mysql.user WHERE User LIKE 'u\\_%' AND Host = '%'")
	if err != nil {
		return
	}
	var users []string
	for rows.Next() {
		var u string
		if rows.Scan(&u) == nil && loginRe.MatchString(u) {
			users = append(users, u)
		}
	}
	rows.Close()
	for _, u := range users {
		if err := m.exec(ctx, "RENAME USER '"+u+"'@'%' TO '"+u+"'@'localhost'"); err != nil {
			log.Printf("mariadb: 내부 계정 %s를 이 기기 안으로 좁히지 못했습니다: %v", u, scrub(err))
			continue
		}
		// 밖에서 이 계정으로 붙어 있던 연결을 끊는다. 서비스의 연결도 끊기지만 다음 질의에서 다시 붙는다.
		m.kickUser(ctx, u)
	}
}

// accounts는 이 DB에 권한이 있는 MariaDB 계정들이다: 내부 계정(u_<id>)과, 사용자가 정한 직접 접속 계정이 있으면 그것.
// 기록이 아니라 MariaDB에 묻는다. 권한을 거두거나 연결을 끊을 때 빠뜨리는 계정이 없어야 하기 때문이다.
func (m *Maria) accounts(ctx context.Context, id string) []string {
	out := []string{user(id)}
	rows, err := m.admin.QueryContext(ctx, "SELECT User FROM mysql.db WHERE Db = ? AND Host IN ('%', 'localhost')", schema(id))
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var u string
		if rows.Scan(&u) == nil && u != user(id) && loginRe.MatchString(u) {
			out = append(out, u)
		}
	}
	return out
}

// nativeHash는 MariaDB가 계정에 저장하는 비밀번호 해시다 (mysql_native_password).
// 해시를 만들어 넘기므로 사용자가 정한 비밀번호의 글자가 SQL 문장에 들어가지 않고, 복제 기록에도 원문이 남지 않는다.
func nativeHash(password string) string {
	one := sha1.Sum([]byte(password))
	two := sha1.Sum(one[:])
	return "*" + strings.ToUpper(hex.EncodeToString(two[:]))
}

// setLogin은 이 DB의 직접 접속 계정을 name과 password로 맞춘다. old는 지금 계정의 이름이다 (없으면 "").
// 이름이 같으면 비밀번호만 바꾸고, 다르면 새 계정을 만든 뒤 옛 계정을 지운다. 옛 비밀번호나 옛 계정으로 열린 연결은 끊는다.
func (m *Maria) setLogin(ctx context.Context, id, old, name, password string) error {
	if !idRe.MatchString(id) || !loginRe.MatchString(name) || (old != "" && !loginRe.MatchString(old)) {
		return errors.New("bad id")
	}
	if m.ctl != nil {
		m.ctl.createMu.Lock()
		defer m.ctl.createMu.Unlock()
		// 이 문장들도 복제된다. 복제본이 없을 때 하면 그 답을 기다리며 멈춘다.
		if err := m.ctl.writable(ctx); err != nil {
			return err
		}
	}
	who := "'" + name + "'@'%'"
	auth := " IDENTIFIED VIA mysql_native_password USING '" + nativeHash(password) + "'"
	if name == old {
		// 여기서는 REQUIRE를 붙이지 않는다. 붙이지 않으면 지금 걸린 것이 그대로 남는다.
		if err := m.exec(ctx, "ALTER USER "+who+auth); err != nil {
			return errors.New("비밀번호를 바꾸지 못했습니다: " + scrub(err))
		}
		m.kickUser(ctx, name)
		return nil
	}
	if m.tlsCert != "" {
		auth += " REQUIRE SSL"
	}
	if err := m.exec(ctx, "CREATE USER "+who+auth+" WITH MAX_USER_CONNECTIONS 8 MAX_STATEMENT_TIME "+strconv.Itoa(m.stmtTime)); err != nil {
		var me *mysql.MySQLError
		if errors.As(err, &me) && me.Number == 1396 {
			// 이 서버의 다른 DB가 쓰는 이름이다. MariaDB의 계정 이름은 서버 전체에서 하나다.
			return apierr.New(409, "login_taken", "이미 쓰이고 있는 계정 이름입니다. 다른 이름을 정하세요.")
		}
		return errors.New("계정을 만들지 못했습니다: " + scrub(err))
	}
	m.mu.Lock()
	grants := grantsFull
	if m.narrow[id] {
		grants = grantsNarrow
	}
	m.mu.Unlock()
	if err := m.exec(ctx, "GRANT "+grants+" ON `"+schema(id)+"`.* TO "+who); err != nil {
		_ = m.exec(ctx, "DROP USER IF EXISTS "+who)
		return errors.New("계정에 권한을 주지 못했습니다: " + scrub(err))
	}
	if old != "" {
		_ = m.exec(ctx, "DROP USER IF EXISTS '"+old+"'@'%'")
		m.kickUser(ctx, old)
	}
	return nil
}

// dropLogin은 직접 접속 계정을 지우고 그 계정으로 열린 연결을 끊는다.
func (m *Maria) dropLogin(ctx context.Context, name string) error {
	if !loginRe.MatchString(name) {
		return errors.New("bad id")
	}
	if m.ctl != nil {
		m.ctl.createMu.Lock()
		defer m.ctl.createMu.Unlock()
		if err := m.ctl.writable(ctx); err != nil {
			return err
		}
	}
	if err := m.exec(ctx, m.dropUser(name)); err != nil {
		return errors.New("계정을 지우지 못했습니다: " + scrub(err))
	}
	m.kickUser(ctx, name)
	return nil
}

func (m *Maria) remove(id string) {
	if !idRe.MatchString(id) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if m.ctl != nil {
		m.ctl.createMu.Lock()
		defer m.ctl.createMu.Unlock()
	}
	for _, u := range m.accounts(ctx, id) {
		_ = m.exec(ctx, m.dropUser(u))
		m.kickUser(ctx, u)
	}
	_ = m.exec(ctx, "DROP DATABASE IF EXISTS `"+schema(id)+"`")
	m.mu.Lock()
	delete(m.narrow, id)
	m.mu.Unlock()
}

// kick은 이 DB의 계정으로 열려 있는 연결을 모두 끊는다.
// 권한을 거두기 전에 열린 연결은 거둔 뒤에도 계속 쓸 수 있어서, 권한을 바꾼 뒤에는 끊어야 한다.
func (m *Maria) kick(ctx context.Context, id string) {
	for _, u := range m.accounts(ctx, id) {
		m.kickUser(ctx, u)
	}
}

// kickUser는 MariaDB 계정 하나로 열려 있는 연결을 모두 끊는다.
func (m *Maria) kickUser(ctx context.Context, name string) {
	rows, err := m.admin.QueryContext(ctx, "SELECT ID FROM information_schema.PROCESSLIST WHERE USER = ?", name)
	if err != nil {
		return
	}
	var ids []int64
	for rows.Next() {
		var n int64
		if rows.Scan(&n) == nil {
			ids = append(ids, n)
		}
	}
	rows.Close()
	for _, n := range ids {
		_ = m.exec(ctx, "KILL "+strconv.FormatInt(n, 10))
	}
}

// bytes는 DB가 디스크에서 차지하는 크기다. MariaDB가 알려 주는 크기는 쓴 직후에 맞지 않아서
// 데이터 폴더가 보이면 파일을 직접 잰다.
func (m *Maria) bytes(id string) int64 {
	if !idRe.MatchString(id) {
		return 0
	}
	if m.dataDir != "" {
		entries, err := os.ReadDir(filepath.Join(m.dataDir, schema(id)))
		if err != nil {
			return 0
		}
		var total int64
		for _, e := range entries {
			if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
				total += info.Size()
			}
		}
		return total
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var total sql.NullInt64
	_ = m.admin.QueryRowContext(ctx, "SELECT SUM(DATA_LENGTH + INDEX_LENGTH + DATA_FREE) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ?", schema(id)).Scan(&total)
	return total.Int64
}

// fit은 DB의 크기를 한도와 견주어 권한을 맞춘다: 넘었으면 쓰기 권한을 거두고, 다시 줄었으면 돌려준다.
// 거둔 상태인지를 돌려준다.
func (m *Maria) fit(ctx context.Context, id string, limit int64) bool {
	over := m.bytes(id) > limit
	m.mu.Lock()
	was, known := m.narrow[id]
	m.mu.Unlock()
	if !known {
		// 이 프로세스가 아직 모르는 DB다 (다시 떴거나 방금 주 노드가 됐다). 권한이 지금 어떤지 MariaDB에 묻는다.
		// 이미 맞으면 다시 걸지 않는다: 권한을 거는 문장은 복제되므로, 복제본이 막 죽은 때에 하면 그 답을 기다리며 멈춘다.
		var full, all sql.NullInt64
		if m.admin.QueryRowContext(ctx, "SELECT SUM(Insert_priv = 'Y'), COUNT(*) FROM mysql.db WHERE Db = ? AND Host IN ('%', 'localhost')", schema(id)).Scan(&full, &all) == nil && all.Int64 > 0 {
			if full.Int64 == all.Int64 || full.Int64 == 0 {
				was, known = full.Int64 == 0, true
				m.mu.Lock()
				m.narrow[id] = was
				m.mu.Unlock()
			}
		}
	}
	if known && was == over {
		return over
	}
	// 권한을 바꾸는 문장도 복제된다. 복제본이 없을 때 하면 그 답을 기다리며 멈춘다.
	if m.ctl != nil && m.ctl.writable(ctx) != nil {
		return was
	}
	grants := grantsFull
	if over {
		grants = grantsNarrow
	}
	target := " ON `" + schema(id) + "`.* "
	for _, u := range m.accounts(ctx, id) {
		who := m.at(u)
		if m.exec(ctx, "REVOKE ALL PRIVILEGES"+target+"FROM "+who) != nil || m.exec(ctx, "GRANT "+grants+target+"TO "+who) != nil {
			return was
		}
	}
	if over {
		m.kick(ctx, id)
	}
	m.mu.Lock()
	m.narrow[id] = over
	m.mu.Unlock()
	return over
}

// compact는 지운 자리를 파일에서 실제로 비운다. 쓰기 권한이 없는 사용자는 직접 할 수 없어서
// 한도를 넘은 상태에서는 요청이 끝날 때마다 서버가 대신 한다.
func (m *Maria) compact(ctx context.Context, id string) {
	rows, err := m.admin.QueryContext(ctx, "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'BASE TABLE'", schema(id))
	if err != nil {
		return
	}
	var names []string
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			names = append(names, n)
		}
	}
	rows.Close()
	for _, n := range names {
		if r, err := m.admin.QueryContext(ctx, "OPTIMIZE TABLE `"+schema(id)+"`.`"+strings.ReplaceAll(n, "`", "``")+"`"); err == nil {
			r.Close()
		}
	}
}

func (m *Maria) run(ctx context.Context, d *control.Database, sts []Statement, batch bool, lim config.Limits, timeout func() error) ([]Result, error) {
	// 권한을 맞추는 일은 사용자 질의의 제한 시간과 따로 센다
	adminCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if m.ctl != nil {
		if err := m.ctl.writable(adminCtx); err != nil && !(isNotReplicated(err) && readsOnly(sts)) {
			return nil, err
		}
	}
	narrow := m.fit(adminCtx, d.ID, lim.DatabaseBytes)
	defer func() {
		if m.ctl != nil && m.ctl.writable(adminCtx) != nil {
			return
		}
		if narrow {
			m.compact(adminCtx, d.ID)
		}
		m.fit(adminCtx, d.ID, lim.DatabaseBytes)
	}()

	cfg := m.cfg.Clone()
	cfg.User, cfg.Passwd, cfg.DBName = user(d.ID), d.Secret, schema(d.ID)
	cfg.MaxAllowedPacket = max(1<<20, lim.ValueBytes*2)
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, timeout()
		}
		return nil, apierr.New(503, "engine_unavailable", "MariaDB에 접속하지 못했습니다 (%s).", scrub(err)).WithHeader("Retry-After", "5")
	}
	defer conn.Close()

	// 제한 시간이 지나면 관리 계정으로 그 연결을 끊는다. 클라이언트 쪽에서 연결만 닫으면 서버에서는 질의가 계속 돈다.
	var connID int64
	if err := conn.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&connID); err != nil {
		return nil, m.classify(err, ctx, timeout, narrow)
	}
	done := make(chan struct{})
	killed := make(chan struct{})
	var unacked bool // 끊을 때 그 연결이 복제본의 답을 기다리고 있었다
	go func() {
		defer close(killed)
		select {
		case <-ctx.Done():
			unacked = m.waitingAck(adminCtx, connID)
			_ = m.exec(adminCtx, "KILL "+strconv.FormatInt(connID, 10))
		case <-done:
		}
	}()
	defer func() { close(done); <-killed }()
	// 복제본의 답을 기다리다 끊긴 쓰기는 이 노드에는 남는다. 시간 초과가 아니라 "복제되지 않음"으로 알린다.
	plain := timeout
	timeout = func() error {
		<-killed
		if unacked {
			return apierr.New(503, "not_replicated", "이 노드에는 기록했지만 다른 노드에 복제하지 못했습니다. 다른 노드가 돌아오면 복제됩니다.").WithHeader("Retry-After", "5")
		}
		return plain()
	}

	b := &budget{rows: lim.QueryRows, bytes: lim.QueryResultBytes}
	results := make([]Result, 0, len(sts))
	if !batch {
		r, err := mariaOne(ctx, conn, sts[0], b, lim.ValueBytes)
		if err != nil {
			return nil, m.classify(err, ctx, timeout, narrow)
		}
		return append(results, *r), nil
	}
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return nil, m.classify(err, ctx, timeout, narrow)
	}
	rollback := func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK") }
	for i, st := range sts {
		r, err := mariaOne(ctx, conn, st, b, lim.ValueBytes)
		if err != nil {
			rollback()
			e := m.classify(err, ctx, timeout, narrow)
			var ae *apierr.Error
			if errors.As(e, &ae) {
				ae.Statement = i
			}
			return nil, e
		}
		results = append(results, *r)
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		rollback()
		return nil, m.classify(err, ctx, timeout, narrow)
	}
	return results, nil
}

func mariaParam(i int, p any, maxBytes int) (any, error) {
	switch v := p.(type) {
	case nil, bool, float64:
		return v, nil
	case string:
		if len(v) > maxBytes {
			return nil, apierr.New(413, "query_memory", "params[%d]가 값 크기 한도를 넘었습니다.", i)
		}
		return v, nil
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n, nil
		}
		if f, err := v.Float64(); err == nil {
			return f, nil
		}
		return nil, apierr.New(400, "bad_request", "params[%d]의 숫자를 읽을 수 없습니다.", i)
	case map[string]any:
		s, ok := v["$blob"].(string)
		if !ok || len(v) != 1 {
			return nil, apierr.New(400, "bad_request", "params[%d]는 값이거나 {\"$blob\": \"<base64>\"}여야 합니다.", i)
		}
		data, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return nil, apierr.New(400, "bad_request", "params[%d]의 base64를 읽을 수 없습니다.", i)
		}
		if len(data) > maxBytes {
			return nil, apierr.New(413, "query_memory", "params[%d]가 값 크기 한도를 넘었습니다.", i)
		}
		return data, nil
	}
	return nil, apierr.New(400, "bad_request", "params[%d]는 지원하지 않는 형식입니다.", i)
}

func mariaOne(ctx context.Context, conn *sql.Conn, st Statement, b *budget, maxBytes int) (*Result, error) {
	args := make([]any, len(st.Params))
	for i, p := range st.Params {
		v, err := mariaParam(i, p, maxBytes)
		if err != nil {
			return nil, err
		}
		args[i] = v
	}
	rows, err := conn.QueryContext(ctx, st.SQL, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, err
	}
	cols := len(types)
	res := &Result{Columns: make([]string, cols), Rows: [][]any{}}
	if cols == 0 {
		rows.Close()
		var changes int
		var rowid int64
		if err := conn.QueryRowContext(ctx, "SELECT ROW_COUNT(), LAST_INSERT_ID()").Scan(&changes, &rowid); err != nil {
			return nil, err
		}
		changes = max(changes, 0) // 행을 바꾸지 않는 문장에서는 -1이 나온다
		res.Changes, res.LastInsertRowID = &changes, &rowid
		return res, nil
	}
	raw := make([]sql.RawBytes, cols)
	dest := make([]any, cols)
	for i, t := range types {
		res.Columns[i] = t.Name()
		dest[i] = &raw[i]
	}
	truncated := false
	for rows.Next() {
		if len(res.Rows) >= b.rows || b.bytes < 0 {
			truncated = true
			break
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := make([]any, cols)
		for i, v := range raw {
			row[i] = mariaValue(types[i].DatabaseTypeName(), v)
			b.bytes -= int64(len(v)) + 8
		}
		res.Rows = append(res.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	res.Truncated = &truncated
	return res, nil
}

// mariaValue는 MariaDB가 준 값을 JSON에 넣을 값으로 바꾼다. 정수와 실수는 숫자로, 이진 값은 $blob으로,
// 나머지(글, 날짜, DECIMAL)는 글로 둔다. DECIMAL을 글로 두는 것은 자릿수를 잃지 않기 위해서다.
func mariaValue(kind string, v sql.RawBytes) any {
	if v == nil {
		return nil
	}
	switch strings.TrimPrefix(kind, "UNSIGNED ") {
	case "TINYINT", "SMALLINT", "MEDIUMINT", "INT", "BIGINT", "YEAR":
		if n, err := strconv.ParseInt(string(v), 10, 64); err == nil {
			return n
		}
	case "FLOAT", "DOUBLE":
		if f, err := strconv.ParseFloat(string(v), 64); err == nil {
			return f
		}
	case "BLOB", "TINYBLOB", "MEDIUMBLOB", "LONGBLOB", "BINARY", "VARBINARY", "BIT", "GEOMETRY":
		return map[string]string{"$blob": base64.StdEncoding.EncodeToString(v)}
	}
	return string(v)
}

func (m *Maria) classify(err error, ctx context.Context, timeout func() error, narrow bool) error {
	var ae *apierr.Error
	if errors.As(err, &ae) {
		return ae
	}
	if ctx.Err() != nil {
		return timeout()
	}
	var me *mysql.MySQLError
	if !errors.As(err, &me) {
		// 매개변수 개수가 맞지 않으면 MariaDB에 보내기 전에 드라이버가 거절한다
		if strings.Contains(err.Error(), "expected") && strings.Contains(err.Error(), "arguments") {
			return apierr.New(400, "sql_error", "매개변수 개수가 SQL의 ? 개수와 맞지 않습니다.")
		}
		return apierr.New(503, "engine_unavailable", "MariaDB와의 연결이 끊겼습니다.").WithHeader("Retry-After", "5")
	}
	switch me.Number {
	case 1317, 1969, 3024: // 질의가 중단됐다
		return timeout()
	case 1114: // 표가 가득 찼다
		return apierr.New(413, "database_full", "데이터베이스 용량 한도에 도달했습니다.")
	case 1044, 1142, 1143, 1227, 1370, 1410:
		if narrow {
			return apierr.New(413, "database_full", "데이터베이스 용량 한도에 도달했습니다. 지금은 읽기, DELETE, DROP TABLE만 됩니다.")
		}
		return apierr.New(403, "sql_not_allowed", "허용되지 않는 SQL입니다: %s", me.Message)
	case 1153: // 패킷이 너무 크다
		return apierr.New(413, "query_memory", "질의가 메모리나 값 크기 한도를 넘었습니다.")
	}
	return apierr.New(400, "sql_error", "%s", me.Message)
}
