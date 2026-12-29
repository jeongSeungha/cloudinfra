// Package replica copies user data to the other nodes.
//
// 데이터베이스: DB가 있는 노드(주 노드)가 쓰기를 실행한 뒤, 그 쓰기가 바꾼 페이지를 다른 노드로 보낸다.
// 받는 노드는 자기 복제본 파일의 같은 자리에 그 페이지를 쓴다. 복제본은 주 노드의 파일과 바이트 단위로 같다.
// 순서가 어긋나거나 빠진 것이 있으면 파일을 통째로 다시 받는다.
//
// 파일 저장소: 내용 조각을 모든 노드에 둔다. 올릴 때 다른 노드로 밀어 주고,
// 빠진 조각은 각 노드가 주기적으로 찾아 받아 온다.
package replica

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/control"
)

// HopHeader는 노드끼리의 요청에 붙는다. 값은 클러스터의 공유 비밀이다.
const HopHeader = "X-Cloudinfra-Hop"

var (
	// ErrNotReplicated: 이 노드에는 기록했지만 다른 노드에 복제하지 못했다.
	ErrNotReplicated = errors.New("replica: not replicated to another node")
	// ErrMoved: 이 노드는 더 이상 그 DB의 주 노드가 아니다.
	ErrMoved = errors.New("replica: this node is no longer the primary")
	// ErrNoFailover: 주 노드를 이어받을 수 없다 (다른 노드가 답하지 않거나 복제본이 없다).
	ErrNoFailover = errors.New("replica: cannot take over the database")
)

