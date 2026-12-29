// Package database is the database service. A database lives in one of the engines:
// SQLite (one file per database) or MariaDB (one schema and one account per database).
package database

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/apierr"
	"github.com/jeongSeungha/cloudinfra/internal/config"
	"github.com/jeongSeungha/cloudinfra/internal/control"
	"github.com/jeongSeungha/cloudinfra/internal/redundancy/replica"
	"github.com/jeongSeungha/cloudinfra/internal/secrets"
	"zombiezen.com/go/sqlite"
	"zombiezen.com/go/sqlite/sqlitex"
)

var (
	nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)
	idRe   = regexp.MustCompile(`^[0-9a-f]{16}$`)
	hexRe  = regexp.MustCompile(`^[0-9a-f]{32,64}$`)
	// loginRe는 사용자가 정하는 직접 접속 계정의 이름이다. SQL 문장에 그대로 넣으므로 이 글자들만 받는다.
	loginRe = regexp.MustCompile(`^[a-z][a-z0-9_]{2,31}$`)
)

// Statement is one SQL statement with its positional parameters.
type Statement struct {
	SQL    string `json:"sql"`
	Params []any  `json:"params"`
}

// Result is what one statement returned.
type Result struct {
	Columns         []string `json:"columns"`
	Rows            [][]any  `json:"rows"`
	Truncated       *bool    `json:"truncated,omitempty"`
	Changes         *int     `json:"changes,omitempty"`
	LastInsertRowID *int64   `json:"lastInsertRowid,omitempty"`
}

// Info describes a database in a listing.
type Info struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Node      string `json:"node"`
	CreatedAt int64  `json:"created_at"`
	Bytes     int64  `json:"bytes"`
	Engine    string `json:"engine"`
	// Login은 직접 접속 계정의 이름이다 (MariaDB 엔진에서 정했을 때만).
	Login string `json:"login,omitempty"`
}

// 엔진 이름. DB 기록의 Engine이 비어 있으면 SQLite다 (엔진을 나누기 전에 만든 DB).
const (
	SQLite  = "sqlite"
	MariaDB = "mariadb"
)

// EngineOf는 DB 기록이 가리키는 엔진 이름을 돌려준다.
func EngineOf(d *control.Database) string {
	if d.Engine == "" {
		return SQLite
	}
	return d.Engine
}

type Service struct {
	store  *control.Store
	root   string
	limits config.Limits
	now    func() time.Time
	repl   *replica.Replicator // nil이면 복제하지 않는다
	maria  *Maria              // nil이면 MariaDB 엔진을 쓰지 않는다
	engine string              // 엔진을 정하지 않고 만들 때 쓰는 엔진

	slots chan struct{} // 동시에 도는 질의 수 제한

	guardStop, guardDone chan struct{} // 직접 접속의 제한을 살피는 주기 작업. 돌지 않으면 nil

	mu    sync.Mutex
	locks map[string]*dbLock // 같은 DB에 대한 요청을 차례로 실행한다
}

type dbLock struct {
	mu   sync.Mutex
	refs int
}

func New(store *control.Store, dataDir string, limits config.Limits, now func() time.Time) (*Service, error) {
	s := &Service{
		store: store, root: filepath.Join(dataDir, "dbs"), limits: limits, now: now, engine: SQLite,
		slots: make(chan struct{}, limits.ConcurrentQueries), locks: map[string]*dbLock{},
	}
	// SQLite의 메모리 상한은 프로세스 전체에 걸린다. 한 질의가 메모리를 다 쓰지 못하게 하는 마지막 방어선이다.
	conn, err := sqlite.OpenConn(":memory:", sqlite.OpenReadWrite, sqlite.OpenCreate, sqlite.OpenMemory)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := sqlitex.ExecuteTransient(conn, "PRAGMA hard_heap_limit = "+itoa(limits.QueryHeapBytes), nil); err != nil {
		return nil, err
	}
	return s, nil
}

// SetReplicator는 쓰기를 다른 노드로 보낼 복제기를 정한다.
func (s *Service) SetReplicator(r *replica.Replicator) { s.repl = r }

