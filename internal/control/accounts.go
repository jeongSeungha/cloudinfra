package control

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/config"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type Account struct {
	ID, Name, PwHash string
	CreatedAt        int64
	// Suspended가 참이면 로그인과 모든 요청이 거절된다. 데이터는 그대로 둔다.
	Suspended bool `json:",omitempty"`
	// Operator가 참이면 운영자 계정이다. 서비스를 관리하기만 하고, 데이터베이스와 파일 저장소는 갖지 않는다.
	// 가입으로는 만들 수 없고, 서버가 도는 기기에서 `cloudinfra operator`로 만든다.
	Operator bool `json:",omitempty"`
	// Limits는 이 계정에만 적용하는 한도다. 없으면 기본값을 쓴다.
	Limits *config.Overrides `json:",omitempty"`
}

func nameKey(name string) string { return "/an/" + strings.ToLower(name) }

func (s *Store) CreateAccount(a Account) error {
	return s.createUnique(nameKey(a.Name),
		clientv3.OpPut(nameKey(a.Name), a.ID),
		clientv3.OpPut("/a/"+a.ID, enc(a)))
}

// AccountByName은 대소문자를 구분하지 않는다.
func (s *Store) AccountByName(name string) (*Account, error) {
	id, err := s.getString(nameKey(name))
	if err != nil || id == "" {
		return nil, err
	}
	return s.AccountByID(id)
}

func (s *Store) AccountByID(id string) (*Account, error) {
	var a Account
	ok, err := s.get("/a/"+id, &a)
	if err != nil || !ok {
		return nil, err
	}
	return &a, nil
}

// SetPassword는 계정의 비밀번호 해시를 바꾼다.
func (s *Store) SetPassword(accountID, pwHash string) error {
	_, err := s.ChangeAccount(accountID, func(a *Account) { a.PwHash = pwHash })
	return err
}

// ChangeAccount는 계정 기록을 읽어 change로 고친 뒤, 그 사이에 다른 쪽이 고치지 않았을 때만 쓴다.
// 고친 계정을 돌려준다. 계정이 없으면 nil이다.
func (s *Store) ChangeAccount(accountID string, change func(*Account)) (*Account, error) {
	key := "/a/" + accountID
	for range 5 {
		c, cancel := ctx()
		res, err := s.cli.Get(c, key)
		if err != nil {
			cancel()
			return nil, wrap(err)
		}
		if len(res.Kvs) == 0 {
			cancel()
			return nil, nil
		}
		var a Account
		if err := json.Unmarshal(res.Kvs[0].Value, &a); err != nil {
			cancel()
			return nil, err
		}
		change(&a)
		txn, err := s.cli.Txn(c).
			If(clientv3.Compare(clientv3.ModRevision(key), "=", res.Kvs[0].ModRevision)).
			Then(clientv3.OpPut(key, enc(a))).Commit()
		cancel()
		if err != nil {
			return nil, wrap(err)
		}
		if txn.Succeeded {
			s.mu.Lock()
			delete(s.limits, accountID)
			s.mu.Unlock()
			return &a, nil
		}
	}
	return nil, fmt.Errorf("%w: 계정 기록이 계속 바뀌어 고치지 못했습니다", ErrUnavailable)
}

// ListAccounts는 모든 계정을 가입한 순서로 돌려준다.
func (s *Store) ListAccounts() ([]Account, error) {
	c, cancel := ctx()
	defer cancel()
	res, err := s.cli.Get(c, "/a/", clientv3.WithPrefix())
	if err != nil {
		return nil, wrap(err)
	}
	out := make([]Account, 0, len(res.Kvs))
	for _, kv := range res.Kvs {
		var a Account
		if err := json.Unmarshal(kv.Value, &a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, nil
}

type cachedLimits struct {
	o    config.Overrides
	read time.Time
}

// limitsTTL은 계정의 한도를 기억해 두는 시간이다. 다른 노드에서 바꾼 한도는 이 시간 안에 반영된다.
const limitsTTL = 5 * time.Second

// Overrides는 계정에만 적용하는 한도를 돌려준다. 없으면 빈 값이다.
func (s *Store) Overrides(accountID string) (config.Overrides, error) {
	s.mu.Lock()
	cached, ok := s.limits[accountID]
	s.mu.Unlock()
	if ok && time.Since(cached.read) < limitsTTL {
		return cached.o, nil
	}
	a, err := s.AccountByID(accountID)
	if err != nil {
		return config.Overrides{}, err
	}
	var o config.Overrides
	if a != nil && a.Limits != nil {
		o = *a.Limits
	}
	s.mu.Lock()
	if len(s.limits) > 10_000 {
		clear(s.limits)
	}
	s.limits[accountID] = cachedLimits{o: o, read: time.Now()}
	s.mu.Unlock()
	return o, nil
}
