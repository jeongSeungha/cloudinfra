package control

import (
	"encoding/json"
	"sort"

	clientv3 "go.etcd.io/etcd/client/v3"
)

// Database와 Bucket의 Node는 그 데이터가 놓인 노드의 이름이다.
type Database struct {
	ID, AccountID, Name, Node string
	CreatedAt                 int64
	// Epoch는 주 노드가 쓰기 번호를 새로 세기 시작할 때마다 커진다: 주 노드가 바뀔 때와,
	// 주 노드가 비정상 종료 뒤에 다시 뜰 때다. 옛 주 노드가 보낸 것을 가려내는 데 쓴다.
	Epoch uint64
	// Engine은 이 DB가 사는 엔진이다. 비어 있으면 SQLite다.
	Engine string `json:",omitempty"`
	// Secret은 MariaDB 엔진에서 이 DB의 내부 계정(u_<id>)의 비밀번호다. 서버가 만들고, HTTP API의 질의가 이 계정으로 붙는다.
	// 사용자에게 보여 주지 않는다.
	Secret string `json:",omitempty"`
	// Login은 MariaDB 클라이언트로 직접 붙을 때 쓰는 계정의 이름이다. 사용자가 정한다. 정하지 않았으면 비어 있고 직접 붙을 수 없다.
	// 그 계정의 비밀번호는 MariaDB에 해시로만 있고 여기에는 없다.
	Login string `json:",omitempty"`
}

func (s *Store) CreateDatabase(d Database) error {
	name := "/dn/" + d.AccountID + "/" + d.Name
	return s.createUnique(name,
		clientv3.OpPut(name, d.ID),
		clientv3.OpPut("/d/"+d.AccountID+"/"+d.ID, enc(d)))
}

// GetDatabase에는 계정이 항상 붙는다. 남의 DB id를 알아도 "없음"과 구분되지 않는다.
func (s *Store) GetDatabase(id, accountID string) (*Database, error) {
	var d Database
	ok, err := s.get("/d/"+accountID+"/"+id, &d)
	if err != nil || !ok {
		return nil, err
	}
	return &d, nil
}

// ChangeDatabase는 DB 기록을 읽어 change에 주고, change가 true를 돌려주면 고친 기록을 쓴다.
// 읽고 쓰는 사이에 기록이 바뀌었으면 쓰지 않고 false를 돌려준다. 두 노드가 동시에 주 노드가 되려 해도 하나만 된다.
func (s *Store) ChangeDatabase(id, accountID string, change func(*Database) bool) (bool, error) {
	key := "/d/" + accountID + "/" + id
	c, cancel := ctx()
	defer cancel()
	res, err := s.cli.Get(c, key)
	if err != nil {
		return false, wrap(err)
	}
	if len(res.Kvs) == 0 {
		return false, nil
	}
	var d Database
	if err := json.Unmarshal(res.Kvs[0].Value, &d); err != nil {
		return false, err
	}
	if !change(&d) {
		return false, nil
	}
	txn, err := s.cli.Txn(c).
		If(clientv3.Compare(clientv3.ModRevision(key), "=", res.Kvs[0].ModRevision)).
		Then(clientv3.OpPut(key, enc(d))).Commit()
	if err != nil {
		return false, wrap(err)
	}
	return txn.Succeeded, nil
}

// MariaPrimary는 MariaDB 엔진의 주 노드 기록이다. MariaDB 엔진의 DB는 모두 이 한 노드가 쓰기를 받는다.
type MariaPrimary struct {
	Node  string
	Host  string // 다른 노드가 복제하러 접속하는 주소
	Port  int
	Epoch uint64 // 주 노드가 바뀔 때마다 커진다
	// Down은 주 노드가 스스로 적는다: 서비스는 살아 있는데 전용 MariaDB가 죽었다. 복제본이 이것을 보고 바로 이어받는다.
	Down bool `json:",omitempty"`
}

const mariaPrimaryKey = "/maria/primary"

// GetMariaPrimary는 기록과, 고칠 때 넘겨줄 판 번호를 돌려준다. 기록이 없으면 nil과 0이다.
func (s *Store) GetMariaPrimary() (*MariaPrimary, int64, error) {
	c, cancel := ctx()
	defer cancel()
	res, err := s.cli.Get(c, mariaPrimaryKey)
	if err != nil {
		return nil, 0, wrap(err)
	}
	if len(res.Kvs) == 0 {
		return nil, 0, nil
	}
	var p MariaPrimary
	if err := json.Unmarshal(res.Kvs[0].Value, &p); err != nil {
		return nil, 0, err
	}
	return &p, res.Kvs[0].ModRevision, nil
}

