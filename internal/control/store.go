// Package control is the control plane store: accounts, API keys, who owns what and where it lives, and usage.
//
// 내용은 합의 저장소(etcd)에 키-값으로 둔다. 3대가 같은 내용을 보므로 어느 노드에서나 인증할 수 있다.
// 다른 패키지는 이 패키지의 메서드만 쓰고 합의 저장소를 직접 부르지 않는다.
//
// 키의 모양:
//
//	/a/<계정 id>                계정
//	/an/<소문자 아이디>          아이디 → 계정 id (아이디가 겹치지 않게 하는 색인)
//	/kh/<키 해시>               API 키
//	/k/<계정>/<키 id>           키 id → 키 해시 (계정의 키 목록)
//	/d/<계정>/<DB id>           데이터베이스 (어느 노드에 있는지 포함)
//	/dn/<계정>/<DB 이름>        이름 → DB id
//	/b/<계정>/<버킷 이름>        버킷 (어느 노드에 있는지 포함)
//	/o/<버킷 id>/<파일 키>       파일
//	/sz/<계정>                  계정이 쓰는 파일 용량의 합
//	/hr/<계정>/<해시>            이 내용을 가리키는 파일의 수 (모든 노드 합쳐서)
//	/u/<계정>/<날짜>/<노드>      그 노드가 받은 요청의 사용량
package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
)

var (
	// ErrExists는 같은 이름이 이미 있을 때 돌려준다. 두 노드가 동시에 만들려 해도 하나만 성공한다.
	ErrExists = errors.New("control: already exists")
	// ErrUnavailable은 합의 저장소가 제때 답하지 않을 때 돌려준다. 과반수가 꺼져 있으면 이렇게 된다.
	ErrUnavailable = errors.New("control: consensus store unavailable")
)

const (
	opTimeout     = 5 * time.Second
	closeTimeout  = 3 * time.Second
	flushEvery    = 2 * time.Second
	touchInterval = time.Minute
)

type Store struct {
	cli  *clientv3.Client
	node string

	mu      sync.Mutex
	usage   map[string]*UsageDay // "<계정>/<날짜>" → 이 노드가 받은 누적 사용량
	dirty   map[string]bool
	touched map[string]time.Time    // 키 id → 마지막으로 사용 시각을 기록한 때
	limits  map[string]cachedLimits // 계정 → 그 계정만의 한도. 쓰기마다 합의 저장소를 읽지 않으려고 잠깐 기억한다

	stop chan struct{}
	done chan struct{}
}

// Open wraps a consensus store client. node is this node's name.
func Open(cli *clientv3.Client, node string) *Store {
	s := &Store{cli: cli, node: node, usage: map[string]*UsageDay{}, dirty: map[string]bool{}, touched: map[string]time.Time{}, limits: map[string]cachedLimits{},
		stop: make(chan struct{}), done: make(chan struct{})}
	go s.flushLoop()
	return s
}

// Node is the name of the node this store runs on.
func (s *Store) Node() string { return s.node }

func (s *Store) Close() error {
	close(s.stop)
	<-s.done
	// 과반이 없으면 쓸 수 없다. 그때 종료가 오래 걸리지 않게 전체에 시간 한도를 둔다.
	c, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	return s.flushUsage(c)
}

func ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), opTimeout)
}

func wrap(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrExists) || errors.Is(err, ErrUnavailable) {
		return err
	}
	// 합의 저장소가 돌려주는 오류는 모두 '지금은 안 된다'는 뜻이다: 과반이 없거나, 시간이 넘었거나,
	// 리더가 바뀌는 중이다. 호출한 쪽이 잠시 뒤에 다시 하면 된다.
	return fmt.Errorf("%w: %v", ErrUnavailable, err)
}

func enc(v any) string { b, _ := json.Marshal(v); return string(b) }

// get은 키 하나를 읽어 v에 푼다. 없으면 false다.
func (s *Store) get(key string, v any) (bool, error) {
	c, cancel := ctx()
	defer cancel()
	res, err := s.cli.Get(c, key)
	if err != nil {
		return false, wrap(err)
	}
	if len(res.Kvs) == 0 {
		return false, nil
	}
	return true, json.Unmarshal(res.Kvs[0].Value, v)
}

func (s *Store) getString(key string) (string, error) {
	c, cancel := ctx()
	defer cancel()
	res, err := s.cli.Get(c, key)
	if err != nil || len(res.Kvs) == 0 {
		return "", wrap(err)
	}
	return string(res.Kvs[0].Value), nil
}

func (s *Store) count(prefix string) (int64, error) {
	c, cancel := ctx()
	defer cancel()
	res, err := s.cli.Get(c, prefix, clientv3.WithPrefix(), clientv3.WithCountOnly())
	if err != nil {
		return 0, wrap(err)
	}
	return res.Count, nil
}

// createUnique는 guard 키가 아직 없을 때만 puts를 한꺼번에 쓴다.
func (s *Store) createUnique(guard string, puts ...clientv3.Op) error {
	c, cancel := ctx()
	defer cancel()
	res, err := s.cli.Txn(c).If(clientv3.Compare(clientv3.CreateRevision(guard), "=", 0)).Then(puts...).Commit()
	if err != nil {
		return wrap(err)
	}
	if !res.Succeeded {
		return ErrExists
	}
	return nil
}