var (
	idRe   = regexp.MustCompile(`^[0-9a-f]{8,64}$`)
	hashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Peer is another node of the cluster.
type Peer struct {
	Name  string
	URL   string // 비어 있으면 주소를 모른다 (살아 있지 않다)
	Alive bool
}

type Options struct {
	DataDir string
	Self    string // 이 노드의 이름
	Secret  string
	// Others는 설정된 다른 노드의 수다. 0이면 혼자 도는 노드라 복제하지 않는다.
	Others int
	// Solo는 이중화에서만 준다. 참을 돌려주면 다른 노드가 꺼져 있다는 뜻이고, 복제하지 못해도 쓰기를 받는다.
	// 그 노드가 돌아오면 주기 작업(Repair)이 빠진 것을 맞춘다.
	Solo func() bool
	// Peers는 다른 노드의 지금 상태를 돌려준다.
	Peers  func(ctx context.Context) ([]Peer, error)
	Store  *control.Store
	Client *http.Client
	// Leader는 주 노드를 다른 곳이 정할 때 준다 (서비스 전용 MariaDB의 주 노드). 없으면 복제기가 주 노드 기록을 관리한다.
	Leader func() string
	// Pair는 이중화에서 이 노드의 역할이다 ("primary", "standby"). 아니면 비운다.
	Pair string
	// PrimaryTick은 주 노드 기록을 확인하는 주기다. 0이면 1초.
	PrimaryTick time.Duration
	// LockDB는 DB 하나에 대한 요청을 막고, 푸는 함수를 돌려준다.
	LockDB func(dbID string) func()
	// Interval은 빠진 것을 찾아 맞추는 주기다. 0이면 15초.
	Interval time.Duration
	// BlobGrace는 가리키는 파일이 없는 내용 조각을 지우기 전에 두는 시간이다. 0이면 10분.
	BlobGrace time.Duration
}

type Replicator struct {
	opt    Options
	mu     sync.Mutex
	prim   map[string]*State // 이 노드가 주 노드인 DB의 상태. 키는 DB id
	recv   keyed             // 복제본 파일마다 한 번에 하나씩만 고친다
	taking keyed             // DB 하나를 가져오는 일은 한 번에 하나씩만 한다
	missed int               // 주 노드의 "살아 있음"을 연속으로 못 본 횟수 (lead만 쓴다)

	stop chan struct{}
	done chan struct{}
	led  chan struct{}
}

func New(opt Options) *Replicator {
	if opt.Interval == 0 {
		opt.Interval = 15 * time.Second
	}
	if opt.BlobGrace == 0 {
		opt.BlobGrace = 10 * time.Minute
	}
	if opt.PrimaryTick == 0 {
		opt.PrimaryTick = time.Second
	}
	r := &Replicator{opt: opt, prim: map[string]*State{}, stop: make(chan struct{}), done: make(chan struct{}), led: make(chan struct{})}
	go r.loop()
	go r.lead()
	return r
}

// Enabled reports whether there are other nodes to copy to.
func (r *Replicator) Enabled() bool { return r != nil && r.opt.Others > 0 }

// alone은 다른 노드 없이 쓰기를 받아도 되는 때인지다 (이중화에서 대기 노드가 꺼져 있을 때).
func (r *Replicator) alone() bool { return r.opt.Solo != nil && r.opt.Solo() }

// Close는 주기 작업을 멈추고, 다음에 띄울 때 이어서 셀 수 있게 상태를 적어 둔다.
func (r *Replicator) Close() {
	close(r.stop)
	<-r.done
	<-r.led
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, st := range r.prim {
		if file := r.findPrimary(id); file != "" {
			writeJSONFile(file+".repl", st)
		}
	}
}

func (r *Replicator) do(ctx context.Context, p Peer, method, path string, body io.Reader, length int64) (*http.Response, error) {
	if p.URL == "" {
		return nil, fmt.Errorf("node %s is not alive", p.Name)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.URL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set(HopHeader, r.opt.Secret)
	if body != nil {
		req.ContentLength = length
	}
	return r.opt.Client.Do(req)
}

// call은 요청을 보내고 상태 코드와 본문(1MB까지)을 돌려준다.
func (r *Replicator) call(ctx context.Context, p Peer, method, path string, body []byte) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	res, err := r.do(ctx, p, method, path, rd, int64(len(body)))
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return res.StatusCode, out, nil
}

func (r *Replicator) alive(ctx context.Context) []Peer {
	all, err := r.opt.Peers(ctx)
	if err != nil {
		return nil
	}
	out := all[:0:0]
	for _, p := range all {
		if p.Alive && p.URL != "" {
			out = append(out, p)
		}
	}
	return out
}

// each는 살아 있는 노드마다 fn을 함께 돌리고, 성공한 수를 돌려준다.
func (r *Replicator) each(ctx context.Context, fn func(Peer) error) int {
	peers := r.alive(ctx)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for _, p := range peers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fn(p); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return ok
}

func (r *Replicator) loop() {
	defer close(r.done)
	if !r.Enabled() {
		<-r.stop
		return
	}
	t := time.NewTicker(r.opt.Interval)
	defer t.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-t.C:
			r.Repair()
		}
	}
}

// Repair runs one round: 뒤처진 복제본에 파일을 보내고, 주인 없는 복제본을 치우고, 빠진 조각을 받아 오고, 남는 조각을 지운다.
func (r *Replicator) Repair() {
	r.repairDatabases()
	r.dropOrphanCopies()
	r.repairBlobs()
}

// ids는 dir/<계정>/<id>.db 꼴의 파일을 (계정, id)로 돌려준다.
func ids(dir string) [][2]string {
	var out [][2]string
	files, _ := filepath.Glob(filepath.Join(dir, "*", "*.db"))
	for _, f := range files {
		account, id := filepath.Base(filepath.Dir(f)), strings.TrimSuffix(filepath.Base(f), ".db")
		if valid(account, id) {
			out = append(out, [2]string{account, id})
		}
	}
	return out
}

func (r *Replicator) stopping() bool {
	select {
	case <-r.stop:
		return true
	default:
		return false
	}
}

// keyed는 키마다 하나씩 있는 잠금이다.
type keyed struct {
	mu sync.Mutex
	m  map[string]*entry
}
type entry struct {
	mu   sync.Mutex
	refs int
}

func (k *keyed) lock(key string) func() {
	k.mu.Lock()
	if k.m == nil {
		k.m = map[string]*entry{}
	}
	e := k.m[key]
	if e == nil {
		e = &entry{}
		k.m[key] = e
	}
	e.refs++
	k.mu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		k.mu.Lock()
		if e.refs--; e.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
}