// SetMariaPrimary는 기록이 rev 그대로일 때만 p로 바꾼다 (rev가 0이면 기록이 없을 때만 만든다).
// 두 노드가 동시에 주 노드가 되려 해도 하나만 된다.
func (s *Store) SetMariaPrimary(rev int64, p MariaPrimary) (bool, error) {
	c, cancel := ctx()
	defer cancel()
	res, err := s.cli.Txn(c).
		If(clientv3.Compare(clientv3.ModRevision(mariaPrimaryKey), "=", rev)).
		Then(clientv3.OpPut(mariaPrimaryKey, enc(p))).Commit()
	if err != nil {
		return false, wrap(err)
	}
	return res.Succeeded, nil
}

func (s *Store) DatabaseByName(accountID, name string) (*Database, error) {
	id, err := s.getString("/dn/" + accountID + "/" + name)
	if err != nil || id == "" {
		return nil, err
	}
	return s.GetDatabase(id, accountID)
}

func (s *Store) ListDatabases(accountID string) ([]Database, error) {
	c, cancel := ctx()
	defer cancel()
	res, err := s.cli.Get(c, "/d/"+accountID+"/", clientv3.WithPrefix())
	if err != nil {
		return nil, wrap(err)
	}
	out := make([]Database, 0, len(res.Kvs))
	for _, kv := range res.Kvs {
		var d Database
		if json.Unmarshal(kv.Value, &d) == nil {
			out = append(out, d)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, nil
}

func (s *Store) CountDatabases(accountID string) (int64, error) {
	return s.count("/d/" + accountID + "/")
}

func (s *Store) DeleteDatabase(id, accountID string) (bool, error) {
	d, err := s.GetDatabase(id, accountID)
	if err != nil || d == nil {
		return false, err
	}
	c, cancel := ctx()
	defer cancel()
	_, err = s.cli.Txn(c).Then(
		clientv3.OpDelete("/d/"+accountID+"/"+id),
		clientv3.OpDelete("/dn/"+accountID+"/"+d.Name)).Commit()
	return err == nil, wrap(err)
}

// Primary는 서비스 전용 MariaDB를 쓰지 않는 클러스터의 주 노드 기록이다 (MariaDB를 쓰면 MariaPrimary가 그 구실을 한다).
// SQLite 엔진의 DB는 모두 이 한 노드가 받는다.
type Primary struct {
	Node  string
	Epoch uint64 // 주 노드가 바뀔 때마다 커진다
}

const primaryKey = "/primary"

// GetPrimary는 기록과, 고칠 때 넘겨줄 판 번호를 돌려준다. 기록이 없으면 nil과 0이다.
func (s *Store) GetPrimary() (*Primary, int64, error) {
	c, cancel := ctx()
	defer cancel()
	res, err := s.cli.Get(c, primaryKey)
	if err != nil {
		return nil, 0, wrap(err)
	}
	if len(res.Kvs) == 0 {
		return nil, 0, nil
	}
	var p Primary
	if err := json.Unmarshal(res.Kvs[0].Value, &p); err != nil {
		return nil, 0, err
	}
	return &p, res.Kvs[0].ModRevision, nil
}

// SetPrimary는 기록이 rev 그대로일 때만 p로 바꾼다 (rev가 0이면 기록이 없을 때만 만든다).
func (s *Store) SetPrimary(rev int64, p Primary) (bool, error) {
	c, cancel := ctx()
	defer cancel()
	res, err := s.cli.Txn(c).
		If(clientv3.Compare(clientv3.ModRevision(primaryKey), "=", rev)).
		Then(clientv3.OpPut(primaryKey, enc(p))).Commit()
	if err != nil {
		return false, wrap(err)
	}
	return res.Succeeded, nil
}

// AllDatabases는 모든 계정의 DB 기록이다.
func (s *Store) AllDatabases() ([]Database, error) {
	c, cancel := ctx()
	defer cancel()
	res, err := s.cli.Get(c, "/d/", clientv3.WithPrefix())
	if err != nil {
		return nil, wrap(err)
	}
	out := make([]Database, 0, len(res.Kvs))
	for _, kv := range res.Kvs {
		var d Database
		if json.Unmarshal(kv.Value, &d) == nil {
			out = append(out, d)
		}
	}
	return out, nil
}
