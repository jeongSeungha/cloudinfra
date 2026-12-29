package database

import (
	"bytes"
	"context"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jeongSeungha/cloudinfra/internal/apierr"
	"github.com/jeongSeungha/cloudinfra/internal/config"
	"github.com/jeongSeungha/cloudinfra/internal/control"
)

// 이 파일은 MariaDB 클라이언트로 직접 붙는 연결(직접 접속)을 위한 부분이다.
// HTTP API의 질의는 서비스가 연결마다 시간을 재고 끊지만, 직접 접속은 서비스를 거치지 않는다.
// 그래서 지켜야 할 제한을 MariaDB의 계정에 걸거나(실행 시간), 주기적으로 살펴 끊는다(복제 대기, 크기).

func (c *mariaCtl) see(rec *control.MariaPrimary) {
	c.mu.Lock()
	c.seen = *rec
	c.mu.Unlock()
}

// Target은 직접 접속을 이어 줄 주 노드 MariaDB의 주소와 그 기록의 세대다. 아직 모르면 ""다.
// 세대가 바뀌면 주 노드가 바뀐 것이므로, 중계는 옛 세대로 이은 연결을 끊는다.
func (m *Maria) Target() (addr string, epoch uint64) {
	if m.ctl == nil {
		return "", 0
	}
	m.ctl.mu.Lock()
	rec := m.ctl.seen
	m.ctl.mu.Unlock()
	if rec.Host == "" || rec.Port == 0 {
		return "", 0
	}
	return net.JoinHostPort(rec.Host, strconv.Itoa(rec.Port)), rec.Epoch
}

// primary는 이 노드가 지금 MariaDB의 주 노드 역할을 하고 있는지다.
func (m *Maria) primary() bool {
	if m.ctl == nil {
		return true // 따로 떠 있는 MariaDB에 붙인 경우는 이 노드가 늘 쓴다
	}
	role, _, _ := m.ctl.state()
	return role == "primary"
}

// limitStatementTime은 실행 시간 상한이 다르게 걸린 DB 전용 계정을 맞춘다.
// 상한을 넣기 전에 만든 계정과 상한 값이 바뀐 경우를 위한 것이다.
func (m *Maria) limitStatementTime(ctx context.Context) {
	if !m.primary() || (m.ctl != nil && m.ctl.writable(ctx) != nil) {
		return
	}
	rows, err := m.admin.QueryContext(ctx, "SELECT User FROM mysql.user WHERE User IN (SELECT User FROM mysql.db WHERE Db LIKE 't\\_%') AND Host IN ('%', 'localhost') AND max_statement_time <> ?", m.stmtTime)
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
		_ = m.exec(ctx, "ALTER USER "+m.at(u)+" WITH MAX_STATEMENT_TIME "+strconv.Itoa(m.stmtTime))
	}
}

// UseTLS는 이 MariaDB가 cert 파일의 인증서로 암호화한 접속을 받는다고 알린다. 직접 접속 계정은 그때부터 암호화한 접속만 된다.
func (m *Maria) UseTLS(cert string) {
	m.tlsCert = cert
	if st, err := os.Stat(cert); err == nil {
		m.tlsSeen = st.ModTime()
	}
}

// TLS는 직접 접속이 암호화되는지다.
func (m *Maria) TLS() bool { return m.tlsCert != "" }

// requireTLS는 암호화 없이도 붙을 수 있는 직접 접속 계정을 암호화한 접속만 되게 바꾼다.
// 암호화를 켜기 전에 만든 계정을 위한 것이다. 내부 계정(u_<id>)은 서비스가 이 기기 안에서만 쓰므로 그대로 둔다.
func (m *Maria) requireTLS(ctx context.Context) {
	if m.tlsCert == "" || !m.primary() || (m.ctl != nil && m.ctl.writable(ctx) != nil) {
		return
	}
	rows, err := m.admin.QueryContext(ctx, "SELECT User FROM mysql.user WHERE User IN (SELECT User FROM mysql.db WHERE Db LIKE 't\\_%') AND Host = '%' AND User NOT LIKE 'u\\_%' AND ssl_type = ''")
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
		if m.exec(ctx, "ALTER USER '"+u+"'@'%' REQUIRE SSL") == nil {
			m.kickUser(ctx, u)
		}
	}
}

// reloadTLS는 인증서 파일이 바뀌었으면 MariaDB가 다시 읽게 한다. 인증서를 갱신해도 서비스를 다시 띄우지 않아도 된다.
// 노드마다 따로 하는 일이라 변경 기록에 남기지 않는다.
func (m *Maria) reloadTLS(ctx context.Context) {
	if m.tlsCert == "" {
		return
	}
	st, err := os.Stat(m.tlsCert)
	if err != nil || st.ModTime().Equal(m.tlsSeen) {
		return
	}
	if _, err := m.admin.ExecContext(ctx, "FLUSH LOCAL SSL"); err != nil {
		log.Printf("mariadb: 새 인증서를 읽지 못했습니다: %v", err)
		return
	}
	m.tlsSeen = st.ModTime()
	log.Printf("mariadb: 인증서를 다시 읽었습니다")
}