// UseMaria는 MariaDB 엔진을 붙인다. asDefault가 참이면 엔진을 정하지 않고 만드는 DB가 MariaDB에 생긴다.
func (s *Service) UseMaria(m *Maria, asDefault bool) {
	m.stmtTime = int(s.limits.DirectStatementTime / time.Second)
	s.maria = m
	if asDefault {
		s.engine = MariaDB
	}
}

// Engines는 이 노드에서 쓸 수 있는 엔진을 기본 엔진부터 돌려준다.
func (s *Service) Engines() []string {
	if s.maria == nil {
		return []string{SQLite}
	}
	if s.engine == MariaDB {
		return []string{MariaDB, SQLite}
	}
	return []string{SQLite, MariaDB}
}

// Close는 엔진이 잡고 있는 연결을 닫는다.
func (s *Service) Close() {
	if s.guardStop != nil {
		close(s.guardStop)
		<-s.guardDone
		s.guardStop = nil
	}
	if s.maria != nil {
		s.maria.Close()
	}
}

// Lock은 DB 하나에 대한 요청을 막고, 푸는 함수를 돌려준다. 복제기가 파일을 통째로 보낼 때 쓴다.
func (s *Service) Lock(dbID string) func() { return s.lock(dbID) }

// Replication is the state of a database's copies.
type Replication struct {
	Node   string               `json:"node"`
	Epoch  uint64               `json:"epoch"` // 주 노드가 바뀌거나 번호를 새로 셀 때마다 커진다
	Seq    uint64               `json:"seq"`
	Copies []replica.CopyStatus `json:"copies"`
}

// Replication은 복제본마다 주 노드와 내용이 같은지 비교해 돌려준다.
// repair가 참이면 내용이 다른 복제본에 파일을 다시 보낸 뒤의 상태를 돌려준다.
func (s *Service) Replication(ctx context.Context, accountID, dbID string, repair bool) (*Replication, error) {
	d, err := s.owned(accountID, dbID)
	if err != nil {
		return nil, err
	}
	if EngineOf(d) != SQLite {
		if s.maria == nil || !s.maria.Managed() {
			// 따로 떠 있는 MariaDB에 접속해 쓰는 경우에는 복제하지 않는다
			return &Replication{Node: d.Node, Epoch: d.Epoch, Copies: []replica.CopyStatus{}}, nil
		}
		// MariaDB는 서버 단위로 복제한다. 이 DB만의 상태가 아니라 MariaDB 전체의 상태다.
		rep := &Replication{Node: d.Node}
		if rec, _, err := s.store.GetMariaPrimary(); err == nil && rec != nil {
			rep.Node, rep.Epoch = rec.Node, rec.Epoch
		}
		rep.Seq, rep.Copies = s.maria.Copies(ctx)
		return rep, nil
	}
	defer s.lock(d.ID)()
	if repair {
		s.repl.Resend(ctx, d)
	}
	st, copies := s.repl.DBStatus(ctx, d)
	return &Replication{Node: d.Node, Epoch: st.Epoch, Seq: st.Seq, Copies: copies}, nil
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

// 파일 경로는 서버가 만든 id로만 조립한다. 사용자가 준 이름은 경로에 들어가지 않는다.
func (s *Service) file(accountID, dbID string) string {
	return filepath.Join(s.root, accountID, dbID+".db")
}

func fileSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

func (s *Service) lock(id string) func() {
	s.mu.Lock()
	l := s.locks[id]
	if l == nil {
		l = &dbLock{}
		s.locks[id] = l
	}
	l.refs++
	s.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		s.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(s.locks, id)
		}
		s.mu.Unlock()
	}
}

func (s *Service) owned(accountID, dbID string) (*control.Database, error) {
	if !idRe.MatchString(dbID) {
		return nil, apierr.New(404, "not_found", "데이터베이스가 없습니다.")
	}
	d, err := s.store.GetDatabase(dbID, accountID)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, apierr.New(404, "not_found", "데이터베이스가 없습니다.")
	}
	return d, nil
}

// MariaPrimary는 MariaDB 엔진의 주 노드다. 서비스 전용 MariaDB를 쓰지 않거나 아직 정해지지 않았으면 ""다.
func (s *Service) MariaPrimary() string {
	if s.maria == nil {
		return ""
	}
	return s.maria.Primary()
}

