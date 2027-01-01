package database

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jeongSeungha/cloudinfra/internal/apierr"
	"github.com/jeongSeungha/cloudinfra/internal/control"
	"github.com/jeongSeungha/cloudinfra/internal/database/mariadbd"
	"github.com/jeongSeungha/cloudinfra/internal/listen"
	"github.com/jeongSeungha/cloudinfra/internal/redundancy/replica"
)

// 이 파일은 서비스 전용 MariaDB를 여러 노드에 걸쳐 복제하는 부분이다.
//
// MariaDB의 복제는 DB마다가 아니라 서버 단위다. 그래서 MariaDB 엔진의 DB는 모두 한 노드(주 노드)가 쓰기를 받고,
// 나머지 노드의 MariaDB는 그 노드를 따라가는 복제본이다. 누가 주 노드인지는 합의 저장소의 기록 하나가 정한다.
// 각 노드는 그 기록을 주기적으로 읽어 자기 MariaDB의 역할을 맞춘다.

// MariaPeers는 다른 노드에 닿는 길이다. API 계층이 준다.
type MariaPeers interface {
	// Others는 설정된 다른 노드의 이름을 모두 돌려준다 (꺼진 노드도 포함).
	Others(ctx context.Context) ([]string, error)
	// Alive는 그 노드가 지금 살아 있는지 알려 준다.
	Alive(ctx context.Context, node string) bool
	// Get은 그 노드의 내부 주소로 GET 요청을 보낸다.
	Get(ctx context.Context, node, path string) (io.ReadCloser, error)
}

// MariaCluster는 복제에 필요한 설정이다.
type MariaCluster struct {
	Store  *control.Store
	Peers  MariaPeers
	Host   string        // 다른 노드가 이 노드의 MariaDB에 접속하는 주소
	Secret string        // 클러스터의 공유 비밀. 복제 계정의 비밀번호를 여기서 만든다
	Others int           // 다른 노드의 수. 0이면 혼자 돈다
	Tick   time.Duration // 역할을 맞추는 주기. 0이면 1초

	// Pair는 이중화(노드 2대)일 때 이 노드의 역할이다: "primary"(합의 저장소에서 투표하는 노드), "standby", 아니면 "".
	// 이중화에서는 MariaDB의 주 노드가 늘 투표하는 노드다. 대기 노드는 스스로 주 노드가 되지 않고,
	// 투표하는 노드는 기록이 다른 노드를 가리키면 기다리지 않고 가져온다 (그 노드는 죽었거나 대기 노드로 물러났다).
	Pair string
	// NoRestart가 참이면 죽은 MariaDB를 다시 띄우지 않는다 (테스트가 죽은 상태를 볼 때 쓴다).
	NoRestart bool
}

const (
	pairPrimary = "primary"
	pairStandby = "standby"

	// 복제본의 답을 기다리는 시간 (ms). 평소에는 사실상 끝없이 기다리고 서비스가 끊는다.
	// 혼자 도는 동안에는 바로 넘어간다: MariaDB가 복제 없이 성공으로 답하고, 복제본이 따라잡으면 스스로 다시 기다린다.
	semiWaitForever = "86400000"
	semiWaitSolo    = "50"
)

const replUser = "cluster_repl"

var hostRe = regexp.MustCompile(`^[A-Za-z0-9.\-:]{1,255}$`)