// WatchDenied는 직접 접속의 로그인이 거절될 때마다 fn을 부르게 한다. Guard가 돌기 전에 부른다.
// 중계가 클라이언트의 주소를 MariaDB에 알려 주므로 (PROXY 프로토콜), MariaDB의 기록에 진짜 주소가 남는다.
func (m *Maria) WatchDenied(fn func(ip, user string)) {
	m.onDenied = fn
	m.logFile = filepath.Join(filepath.Dir(m.dataDir), "mariadbd.log")
	m.logAt = -1
}

var deniedRe = regexp.MustCompile(`Access denied for user '([^']*)'@'([^']*)'`)

const (
	logReadMax = 1 << 20  // 한 번에 읽는 양
	logKeepMax = 32 << 20 // 기록 파일이 이보다 커지면 비운다. 대입 공격을 받으면 거절한 줄이 끝없이 쌓인다
)

// scanLog는 MariaDB의 기록에서 지난번 뒤로 쌓인 줄을 읽어 거절된 로그인을 알린다.
func (m *Maria) scanLog() {
	if m.onDenied == nil {
		return
	}
	st, err := os.Stat(m.logFile)
	if err != nil {
		return
	}
	if m.logAt < 0 || st.Size() < m.logAt {
		// 처음이면 지금까지의 줄은 건너뛴다. 파일이 줄었으면 비워진 것이다
		if m.logAt < 0 {
			m.logAt = st.Size()
			return
		}
		m.logAt = 0
	}
	if st.Size() == m.logAt {
		return
	}
	f, err := os.Open(m.logFile)
	if err != nil {
		return
	}
	buf := make([]byte, min(st.Size()-m.logAt, logReadMax))
	n, _ := f.ReadAt(buf, m.logAt)
	f.Close()
	buf = buf[:n]
	// 끝이 잘린 줄은 다음에 읽는다. 한 번에 읽는 양보다 긴 줄은 없다고 본다
	if end := bytes.LastIndexByte(buf, '\n'); end >= 0 {
		buf = buf[:end+1]
	} else if int64(n) < logReadMax {
		return
	}
	m.logAt += int64(len(buf))
	for _, found := range deniedRe.FindAllSubmatch(buf, -1) {
		user, host := string(found[1]), string(found[2])
		if host == "localhost" || host == "" {
			continue // 이 기기 안에서 소켓으로 붙은 것이다
		}
		m.onDenied(host, user)
	}
	if m.logAt >= logKeepMax && os.Truncate(m.logFile, 0) == nil {
		m.logAt = 0 // MariaDB는 덧붙이기로 열어 두었으므로 비운 뒤에도 이어서 쓴다
	}
}

