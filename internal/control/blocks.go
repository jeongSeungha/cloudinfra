package control

import (
	"encoding/json"
	"sort"
	"strings"

	clientv3 "go.etcd.io/etcd/client/v3"
)

// Block은 접속을 막은 주소 하나다. 모든 노드가 같은 목록을 본다.
type Block struct {
	Addr   string `json:"addr"`             // IP 하나, 또는 대역 (CIDR)
	Reason string `json:"reason,omitempty"` // 왜 막았는지
	By     string `json:"by"`               // 막은 관리자의 아이디. 서비스가 스스로 막았으면 "auto"
	// Auto는 서비스가 직접 접속의 로그인 실패를 세어 스스로 막은 것이다. 직접 접속만 막는다.
	// 관리자가 막은 것은 웹 화면과 API까지 막는다.
	Auto    bool  `json:"auto,omitempty"`
	Created int64 `json:"created"`
	Until   int64 `json:"until,omitempty"` // 이때까지 막는다 (유닉스 시각). 0이면 풀 때까지
}

func blockKey(addr string) string { return "/blk/" + strings.ReplaceAll(addr, "/", "_") }

func (s *Store) PutBlock(b Block) error {
	c, cancel := ctx()
	defer cancel()
	_, err := s.cli.Put(c, blockKey(b.Addr), enc(b))
	return wrap(err)
}

func (s *Store) GetBlock(addr string) (*Block, error) {
	var b Block
	ok, err := s.get(blockKey(addr), &b)
	if err != nil || !ok {
		return nil, err
	}
	return &b, nil
}

func (s *Store) DeleteBlock(addr string) (bool, error) {
	c, cancel := ctx()
	defer cancel()
	res, err := s.cli.Delete(c, blockKey(addr))
	if err != nil {
		return false, wrap(err)
	}
	return res.Deleted > 0, nil
}

// ListBlocks는 막은 주소를 모두 돌려준다 (끝난 것도 들어 있다. 부르는 쪽이 가린다).
func (s *Store) ListBlocks() ([]Block, error) {
	c, cancel := ctx()
	defer cancel()
	res, err := s.cli.Get(c, "/blk/", clientv3.WithPrefix())
	if err != nil {
		return nil, wrap(err)
	}
	var out []Block
	for _, kv := range res.Kvs {
		var b Block
		if json.Unmarshal(kv.Value, &b) == nil && b.Addr != "" {
			out = append(out, b)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Created > out[j].Created })
	return out, nil
}