type mariaCtl struct {
	m   *Maria
	srv *mariadbd.Server
	opt MariaCluster

	stop chan struct{}
	done chan struct{}

	// createMu는 DB를 만들고 지우는 일과 통째로 내보내는 일이 겹치지 않게 한다
	createMu sync.Mutex

	mu      sync.Mutex
	role    string // "primary", "replica", 아직 모르면 ""
	epoch   uint64 // 지금 역할이 따르는 기록의 세대
	primary string // 기록에 적힌 주 노드
	missed  int    // 주 노드가 죽은 것으로 보인 횟수 (연속)

	vacant int       // MariaDB의 포트가 비어 있던 횟수 (연속, tick만 쓴다)
	probed time.Time // 그 포트를 마지막으로 확인한 때 (tick만 쓴다)

	restarted time.Time // 죽은 MariaDB를 마지막으로 다시 띄우려 한 때 (tick만 쓴다)

	// 이중화에서 대기 노드가 꺼져 있는 동안 혼자 쓰기를 받는 상태다.
	// soloWant는 바깥(서버)이 알려 준 것이고, solo는 지금 실제로 그렇게 돌고 있는지다.
	// 대기 노드가 돌아와도 복제본으로 다시 붙을 때까지는 solo로 남는다.
	soloWant, solo bool

	// seen은 마지막으로 읽은 주 노드 기록이다. 직접 접속의 중계가 어디로 이을지 여기서 본다.
	seen control.MariaPrimary
}

// OpenManagedMaria는 서비스 전용 MariaDB를 엔진으로 쓴다. 역할 맞추기를 시작하고, 첫 역할이 정해질 때까지 기다린다.
func OpenManagedMaria(srv *mariadbd.Server, opt MariaCluster) (*Maria, error) {
	if opt.Tick == 0 {
		opt.Tick = time.Second
	}
	if !hostRe.MatchString(opt.Host) {
		return nil, errors.New("MariaDB의 주소를 읽을 수 없습니다")
	}
	cfg := mysql.NewConfig()
	cfg.Net, cfg.Addr = "unix", srv.Socket()
	m := &Maria{admin: srv.DB(), cfg: cfg, dataDir: srv.DataDir(), narrow: map[string]bool{}}
	c := &mariaCtl{m: m, srv: srv, opt: opt, stop: make(chan struct{}), done: make(chan struct{})}
	m.ctl = c
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.prepare(ctx); err != nil {
		return nil, err
	}
	go c.loop()
	return m, nil
}

// replPassword는 복제 계정의 비밀번호다. 공유 비밀에서 계산하므로 모든 노드가 같은 값을 얻는다.
func (c *mariaCtl) replPassword() string {
	h := hmac.New(sha256.New, []byte(c.opt.Secret))
	h.Write([]byte("cloudinfra mariadb replication"))
	return hex.EncodeToString(h.Sum(nil))[:40]
}