// killStuck은 복제본의 답을 wait보다 오래 기다리는 사용자 연결을 끊는다.
// HTTP API의 질의는 서비스가 제한 시간에 끊으므로, 여기에 걸리는 것은 직접 접속이다.
// 끊긴 쓰기는 이 노드에는 기록됐지만 클라이언트는 성공 답을 받지 못한다. 복제본이 돌아오면 복제된다.
func (m *Maria) killStuck(ctx context.Context, wait time.Duration) {
	if wait <= 0 || !m.primary() {
		return
	}
	rows, err := m.admin.QueryContext(ctx, "SELECT ID FROM information_schema.PROCESSLIST WHERE USER IN (SELECT User FROM mysql.db WHERE Db LIKE 't\\_%') AND STATE LIKE '%semi-sync%' AND TIME_MS >= ?", wait.Milliseconds())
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

// ── 서비스가 쓰는 것 ─────────────────────────────────────

// DirectLogin은 DB에 MariaDB 클라이언트로 직접 붙을 때 쓰는 계정이다. 비밀번호는 사용자가 정했고 서버는 원문을 갖고 있지 않다.
type DirectLogin struct {
	User     string `json:"user"` // 아직 정하지 않았으면 ""
	Database string `json:"database"`
}

// 사용자가 쓸 수 없는 계정 이름. 서비스와 MariaDB가 쓰는 이름이다.
var reservedLogins = map[string]bool{"root": true, "mysql": true, "mariadb": true, "public": true, "none": true, replUser: true, "cloudinfra": true}

// checkLogin은 사용자가 정한 계정 이름과 비밀번호가 규칙에 맞는지 본다.
func checkLogin(name, password string) error {
	if !loginRe.MatchString(name) {
		return apierr.New(400, "bad_login", "계정 이름은 소문자로 시작하고 소문자, 숫자, _ 로 3~32자여야 합니다.")
	}
	if reservedLogins[name] || strings.HasPrefix(name, "u_") || strings.HasPrefix(name, "t_") {
		return apierr.New(400, "bad_login", "쓸 수 없는 계정 이름입니다. 다른 이름을 정하세요.")
	}
	if n := utf8.RuneCountInString(password); n < 8 || n > 128 {
		return apierr.New(400, "bad_password", "비밀번호는 8~128자여야 합니다.")
	}
	for _, r := range password {
		if unicode.IsControl(r) {
			return apierr.New(400, "bad_password", "비밀번호에 줄바꿈이나 제어 문자를 넣을 수 없습니다.")
		}
	}
	return nil
}

// direct는 직접 접속을 줄 수 있는 DB인지 보고, 그 DB의 기록을 돌려준다.
func (s *Service) direct(accountID, dbID string) (*control.Database, error) {
	d, err := s.owned(accountID, dbID)
	if err != nil {
		return nil, err
	}
	if !s.ManagedMaria(d) {
		return nil, apierr.New(400, "direct_unavailable", "MariaDB 클라이언트로 직접 붙는 것은 서비스 전용 MariaDB의 DB만 됩니다.")
	}
	return d, nil
}

// DirectAccount는 직접 접속 계정의 이름과 스키마 이름을 돌려준다.
func (s *Service) DirectAccount(accountID, dbID string) (*DirectLogin, error) {
	d, err := s.direct(accountID, dbID)
	if err != nil {
		return nil, err
	}
	return &DirectLogin{User: d.Login, Database: schema(d.ID)}, nil
}

// SetLogin은 직접 접속 계정의 이름과 비밀번호를 사용자가 준 값으로 정한다.
// name을 비우면 지금 이름을 그대로 두고 비밀번호만 바꾼다. 주 노드에서 불러야 한다.
func (s *Service) SetLogin(ctx context.Context, accountID, dbID, name, password string) (*DirectLogin, error) {
	d, err := s.direct(accountID, dbID)
	if err != nil {
		return nil, err
	}
	if name == "" {
		name = d.Login
	}
	if err := checkLogin(name, password); err != nil {
		return nil, err
	}
	unlock := s.lock(dbID)
	defer unlock()
	old := d.Login
	if err := s.maria.setLogin(ctx, d.ID, old, name, password); err != nil {
		return nil, err
	}
	if name != old {
		// MariaDB를 먼저 바꾸고 기록을 고친다. 기록을 못 고치면 새 계정을 지운다 (옛 계정은 이미 없으므로 다시 정해야 한다).
		ok, err := s.store.ChangeDatabase(d.ID, accountID, func(x *control.Database) bool {
			if x.Login != old {
				return false
			}
			x.Login = name
			return true
		})
		if err != nil || !ok {
			_ = s.maria.dropLogin(ctx, name)
			if err == nil {
				err = apierr.New(409, "conflict", "다른 요청이 같은 DB를 바꾸고 있습니다. 다시 시도하세요.")
			}
			return nil, err
		}
	}
	return &DirectLogin{User: name, Database: schema(d.ID)}, nil
}

// DropLogin은 직접 접속 계정을 지운다. 그 뒤로는 다시 정할 때까지 직접 붙을 수 없다. HTTP API는 그대로 된다.
func (s *Service) DropLogin(ctx context.Context, accountID, dbID string) error {
	d, err := s.direct(accountID, dbID)
	if err != nil {
		return err
	}
	if d.Login == "" {
		return nil
	}
	unlock := s.lock(dbID)
	defer unlock()
	if err := s.maria.dropLogin(ctx, d.Login); err != nil {
		return err
	}
	_, err = s.store.ChangeDatabase(d.ID, accountID, func(x *control.Database) bool {
		x.Login = ""
		return true
	})
	return err
}

// Guard는 직접 접속의 제한을 every마다 살피기 시작한다. 서비스 전용 MariaDB에서만 부른다.
func (s *Service) Guard(every time.Duration) {
	if s.maria == nil || s.guardStop != nil {
		return
	}
	if every <= 0 {
		every = 5 * time.Second
	}
	s.guardStop, s.guardDone = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(s.guardDone)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-s.guardStop:
				return
			case <-t.C:
			}
			s.guardOnce()
		}
	}()
}

func (s *Service) guardOnce() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	m := s.maria
	m.killStuck(ctx, s.limits.DirectAckWait)
	m.reloadTLS(ctx)
	m.scanLog()
	if !m.primary() {
		return
	}
	m.localize(ctx)
	m.limitStatementTime(ctx)
	m.requireTLS(ctx)
	// 크기: HTTP API는 요청마다 재지만 직접 접속의 쓰기는 서비스가 모른다. 주기적으로 재서 넘으면 쓰기 권한을 거둔다.
	accounts, err := s.store.ListAccounts()
	if err != nil {
		return
	}
	for _, a := range accounts {
		dbs, err := s.store.ListDatabases(a.ID)
		if err != nil {
			continue
		}
		var own config.Overrides
		if a.Limits != nil {
			own = *a.Limits
		}
		limit := s.limits.For(own).DatabaseBytes
		for _, d := range dbs {
			if EngineOf(&d) == MariaDB {
				m.fit(ctx, d.ID, limit)
			}
		}
	}
}
