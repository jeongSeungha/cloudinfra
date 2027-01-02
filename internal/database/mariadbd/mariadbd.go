// Package mariadbd runs a MariaDB server that belongs to this service: its own data folder, its own port,
// its own configuration file. 기기에 이미 떠 있는 MariaDB와는 서로 건드리지 않는다.
package mariadbd

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Options는 서비스 전용 MariaDB 하나의 설정이다.
type Options struct {
	Dir      string // 데이터와 설정을 두는 폴더
	Bin      string // mariadbd, mariadb-install-db, mariadb, mariadb-dump가 있는 폴더. 비우면 PATH에서 찾는다
	Bind     string // 듣는 주소. 다른 노드가 복제하러 접속한다
	Port     int
	ServerID uint32 // 클러스터 안에서 겹치지 않는 번호
	Repl     bool   // 복제에 필요한 설정(변경 기록, 반동기)을 켠다
	// TLSCert와 TLSKey는 인증서와 개인 키의 파일(PEM)이다. 주면 클라이언트가 암호화해서 붙을 수 있다.
	// 인증서 파일에는 중간 인증서까지 이어 붙어 있어야 한다 (fullchain).
	TLSCert, TLSKey string
	// ProxyFrom은 PROXY 프로토콜의 머리줄을 받아 줄 주소들이다 (proxy-protocol-networks). 직접 접속의 중계가
	// 클라이언트의 진짜 주소를 알려 줄 때 쓴다. 비우면 받지 않는다.
	ProxyFrom string
}

// Server is a running MariaDB.
type Server struct {
	opt    Options
	sock   string
	sockAt string // 소켓을 둔 임시 폴더
	db     *sql.DB

	mu   sync.Mutex // cmd와 done을 지킨다. 다시 띄우면 둘 다 바뀐다
	cmd  *exec.Cmd
	done chan struct{}
}

func (o Options) tool(name string) string {
	if o.Bin != "" {
		return filepath.Join(o.Bin, name)
	}
	return name
}

// Start는 데이터 폴더가 없으면 만들고 MariaDB를 띄운 뒤, 접속될 때까지 기다린다.
func Start(opt Options) (*Server, error) {
	dir, err := filepath.Abs(opt.Dir)
	if err != nil {
		return nil, err
	}
	opt.Dir = dir
	data := filepath.Join(dir, "data")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// MariaDB는 뜰 때 임시 폴더에 남은 임시 표를 지우는데, 다른 MariaDB가 쓰고 있는 것도 가리지 않는다.
	// 기기의 임시 폴더를 같이 쓰면 서로의 임시 표를 지우게 되므로 따로 둔다.
	tmp := filepath.Join(dir, "tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return nil, err
	}
	stopOrphan(filepath.Join(dir, "mariadbd.pid"))
	if _, err := os.Stat(filepath.Join(data, "mysql")); err != nil {
		// 만들다 만 폴더가 있으면 처음부터 다시 만든다
		if err := os.RemoveAll(data); err != nil {
			return nil, err
		}
		install := exec.Command(opt.tool("mariadb-install-db"), "--no-defaults", "--datadir="+data,
			// 관리 계정의 이름을 직접 정해 준다. 주지 않으면 이 도구가 USER에서 읽는데, 서비스 관리자가 띄우면 USER가 없다.
			"--auth-root-authentication-method=socket", "--auth-root-socket-user="+osUser(), "--skip-test-db")
		// 이 도구는 모르는 옵션을 공백에서 잘라 넘기므로, 경로에 공백이 있어도 되게 환경 변수로 준다
		install.Env = append(os.Environ(), "TMPDIR="+tmp)
		out, err := install.CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("MariaDB의 데이터 폴더를 만들지 못했습니다: %v: %s", err, tail(out))
		}
	}
	// 유닉스 소켓의 경로는 100자 남짓까지만 된다. 데이터 폴더가 깊은 곳에 있어도 되게 임시 폴더에 둔다.
	sockAt, err := os.MkdirTemp("", "cim")
	if err != nil {
		return nil, err
	}
	s := &Server{opt: opt, sock: filepath.Join(sockAt, "s"), sockAt: sockAt}
	conf := filepath.Join(dir, "my.cnf")
	if err := os.WriteFile(conf, []byte(s.config(data, tmp)), 0o600); err != nil {
		os.RemoveAll(sockAt)
		return nil, err
	}
	if err := s.launch(); err != nil {
		os.RemoveAll(sockAt)
		return nil, err
	}

	cfg := mysql.NewConfig()
	cfg.Net, cfg.Addr, cfg.User = "unix", s.sock, osUser()
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		s.Stop()
		return nil, err
	}
	s.db = sql.OpenDB(connector)
	s.db.SetMaxOpenConns(8)
	s.db.SetConnMaxIdleTime(time.Minute)
	if err := s.waitUp(); err != nil {
		s.Stop()
		return nil, err
	}
	return s, nil
}