// quiet는 conn에서 문장들을 변경 기록에 남기지 않고 실행한다. 노드마다 따로 해야 하는 일에 쓴다.
func (c *mariaCtl) quiet(ctx context.Context, stmts ...string) error {
	conn, err := c.m.admin.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "SET SESSION sql_log_bin = 0"); err != nil {
		return err
	}
	// 연결은 풀로 돌아가므로 끝나면 되돌려 놓는다
	defer conn.ExecContext(context.WithoutCancel(ctx), "SET SESSION sql_log_bin = 1")
	for _, q := range stmts {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// prepare는 뜬 직후에 한 번 한다: 이름 없는 계정을 지우고 (전용 계정보다 먼저 맞아 로그인을 가로챈다) 복제 계정을 만든다.
func (c *mariaCtl) prepare(ctx context.Context) error {
	rows, err := c.m.admin.QueryContext(ctx, "SELECT Host FROM mysql.user WHERE User = ''")
	if err != nil {
		return err
	}
	var stmts []string
	for rows.Next() {
		var host string
		if rows.Scan(&host) == nil && hostRe.MatchString(host) {
			stmts = append(stmts, "DROP USER IF EXISTS ''@'"+host+"'")
		}
	}
	rows.Close()
	if c.opt.Others > 0 {
		stmts = append(stmts,
			"CREATE USER IF NOT EXISTS '"+replUser+"'@'%'",
			"ALTER USER '"+replUser+"'@'%' IDENTIFIED BY '"+c.replPassword()+"'",
			"GRANT REPLICATION SLAVE ON *.* TO '"+replUser+"'@'%'")
	}
	return c.quiet(ctx, stmts...)
}

func (c *mariaCtl) close() {
	close(c.stop)
	<-c.done
}

func (c *mariaCtl) loop() {
	defer close(c.done)
	t := time.NewTicker(c.opt.Tick)
	defer t.Stop()
	for {
		c.tick()
		select {
		case <-c.stop:
			return
		case <-t.C:
		}
	}
}

func (c *mariaCtl) state() (role, primary string, epoch uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.role, c.primary, c.epoch
}

func (c *mariaCtl) set(role, primary string, epoch uint64) {
	c.mu.Lock()
	c.role, c.primary, c.epoch, c.missed = role, primary, epoch, 0
	c.mu.Unlock()
}

func (c *mariaCtl) syncedFile() string { return filepath.Join(filepath.Dir(c.srv.DataDir()), "synced") }

// revive는 전용 MariaDB가 죽었을 때 한다 (서비스는 살아 있다).
//
// 이 노드가 주 노드면 기록에 죽었다고 적는다. 다른 노드는 서비스의 "살아 있음"만으로는 이것을 알 수 없다.
// 복제본이 그 표시를 보고 바로 이어받는다. 그러고 나서 MariaDB를 다시 띄운다. 다시 뜨면 tick이 역할을 처음부터 맞춘다:
// 그사이 다른 노드가 이어받았으면 복제본으로 붙고, 아니면 표시를 지우고 다시 주 노드로 돈다.
func (c *mariaCtl) revive() {
	c.mu.Lock()
	first := c.role != "down"
	c.role, c.missed = "down", 0
	c.mu.Unlock()
	self := c.opt.Store.Node()
	if first {
		log.Printf("mariadb: 전용 MariaDB가 죽었습니다. 기록: %s", filepath.Join(filepath.Dir(c.srv.DataDir()), "mariadbd.log"))
	}
	// 이중화에서는 누가 주 노드인지를 서버의 이중화 부분이 정하므로 표시하지 않는다
	if c.opt.Others > 0 && c.opt.Pair == "" {
		if rec, rev, err := c.opt.Store.GetMariaPrimary(); err == nil && rec != nil && rec.Node == self && !rec.Down {
			down := *rec
			down.Down = true
			if won, err := c.opt.Store.SetMariaPrimary(rev, down); err == nil && won {
				log.Printf("mariadb: 이 노드가 주 노드입니다. 다른 노드가 이어받게 기록에 적었습니다")
			}
		}
	}
	if c.opt.NoRestart || time.Since(c.restarted) < 5*time.Second {
		return
	}
	select {
	case <-c.stop:
		return
	default:
	}
	c.restarted = time.Now()
	if err := c.srv.Restart(); err != nil {
		log.Printf("mariadb: 다시 띄우지 못했습니다: %v", err)
		return
	}
	log.Printf("mariadb: 전용 MariaDB를 다시 띄웠습니다")
}

// synced는 이 노드의 MariaDB가 주 노드의 내용을 한 번이라도 온전히 받았는지(또는 주 노드였는지)다.
func (c *mariaCtl) synced() bool { _, err := os.Stat(c.syncedFile()); return err == nil }

// portLost는 MariaDB는 살아 있는데 그 포트에서 아무도 듣지 않는지다. 관리 연결은 유닉스 소켓이라 이것을 알 수 없다.
// MariaDB는 끊긴 포트를 스스로 다시 열지 않는다. 다섯 바퀴마다 확인하고, 비어 있으면 다음 바퀴에 한 번 더 본다.
// 주소가 기기에 없는 동안에는 다시 띄워도 뜨지 못하므로 끊긴 것으로 보지 않고 기다린다.
func (c *mariaCtl) portLost() bool {
	if c.opt.NoRestart || (c.vacant == 0 && time.Since(c.probed) < 5*c.opt.Tick) {
		return false
	}
	c.probed = time.Now()
	if !listen.Free(net.JoinHostPort(c.opt.Host, strconv.Itoa(c.srv.Port()))) {
		c.vacant = 0
		return false
	}
	c.vacant++
	return c.vacant >= 2
}

func (c *mariaCtl) tick() {
	if c.srv.Alive() && c.portLost() {
		log.Printf("mariadb: 전용 MariaDB가 포트 %d에서 접속을 받지 않습니다. 내렸다가 다시 띄웁니다", c.srv.Port())
		c.vacant = 0
		c.srv.Terminate()
	}
	if !c.srv.Alive() {
		c.revive()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	rec, rev, err := c.opt.Store.GetMariaPrimary()
	if err != nil {
		return // 합의 저장소에 닿지 않는다. 지금 역할을 그대로 둔다
	}
	self := c.opt.Store.Node()
	if rec == nil {
		if c.opt.Pair == pairStandby {
			return // 주 노드가 적을 때까지 기다린다
		}
		// 아직 아무도 주 노드가 아니다. 먼저 적는 노드가 된다.
		_, _ = c.opt.Store.SetMariaPrimary(0, control.MariaPrimary{Node: self, Host: c.opt.Host, Port: c.srv.Port(), Epoch: 1})
		rec, rev, err = c.opt.Store.GetMariaPrimary()
		if err != nil || rec == nil {
			return
		}
	}
	c.see(rec)
	role, _, epoch := c.state()
	if c.opt.Pair == pairStandby && rec.Node == self {
		// 주 노드였다가 대기 노드로 물러났다. 새 주 노드가 기록을 가져갈 때까지 쓰기를 받지 않는다.
		if role != "waiting" || epoch != rec.Epoch {
			if err := c.demote(ctx); err == nil {
				c.set("waiting", rec.Node, rec.Epoch)
			}
		}
		return
	}
	// 혼자 도는 노드인데 기록의 주 노드가 다른 노드다: 이중화에서 대기 노드였다가 풀린 노드다. 기록을 가져온다.
	if (c.opt.Pair == pairPrimary || (c.opt.Pair == "" && c.opt.Others == 0)) && rec.Node != self {
		c.takeOver(ctx, rec, rev)
		return
	}
	if rec.Node == self && c.opt.Pair != pairStandby && (rec.Host != c.opt.Host || rec.Port != c.srv.Port()) {
		// 주 노드의 주소가 기록과 다르다. 혼자 돌던 노드(127.0.0.1)를 다른 노드와 묶었거나 기기의 주소가 바뀐 것이다.
		// 기록은 처음 주 노드가 될 때 한 번 적으므로, 그대로 두면 복제본이 옛 주소로 붙으려다 실패한다.
		up := *rec
		up.Host, up.Port = c.opt.Host, c.srv.Port()
		if won, err := c.opt.Store.SetMariaPrimary(rev, up); err != nil || !won {
			return
		}
		log.Printf("mariadb: 주 노드의 주소를 바꿔 적었습니다: %s:%d → %s:%d", rec.Host, rec.Port, up.Host, up.Port)
		rec, rev, err = c.opt.Store.GetMariaPrimary()
		if err != nil || rec == nil {
			return
		}
		c.see(rec)
	}
	if rec.Node == self && rec.Down {
		// 이 노드의 MariaDB가 죽었다가 다시 떴는데 그사이 아무도 이어받지 않았다. 표시를 지운 뒤에 다시 주 노드로 돈다.
		// 지우지 못했으면 다른 노드가 이어받은 것이다. 다음에 그 노드를 따라간다.
		up := *rec
		up.Down = false
		if won, err := c.opt.Store.SetMariaPrimary(rev, up); err != nil || !won {
			return
		}
		rec = &up
		c.see(rec)
	}
	if rec.Node == self {
		c.settleSolo(ctx)
		if role != "primary" || epoch != rec.Epoch {
			if err := c.becomePrimary(ctx, rec); err != nil {
				log.Printf("mariadb: 주 노드가 되지 못했습니다: %v", err)
			}
		}
		return
	}
	if role != "replica" || epoch != rec.Epoch {
		if err := c.follow(ctx, rec); err != nil {
			log.Printf("mariadb: %s를 따라가지 못했습니다: %v", rec.Node, err)
		}
		return
	}
	c.watch(ctx, rec, rev)
}

func (c *mariaCtl) becomePrimary(ctx context.Context, rec *control.MariaPrimary) error {
	semi := "OFF"
	if c.opt.Others > 0 {
		semi = "ON"
	}
	for _, q := range []string{
		"STOP SLAVE",
		"RESET SLAVE ALL",
		"SET GLOBAL rpl_semi_sync_slave_enabled = OFF",
		// 반동기의 주 쪽 설정은 주 노드에만 켠다
		"SET GLOBAL rpl_semi_sync_master_enabled = " + semi,
		"SET GLOBAL read_only = OFF",
	} {
		if err := c.m.exec(ctx, q); err != nil {
			return err
		}
	}
	if err := os.WriteFile(c.syncedFile(), nil, 0o600); err != nil {
		return err
	}
	c.set("primary", rec.Node, rec.Epoch)
	log.Printf("mariadb: 이 노드가 주 노드입니다 (세대 %d)", rec.Epoch)
	return nil
}

// demote는 쓰기를 받지 않게 하고 사용자 연결을 끊는다.
func (c *mariaCtl) demote(ctx context.Context) error {
	for _, q := range []string{"SET GLOBAL read_only = ON", "SET GLOBAL rpl_semi_sync_master_enabled = OFF", "SET GLOBAL rpl_semi_sync_slave_enabled = ON"} {
		if err := c.m.exec(ctx, q); err != nil {
			return err
		}
	}
	rows, err := c.m.admin.QueryContext(ctx, "SELECT ID FROM information_schema.PROCESSLIST WHERE USER LIKE 'u\\_%'")
	if err != nil {
		return err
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
		_ = c.m.exec(ctx, "KILL "+strconv.FormatInt(n, 10))
	}
	return nil
}

func (c *mariaCtl) changeMaster(ctx context.Context, rec *control.MariaPrimary, from string) error {
	if !hostRe.MatchString(rec.Host) {
		return errors.New("주 노드의 주소를 읽을 수 없습니다")
	}
	for _, q := range []string{
		"STOP SLAVE",
		"CHANGE MASTER TO MASTER_HOST = '" + rec.Host + "', MASTER_PORT = " + strconv.Itoa(rec.Port) +
			", MASTER_USER = '" + replUser + "', MASTER_PASSWORD = '" + c.replPassword() +
			"', MASTER_USE_GTID = " + from + ", MASTER_CONNECT_RETRY = 1, MASTER_HEARTBEAT_PERIOD = 2",
		"START SLAVE",
	} {
		if err := c.m.exec(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// follow는 이 노드를 rec의 주 노드를 따라가는 복제본으로 만든다.
func (c *mariaCtl) follow(ctx context.Context, rec *control.MariaPrimary) error {
	if err := c.demote(ctx); err != nil {
		return err
	}
	again := !c.synced()
	if !again {
		// 주 노드였던 노드도 여기로 온다. 새 주 노드에 없는 쓰기를 갖고 있으면 그대로 붙어서는 안 된다.
		// MariaDB는 새 주 노드가 그 뒤로 더 많이 썼을 때만 붙기를 거절한다 (오류 1236). 덜 썼으면 말없이 붙고,
		// 이 노드는 새 주 노드의 쓰기를 건너뛴 채 "따라잡았다"고 보인다. 그래서 붙기 전에 직접 견준다.
		extra, err := c.diverged(ctx, rec)
		if err != nil {
			return err
		}
		if extra != "" {
			log.Printf("mariadb: 이 노드에 %s에는 없는 쓰기가 있습니다 (%s). %s에서 통째로 다시 받습니다.", rec.Node, extra, rec.Node)
			again = true
		}
	}
	if again {
		if err := c.rebuild(ctx, rec); err != nil {
			return err
		}
	} else if err := c.changeMaster(ctx, rec, "current_pos"); err != nil {
		return err
	}
	c.set("replica", rec.Node, rec.Epoch)
	log.Printf("mariadb: %s를 따라갑니다 (세대 %d)", rec.Node, rec.Epoch)
	return nil
}

type slaveStatus struct {
	configured     bool
	ioErr, sqlErr  int
	sqlRunning     bool
	appliedAll     bool // 받은 기록을 끝까지 적용했다
	ioRunningState string
}

func (c *mariaCtl) slaveStatus(ctx context.Context) (slaveStatus, error) {
	var st slaveStatus
	rows, err := c.m.admin.QueryContext(ctx, "SHOW SLAVE STATUS")
	if err != nil {
		return st, err
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	if !rows.Next() {
		return st, rows.Err()
	}
	raw := make([]sql.RawBytes, len(cols))
	dest := make([]any, len(cols))
	for i := range raw {
		dest[i] = &raw[i]
	}
	if err := rows.Scan(dest...); err != nil {
		return st, err
	}
	st.configured = true
	for i, name := range cols {
		v := string(raw[i])
		switch name {
		case "Last_IO_Errno":
			st.ioErr, _ = strconv.Atoi(v)
		case "Last_SQL_Errno":
			st.sqlErr, _ = strconv.Atoi(v)
		case "Slave_SQL_Running":
			st.sqlRunning = v == "Yes"
		case "Slave_IO_Running":
			st.ioRunningState = v
		case "Slave_SQL_Running_State":
			st.appliedAll = strings.Contains(v, "has read all relay log")
		}
	}
	return st, nil
}

const (
	listSchemas = "SELECT SCHEMA_NAME FROM information_schema.SCHEMATA WHERE SCHEMA_NAME LIKE 't\\_%' AND LENGTH(SCHEMA_NAME) = 18"
	// 내부 계정(u_…)과, 사용자 DB에 권한이 있는 계정(사용자가 정한 직접 접속 계정)
	listUsers = "SELECT DISTINCT User FROM mysql.user WHERE Host IN ('%', 'localhost') AND ((User LIKE 'u\\_%' AND LENGTH(User) = 18) OR User IN (SELECT User FROM mysql.db WHERE Db LIKE 't\\_%'))"
)

// ── 엔진이 쓰는 것 ─────────────────────────────────────

// Primary는 MariaDB 엔진의 주 노드 이름이다. 아직 정해지지 않았으면 ""다.
func (m *Maria) Primary() string {
	if m.ctl == nil {
		return ""
	}
	rec, _, err := m.ctl.opt.Store.GetMariaPrimary()
	if err != nil || rec == nil {
		return ""
	}
	return rec.Node
}

// Managed는 서비스 전용 MariaDB를 쓰는지(복제와 주 노드 교체가 되는지)다.
func (m *Maria) Managed() bool { return m.ctl != nil }

func notPrimary() error {
	return apierr.New(503, "node_unavailable", "MariaDB의 주 노드가 바뀌는 중입니다. 잠시 후 다시 시도하세요.").WithHeader("Retry-After", "2")
}

func notReplicated() error {
	return apierr.New(503, "not_replicated", "다른 노드가 복제를 받고 있지 않아 쓰기를 받지 않습니다. 다른 노드가 돌아오면 다시 됩니다.").WithHeader("Retry-After", "5")
}

// isNotReplicated는 err가 "복제본이 없다"는 오류인지다.
func isNotReplicated(err error) bool {
	var ae *apierr.Error
	return errors.As(err, &ae) && ae.Code == "not_replicated"
}

// replicas는 지금 반동기 복제로 붙어 있는 복제본의 수다.
func (c *mariaCtl) replicas(ctx context.Context) int {
	var name string
	var n int
	if err := c.m.admin.QueryRowContext(ctx, "SHOW GLOBAL STATUS LIKE 'Rpl_semi_sync_master_clients'").Scan(&name, &n); err != nil {
		return 0
	}
	return n
}

// writable은 지금 이 노드가 쓰기를 받아도 되는지 본다: 주 노드여야 하고, 여러 노드일 때는 복제본이 하나 이상 붙어 있어야 한다.
// MariaDB는 복제본이 없어도 기다리다 성공으로 넘어갈 수 있으므로 서비스가 먼저 막는다.
func (c *mariaCtl) writable(ctx context.Context) error {
	if role, _, _ := c.state(); role != "primary" {
		return notPrimary()
	}
	if c.opt.Others > 0 && !c.alone() && c.replicas(ctx) == 0 {
		return notReplicated()
	}
	return nil
}

var readOnlyStart = regexp.MustCompile(`(?i)^\s*(select|show|describe|desc|explain|with|values|table)\b`)

// readsOnly는 문장들이 모두 읽기로 보이는지다. 틀려도 안전하다: 읽기로 잘못 본 쓰기는 MariaDB가 복제본의 답을 기다리게 한다.
func readsOnly(sts []Statement) bool {
	for _, st := range sts {
		if !readOnlyStart.MatchString(st.SQL) {
			return false
		}
	}
	return true
}

// waitingAck는 그 연결이 복제본의 답을 기다리고 있는지다.
func (m *Maria) waitingAck(ctx context.Context, connID int64) bool {
	var state sql.NullString
	_ = m.admin.QueryRowContext(ctx, "SELECT STATE FROM information_schema.PROCESSLIST WHERE ID = ?", connID).Scan(&state)
	return strings.Contains(state.String, "semi-sync")
}

// ReplicationOK는 이 노드에서 본 복제가 정상인지다. 운영자에게 보여 줄 때 쓴다. copies는 주 노드에서 받은 Copies의 결과다.
// 주 노드는 따라가는 쪽이 아니므로 Healthy로 볼 수 없다. 대신 모든 복제본이 살아 있고 같은 데까지 따라왔는지를 본다.
func (m *Maria) ReplicationOK(ctx context.Context, copies []replica.CopyStatus) bool {
	c := m.ctl
	if c == nil {
		return false
	}
	if role, _, _ := c.state(); role != "primary" {
		return m.Healthy(ctx)
	}
	return c.synced() && allInSync(copies)
}

// allInSync는 모든 복제본이 살아 있고 주 노드와 같은 데까지 따라왔는지다. 복제본이 없으면 어긋난 것도 없으므로 참이다.
func allInSync(copies []replica.CopyStatus) bool {
	for _, c := range copies {
		if !c.Alive || !c.InSync {
			return false
		}
	}
	return true
}

// Copies는 다른 노드의 MariaDB가 주 노드를 얼마나 따라왔는지 돌려준다.
func (m *Maria) Copies(ctx context.Context) (seq uint64, copies []replica.CopyStatus) {
	copies = []replica.CopyStatus{}
	c := m.ctl
	if c == nil {
		return 0, copies
	}
	var pos string
	_ = m.admin.QueryRowContext(ctx, "SELECT @@gtid_current_pos").Scan(&pos)
	seq = gtidSeq(pos)
	others, err := c.opt.Peers.Others(ctx)
	if err != nil {
		return seq, copies
	}
	for _, node := range others {
		st := replica.CopyStatus{Node: node, Alive: c.opt.Peers.Alive(ctx, node)}
		if st.Alive {
			if theirs, healthy, ok := c.peerPos(ctx, node, true); ok && healthy {
				st.InSync = theirs >= seq
				st.Identical = st.InSync // 내용을 직접 비교하지는 않는다. 같은 순번까지 오류 없이 적용했다는 뜻이다
			}
		}
		copies = append(copies, st)
	}
	return seq, copies
}
