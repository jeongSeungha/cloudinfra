package control

import (
	"encoding/json"
	"strconv"
	"strings"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/client/v3/concurrency"
)

type Bucket struct {
	ID, AccountID, Name, Node string
	CreatedAt                 int64
}

type Object struct {
	BucketID, Key, AccountID, Hash, ContentType string
	Size, CreatedAt                             int64
}

func bucketKey(accountID, name string) string { return "/b/" + accountID + "/" + name }
func objectKey(bucketID, key string) string   { return "/o/" + bucketID + "/" + key }

func (s *Store) CreateBucket(b Bucket) error {
	key := bucketKey(b.AccountID, b.Name)
	return s.createUnique(key, clientv3.OpPut(key, enc(b)))
}

func (s *Store) GetBucket(accountID, name string) (*Bucket, error) {
	var b Bucket
	ok, err := s.get(bucketKey(accountID, name), &b)
	if err != nil || !ok {
		return nil, err
	}
	return &b, nil
}

// ListBuckets는 이름 순서로 돌려준다 (키가 이름 순서로 놓여 있다).
func (s *Store) ListBuckets(accountID string) ([]Bucket, error) {
	c, cancel := ctx()
	defer cancel()
	res, err := s.cli.Get(c, "/b/"+accountID+"/", clientv3.WithPrefix())
	if err != nil {
		return nil, wrap(err)
	}
	out := make([]Bucket, 0, len(res.Kvs))
	for _, kv := range res.Kvs {
		var b Bucket
		if json.Unmarshal(kv.Value, &b) == nil {
			out = append(out, b)
		}
	}
	return out, nil
}

func (s *Store) CountBuckets(accountID string) (int64, error) {
	return s.count("/b/" + accountID + "/")
}

func (s *Store) DeleteBucket(b *Bucket) error {
	c, cancel := ctx()
	defer cancel()
	_, err := s.cli.Delete(c, bucketKey(b.AccountID, b.Name))
	return wrap(err)
}

func atoi(v string) int64 { n, _ := strconv.ParseInt(v, 10, 64); return n }

// adjust는 숫자 키에 delta를 더한다. 0 이하가 되면 키를 지운다.
func adjust(stm concurrency.STM, key string, delta int64) {
	if n := atoi(stm.Get(key)) + delta; n > 0 {
		stm.Put(key, strconv.FormatInt(n, 10))
	} else {
		stm.Del(key)
	}
}

// change는 파일 하나를 next로 바꾸고(nil이면 지우고), 용량 합계와 내용별 참조 수를 한 번에 맞춘다.
// 읽고 쓰는 사이에 다른 쓰기가 끼어들면 처음부터 다시 한다.
func (s *Store) change(bucketID, key, accountID string, next *Object) (old *Object, err error) {
	c, cancel := ctx()
	defer cancel()
	okey, size := objectKey(bucketID, key), "/sz/"+accountID
	ref := func(hash string) string { return "/hr/" + accountID + "/" + hash }
	_, err = concurrency.NewSTM(s.cli, func(stm concurrency.STM) error {
		old = nil
		if raw := stm.Get(okey); raw != "" {
			old = &Object{}
			if err := json.Unmarshal([]byte(raw), old); err != nil {
				return err
			}
		}
		var delta int64
		if old != nil {
			delta -= old.Size
			adjust(stm, ref(old.Hash), -1)
		}
		if next != nil {
			delta += next.Size
			adjust(stm, ref(next.Hash), 1)
			stm.Put(okey, enc(next))
		} else if old != nil {
			stm.Del(okey)
		}
		if delta != 0 {
			adjust(stm, size, delta)
		}
		return nil
	}, concurrency.WithAbortContext(c))
	return old, wrap(err)
}

// PutObject는 파일을 새로 쓰거나 덮어쓴다.
func (s *Store) PutObject(o Object) error {
	_, err := s.change(o.BucketID, o.Key, o.AccountID, &o)
	return err
}

func (s *Store) GetObject(bucketID, key string) (*Object, error) {
	var o Object
	ok, err := s.get(objectKey(bucketID, key), &o)
	if err != nil || !ok {
		return nil, err
	}
	return &o, nil
}

// ListObjects는 키 순서로, from 이상이고 after보다 큰 키를 limit개까지 돌려준다.
func (s *Store) ListObjects(bucketID, from, after string, limit int) ([]Object, error) {
	prefix := "/o/" + bucketID + "/"
	start := from
	if after != "" && after+"\x00" > start {
		start = after + "\x00" // after 바로 다음 키
	}
	c, cancel := ctx()
	defer cancel()
	res, err := s.cli.Get(c, prefix+start, clientv3.WithRange(clientv3.GetPrefixRangeEnd(prefix)), clientv3.WithLimit(int64(limit)))
	if err != nil {
		return nil, wrap(err)
	}
	out := make([]Object, 0, len(res.Kvs))
	for _, kv := range res.Kvs {
		var o Object
		if json.Unmarshal(kv.Value, &o) == nil {
			out = append(out, o)
		}
	}
	return out, nil
}

func (s *Store) DeleteObject(bucketID, key, accountID string) (bool, error) {
	old, err := s.change(bucketID, key, accountID, nil)
	return old != nil, err
}

func (s *Store) CountObjects(bucketID string) (int64, error) { return s.count("/o/" + bucketID + "/") }

// StorageBytes는 계정이 모든 노드에서 쓰는 파일 용량의 합이다.
func (s *Store) StorageBytes(accountID string) (int64, error) {
	v, err := s.getString("/sz/" + accountID)
	return atoi(v), err
}

// HashRefs는 이 내용을 가리키는 파일의 수다 (모든 노드의 것을 합쳐서). 0이면 내용 조각을 지워도 된다.
func (s *Store) HashRefs(accountID, hash string) (int64, error) {
	v, err := s.getString("/hr/" + accountID + "/" + hash)
	return atoi(v), err
}

// AllHashRefs는 가리키는 파일이 있는 모든 내용 조각을 "계정/해시"로 돌려준다.
func (s *Store) AllHashRefs() (map[string]bool, error) {
	c, cancel := ctx()
	defer cancel()
	res, err := s.cli.Get(c, "/hr/", clientv3.WithPrefix(), clientv3.WithKeysOnly())
	if err != nil {
		return nil, wrap(err)
	}
	out := make(map[string]bool, len(res.Kvs))
	for _, kv := range res.Kvs {
		out[strings.TrimPrefix(string(kv.Key), "/hr/")] = true
	}
	return out, nil
}
