package control

import (
	"sort"
	"strings"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
)

type Key struct {
	ID, AccountID, Label string
	CreatedAt            int64
	LastUsedAt           *int64
	Hash                 string `json:"-"`
	// Session이 참이면 웹 화면에 로그인해서 받은 것이다. ExpiresAt에 저절로 없어지고, 키 목록에 나오지 않는다.
	Session   bool  `json:",omitempty"`
	ExpiresAt int64 `json:",omitempty"`
}

// 로그인 세션의 키:
//
//	/kh/<토큰 해시>            API 키와 같은 자리에 둔다. 그래서 인증하는 쪽은 둘을 구분하지 않는다
//	/ss/<계정>/<토큰 해시>     계정의 세션을 한꺼번에 지울 때 쓰는 색인
//
// 두 키 모두 수명이 정해진 채로 쓴다. 시간이 지나면 합의 저장소가 지운다.
func (s *Store) CreateSession(k Key, hash string, ttl time.Duration) error {
	c, cancel := ctx()
	defer cancel()
	lease, err := s.cli.Grant(c, int64(ttl.Seconds()))
	if err != nil {
		return wrap(err)
	}
	k.Session = true
	_, err = s.cli.Txn(c).Then(
		clientv3.OpPut("/kh/"+hash, enc(k), clientv3.WithLease(lease.ID)),
		clientv3.OpPut("/ss/"+k.AccountID+"/"+hash, "", clientv3.WithLease(lease.ID))).Commit()
	return wrap(err)
}

func (s *Store) DeleteSession(accountID, hash string) error {
	c, cancel := ctx()
	defer cancel()
	_, err := s.cli.Txn(c).Then(clientv3.OpDelete("/kh/"+hash), clientv3.OpDelete("/ss/"+accountID+"/"+hash)).Commit()
	return wrap(err)
}

// DeleteSessions는 계정의 모든 로그인 세션을 끝낸다. API 키는 그대로 둔다.
func (s *Store) DeleteSessions(accountID string) error {
	c, cancel := ctx()
	defer cancel()
	prefix := "/ss/" + accountID + "/"
	res, err := s.cli.Get(c, prefix, clientv3.WithPrefix(), clientv3.WithKeysOnly())
	if err != nil {
		return wrap(err)
	}
	for _, kv := range res.Kvs {
		hash := strings.TrimPrefix(string(kv.Key), prefix)
		if _, err := s.cli.Txn(c).Then(clientv3.OpDelete("/kh/"+hash), clientv3.OpDelete(string(kv.Key))).Commit(); err != nil {
			return wrap(err)
		}
	}
	return nil
}

func (s *Store) CreateKey(k Key, keyHash string) error {
	return s.createUnique("/kh/"+keyHash,
		clientv3.OpPut("/kh/"+keyHash, enc(k)),
		clientv3.OpPut("/k/"+k.AccountID+"/"+k.ID, keyHash))
}

func (s *Store) KeyByHash(hash string) (*Key, error) {
	var k Key
	ok, err := s.get("/kh/"+hash, &k)
	if err != nil || !ok {
		return nil, err
	}
	k.Hash = hash
	return &k, nil
}

// TouchKey는 키를 마지막으로 쓴 시각을 기록한다. 요청마다 합의를 거치지 않도록 키마다 1분에 한 번만 쓴다.
func (s *Store) TouchKey(k *Key, now int64) {
	if k.Session {
		return // 세션을 다시 쓰면 정해 둔 수명이 풀린다
	}
	s.mu.Lock()
	last, seen := s.touched[k.ID]
	if seen && time.Since(last) < touchInterval {
		s.mu.Unlock()
		return
	}
	if len(s.touched) > 10_000 {
		clear(s.touched)
	}
	s.touched[k.ID] = time.Now()
	s.mu.Unlock()

	updated := *k
	updated.LastUsedAt = &now
	go func() {
		c, cancel := ctx()
		defer cancel()
		// 그 사이에 폐기된 키를 되살리지 않도록, 아직 있을 때만 쓴다
		key := "/kh/" + k.Hash
		_, _ = s.cli.Txn(c).If(clientv3.Compare(clientv3.CreateRevision(key), ">", 0)).Then(clientv3.OpPut(key, enc(updated))).Commit()
	}()
}

func (s *Store) ListKeys(accountID string) ([]Key, error) {
	c, cancel := ctx()
	defer cancel()
	index, err := s.cli.Get(c, "/k/"+accountID+"/", clientv3.WithPrefix())
	if err != nil {
		return nil, wrap(err)
	}
	var out []Key
	for _, kv := range index.Kvs {
		k, err := s.KeyByHash(string(kv.Value))
		if err != nil {
			return nil, err
		}
		if k != nil {
			out = append(out, *k)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, nil
}

func (s *Store) CountKeys(accountID string) (int64, error) { return s.count("/k/" + accountID + "/") }

func (s *Store) DeleteKey(id, accountID string) (bool, error) {
	index := "/k/" + accountID + "/" + id
	hash, err := s.getString(index)
	if err != nil || hash == "" {
		return false, err
	}
	c, cancel := ctx()
	defer cancel()
	_, err = s.cli.Txn(c).Then(clientv3.OpDelete(index), clientv3.OpDelete("/kh/"+hash)).Commit()
	return err == nil, wrap(err)
}