// launch는 mariadbd 프로세스를 띄운다. 설정 파일은 이미 있어야 한다.
func (s *Server) launch() error {
	logFile, err := os.OpenFile(filepath.Join(s.opt.Dir, "mariadbd.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	cmd := exec.Command(s.opt.tool("mariadbd"), "--defaults-file="+filepath.Join(s.opt.Dir, "my.cnf"))
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // 터미널의 Ctrl+C가 MariaDB에 먼저 닿지 않게 한다
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("mariadbd를 띄우지 못했습니다: %v", err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	s.mu.Lock()
	s.cmd, s.done = cmd, done
	s.mu.Unlock()
	return nil
}

// waitUp은 방금 띄운 mariadbd가 접속을 받을 때까지 기다린다.
func (s *Server) waitUp() error {
	_, done := s.proc()
	deadline := time.Now().Add(90 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := s.db.PingContext(ctx)
		cancel()
		if err == nil {
			return nil
		}
		select {
		case <-done:
			return fmt.Errorf("mariadbd가 뜨다가 끝났습니다. 기록: %s", filepath.Join(s.opt.Dir, "mariadbd.log"))
		case <-time.After(200 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return errors.New("mariadbd가 90초 안에 뜨지 않았습니다")
		}
	}
}

func (s *Server) proc() (*exec.Cmd, chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cmd, s.done
}

// Restart는 죽은 mariadbd를 같은 설정과 같은 데이터로 다시 띄운다. 살아 있으면 아무것도 하지 않는다.
// 다시 뜬 MariaDB는 처음 띄울 때처럼 읽기 전용이다. 역할은 부른 쪽이 다시 맞춘다.
func (s *Server) Restart() error {
	if s.Alive() {
		return nil
	}
	stopOrphan(filepath.Join(s.opt.Dir, "mariadbd.pid"))
	if err := os.MkdirAll(s.sockAt, 0o700); err != nil {
		return err
	}
	if err := s.launch(); err != nil {
		return err
	}
	if err := s.waitUp(); err != nil {
		s.Kill()
		return err
	}
	return nil
}

func stopOrphan(pidFile string) {
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		return
	}
	proc, err := os.FindProcess(pid)
	if err != nil || proc.Signal(syscall.Signal(0)) != nil {
		return
	}
	// 그 번호가 정말 mariadbd인지 확인한다. 번호는 다른 프로세스가 다시 쓸 수 있다.
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	if err != nil || !strings.Contains(string(out), "mariadbd") {
		return
	}
	_ = proc.Signal(syscall.SIGTERM)
	for i := 0; i < 300; i++ {
		if proc.Signal(syscall.Signal(0)) != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = proc.Kill()
	time.Sleep(500 * time.Millisecond)
}

// osUser는 이 프로세스를 돌리는 OS 계정의 이름이다. MariaDB의 관리 계정은 데이터 폴더를 만든 OS 계정의 이름으로
// 만들어지고 소켓으로만 붙을 수 있어서, MariaDB가 보는 이름과 같아야 한다.
// Android에서는 Go가 이름을 알아내지 못하고 USER가 없으면 "android"라고 답한다. runit 같은 서비스 관리자는
// USER를 주지 않으므로, 먼저 시스템에 묻는다 (id -un).
func osUser() string {
	if out, err := exec.Command("id", "-un").Output(); err == nil {
		if name := strings.TrimSpace(string(out)); name != "" {
			return name
		}
	}
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	if v := os.Getenv("USER"); v != "" {
		return v
	}
	return "root"
}

// config는 설정 파일의 내용이다. 실행 중에 바꾼 설정은 재시작하면 사라지므로, 늘 같아야 하는 것은 여기에 둔다.
// 읽기 전용으로 뜬다. 주 노드인지는 뜬 뒤에 서비스가 정해 준다.
func (s *Server) config(data, tmp string) string {
	var b strings.Builder
	w := func(k, v string) { b.WriteString(k + "=" + v + "\n") }
	b.WriteString("[mariadbd]\n")
	w("datadir", data)
	w("tmpdir", tmp)
	w("socket", s.sock)
	w("pid-file", filepath.Join(s.opt.Dir, "mariadbd.pid"))
	w("port", strconv.Itoa(s.opt.Port))
	w("bind-address", s.opt.Bind)
	w("skip-name-resolve", "ON")
	w("character-set-server", "utf8mb4")
	w("innodb-buffer-pool-size", "64M")
	w("performance-schema", "OFF")
	w("max-connections", "120")
	// 직접 접속은 모두 중계를 거쳐 들어와 MariaDB에는 한 주소에서 온 것으로 보인다. 로그인 전에 끊긴 접속(포트 검사 등)이
	// 쌓여 그 주소가 막히면 모든 직접 접속이 막히므로 이 상한을 사실상 없앤다. 비밀번호가 틀린 것은 여기에 세지 않는다.
	w("max-connect-errors", "4294967295")
	w("read-only", "ON")
	if s.opt.ProxyFrom != "" {
		w("proxy-protocol-networks", s.opt.ProxyFrom)
	}
	if s.opt.TLSCert != "" {
		w("ssl-cert", s.opt.TLSCert)
		w("ssl-key", s.opt.TLSKey)
		w("tls-version", "TLSv1.2,TLSv1.3")
	}
	// 복제본이었던 데이터로 떠도 서비스가 정하기 전에는 옛 주 노드에 붙지 않는다
	w("skip-slave-start", "ON")
	if s.opt.Repl {
		w("server-id", strconv.FormatUint(uint64(s.opt.ServerID), 10))
		w("log-bin", "binlog")
		w("binlog-format", "ROW")
		w("log-slave-updates", "ON")
		w("gtid-strict-mode", "ON")
		w("binlog-expire-logs-seconds", "259200")
		// 복제본의 답을 받기 전에는 쓰기가 다른 연결에 보이지 않게 한다
		w("rpl-semi-sync-master-wait-point", "AFTER_SYNC")
		// 복제본이 답하지 않으면 복제 없이 성공으로 넘어가지 않고 기다린다. 기다리는 쓰기는 서비스가 끊는다.
		w("rpl-semi-sync-master-timeout", "86400000")
		w("slave-net-timeout", "10")
	}
	return b.String()
}

func tail(out []byte) string {
	out = bytes.TrimSpace(out)
	if len(out) > 600 {
		out = out[len(out)-600:]
	}
	return string(out)
}

// DB는 이 MariaDB에 관리 권한으로 접속한 연결이다. 유닉스 소켓으로만 접속하고 비밀번호가 없다.
func (s *Server) DB() *sql.DB { return s.db }

// Socket은 유닉스 소켓의 경로다.
func (s *Server) Socket() string { return s.sock }

// DataDir는 데이터 폴더다.
func (s *Server) DataDir() string { return filepath.Join(s.opt.Dir, "data") }

// Port는 듣는 포트다.
func (s *Server) Port() int { return s.opt.Port }

// Alive는 프로세스가 아직 도는지 알려 준다.
func (s *Server) Alive() bool {
	_, done := s.proc()
	select {
	case <-done:
		return false
	default:
		return true
	}
}

// Dump는 schemas의 내용을 SQL로 w에 쓴다. 안에 "-- SET GLOBAL gtid_slave_pos='…'" 줄이 들어 있어서
// 받는 쪽이 그 위치부터 복제를 이어 갈 수 있다.
func (s *Server) Dump(ctx context.Context, w io.Writer, schemas []string) error {
	args := []string{"--no-defaults", "--socket=" + s.sock, "--single-transaction", "--master-data=2", "--gtid", "--databases"}
	cmd := exec.CommandContext(ctx, s.opt.tool("mariadb-dump"), append(args, schemas...)...)
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = w, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("mariadb-dump: %v: %s", err, tail(stderr.Bytes()))
	}
	return nil
}

// Load는 SQL을 이 MariaDB에 넣는다. 자기 변경 기록에는 남기지 않는다:
// 남기면 이 노드가 자기만의 기록을 가진 것처럼 되어 복제가 깨진다.
func (s *Server) Load(ctx context.Context, r io.Reader) error {
	cmd := exec.CommandContext(ctx, s.opt.tool("mariadb"), "--no-defaults", "--socket="+s.sock, "--init-command=SET sql_log_bin=0")
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stderr = r, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("mariadb: %v: %s", err, tail(stderr.Bytes()))
	}
	return nil
}

// Stop은 MariaDB를 내린다. 먼저 정상 종료를 청하고, 30초 안에 끝나지 않으면 강제로 끝낸다.
func (s *Server) Stop() {
	if s.db != nil {
		s.db.Close()
	}
	s.Terminate()
	os.RemoveAll(s.sockAt)
}

// Terminate는 프로세스만 내린다. 그 뒤에 Restart로 다시 띄울 수 있다. 정상 종료를 청하고, 30초 안에 끝나지 않으면 강제로 끝낸다.
func (s *Server) Terminate() {
	if cmd, done := s.proc(); cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}
}

// Kill은 MariaDB를 정리할 틈 없이 끝낸다. 장애 시험에 쓴다.
func (s *Server) Kill() {
	if cmd, done := s.proc(); cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		<-done
	}
}