// Maria는 MariaDB 엔진이다. 켜져 있지 않으면 nil이다.
func (s *Service) Maria() *Maria { return s.maria }

// ManagedMaria는 d가 서비스 전용 MariaDB에 있는 DB인지다. 그런 DB의 주 노드는 DB 기록이 아니라 MariaDB의 주 노드 기록이 정한다.
func (s *Service) ManagedMaria(d *control.Database) bool {
	return EngineOf(d) == MariaDB && s.maria != nil && s.maria.Managed()
}

// nodeOf는 d에 대한 요청을 받는 노드다.
func (s *Service) nodeOf(d *control.Database) string {
	if s.ManagedMaria(d) {
		if p := s.maria.Primary(); p != "" {
			return p
		}
	}
	return d.Node
}

// bytes는 이 노드에 있는 DB의 크기다. 다른 노드에 있으면 0이다.
func (s *Service) bytes(d *control.Database) int64 {
	if EngineOf(d) == MariaDB {
		if s.maria == nil || s.nodeOf(d) != s.store.Node() {
			return 0
		}
		return s.maria.bytes(d.ID)
	}
	return fileSize(s.file(d.AccountID, d.ID))
}

// Create는 DB를 만든다. engine이 비어 있으면 기본 엔진에 만든다.
// Create는 DB를 만든다. login과 password를 주면 MariaDB 클라이언트로 직접 붙을 계정도 함께 만든다 (서비스 전용 MariaDB에서만).
func (s *Service) Create(accountID, name, engine, login, password string) (*Info, error) {
	if !nameRe.MatchString(name) {
		return nil, apierr.New(400, "bad_name", "이름은 소문자, 숫자, -, _ 로 1~40자여야 합니다.")
	}
	if engine == "" {
		engine = s.engine
	}
	if engine != SQLite && (engine != MariaDB || s.maria == nil) {
		return nil, apierr.New(400, "bad_engine", "쓸 수 있는 엔진은 %s 입니다.", strings.Join(s.Engines(), ", "))
	}
	if login != "" || password != "" {
		if engine != MariaDB || !s.maria.Managed() {
			return nil, apierr.New(400, "direct_unavailable", "MariaDB 클라이언트로 직접 붙는 것은 서비스 전용 MariaDB의 DB만 됩니다.")
		}
		if err := checkLogin(login, password); err != nil {
			return nil, err
		}
	}
	if d, err := s.store.DatabaseByName(accountID, name); err != nil {
		return nil, err
	} else if d != nil {
		return nil, apierr.New(409, "exists", "같은 이름의 데이터베이스가 있습니다.")
	}
	own, err := s.store.Overrides(accountID)
	if err != nil {
		return nil, err
	}
	limit := s.limits.For(own).DatabasesPerAccount
	if n, err := s.store.CountDatabases(accountID); err != nil {
		return nil, err
	} else if n >= int64(limit) {
		return nil, apierr.New(403, "quota_databases", "데이터베이스는 %d개까지 만들 수 있습니다.", limit)
	}
	id := secrets.ID(8)
	if engine == MariaDB {
		d := control.Database{ID: id, AccountID: accountID, Name: name, Node: s.store.Node(), CreatedAt: s.now().UnixMilli(), Epoch: 1, Engine: MariaDB, Secret: secrets.ID(24)}
		if err := s.maria.create(&d); err != nil {
			return nil, err
		}
		if err := s.store.CreateDatabase(d); err != nil {
			s.maria.remove(id)
			if errors.Is(err, control.ErrExists) {
				return nil, apierr.New(409, "exists", "같은 이름의 데이터베이스가 있습니다.")
			}
			return nil, err
		}
		if login != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if _, err := s.SetLogin(ctx, accountID, id, login, password); err != nil {
				// 계정을 만들지 못했으면 DB도 남기지 않는다. 사용자는 요청 전체가 실패한 것으로 안다.
				_ = s.Delete(accountID, id)
				return nil, err
			}
		}
		return &Info{ID: id, Name: name, Node: d.Node, CreatedAt: d.CreatedAt, Bytes: s.maria.bytes(id), Engine: MariaDB, Login: login}, nil
	}
	file := s.file(accountID, id)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return nil, err
	}
	conn, err := sqlite.OpenConn(file, sqlite.OpenReadWrite, sqlite.OpenCreate, sqlite.OpenWAL)
	if err != nil {
		return nil, err
	}
	err = sqlitex.ExecuteTransient(conn, "PRAGMA user_version = 1", nil)
	conn.Close()
	if err != nil {
		return nil, err
	}
	d := control.Database{ID: id, AccountID: accountID, Name: name, Node: s.store.Node(), CreatedAt: s.now().UnixMilli(), Epoch: 1}
	if err := s.store.CreateDatabase(d); err != nil {
		os.Remove(file)
		if errors.Is(err, control.ErrExists) { // 다른 노드에서 같은 이름이 먼저 만들어졌다
			return nil, apierr.New(409, "exists", "같은 이름의 데이터베이스가 있습니다.")
		}
		return nil, err
	}
	// 빈 DB도 바로 다른 노드에 둔다. 실패해도 첫 쓰기나 주기 작업이 다시 맞춘다.
	unlock := s.lock(id)
	s.repl.Init(id, d.Epoch)
	s.repl.Sync(&d)
	unlock()
	return &Info{ID: id, Name: name, Node: d.Node, CreatedAt: d.CreatedAt, Bytes: fileSize(file), Engine: SQLite}, nil
}

func (s *Service) List(accountID string) ([]Info, error) {
	rows, err := s.store.ListDatabases(accountID)
	if err != nil {
		return nil, err
	}
	out := make([]Info, 0, len(rows))
	for _, d := range rows {
		// 다른 노드에 있는 DB의 크기는 여기서 알 수 없다. API 계층이 그 노드에 물어 채운다.
		out = append(out, Info{ID: d.ID, Name: d.Name, Node: s.nodeOf(&d), CreatedAt: d.CreatedAt, Bytes: s.bytes(&d), Engine: EngineOf(&d), Login: d.Login})
	}
	return out, nil
}

func (s *Service) Bytes(accountID string) (int64, error) {
	list, err := s.List(accountID)
	var total int64
	for _, d := range list {
		total += d.Bytes
	}
	return total, err
}

func (s *Service) Delete(accountID, dbID string) error {
	d, err := s.owned(accountID, dbID)
	if err != nil {
		return err
	}
	defer s.lock(d.ID)()
	if _, err := s.store.DeleteDatabase(d.ID, accountID); err != nil {
		return err
	}
	if EngineOf(d) == MariaDB {
		if s.maria != nil {
			s.maria.remove(d.ID)
		}
		return nil
	}
	file := s.file(accountID, d.ID)
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		os.Remove(file + suffix)
	}
	s.repl.Forget(accountID, d.ID)
	return nil
}

func (s *Service) check(st Statement) error {
	if strings.TrimSpace(st.SQL) == "" {
		return apierr.New(400, "bad_request", "sql은 비어 있지 않은 문자열이어야 합니다.")
	}
	if len(st.SQL) > 100_000 {
		return apierr.New(413, "bad_request", "sql이 너무 깁니다.")
	}
	return nil
}

// Query runs one statement. sql에 문장이 여러 개 있으면 첫 문장만 실행한다.
func (s *Service) Query(ctx context.Context, accountID, dbID string, st Statement) (*Result, error) {
	d, err := s.owned(accountID, dbID)
	if err != nil {
		return nil, err
	}
	if err := s.check(st); err != nil {
		return nil, err
	}
	rs, err := s.run(ctx, d, []Statement{st}, false)
	if err != nil {
		return nil, err
	}
	return &rs[0], nil
}

// Batch runs statements in one transaction: all of them apply, or none.
func (s *Service) Batch(ctx context.Context, accountID, dbID string, sts []Statement) ([]Result, error) {
	d, err := s.owned(accountID, dbID)
	if err != nil {
		return nil, err
	}
	if len(sts) == 0 {
		return nil, apierr.New(400, "bad_request", "statements는 비어 있지 않은 배열이어야 합니다.")
	}
	if len(sts) > s.limits.BatchStatements {
		return nil, apierr.New(413, "bad_request", "한 번에 %d문장까지 보낼 수 있습니다.", s.limits.BatchStatements)
	}
	for _, st := range sts {
		if err := s.check(st); err != nil {
			return nil, err
		}
	}
	return s.run(ctx, d, sts, true)
}
