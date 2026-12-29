package server

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"

	"github.com/jeongSeungha/cloudinfra/internal/apierr"
)

// hopHeader는 노드가 다른 노드에 요청을 넘길 때 붙인다. 값은 클러스터의 공유 비밀이다.
// 이 헤더가 맞는 요청은 한도와 사용량을 다시 세지 않고, 또 넘기지도 않는다.
const hopHeader = "X-Cloudinfra-Hop"

func (a *App) isHop(r *http.Request) bool {
	got := r.Header.Get(hopHeader)
	return a.opt.ClusterSecret != "" && got != "" &&
		subtle.ConstantTimeCompare([]byte(got), []byte(a.opt.ClusterSecret)) == 1
}

func nodeDown(node string) error {
	return apierr.New(503, "node_unavailable", "이 데이터가 있는 노드(%s)가 응답하지 않습니다. 잠시 후 다시 시도하세요.", node).WithHeader("Retry-After", "10")
}

// peerRequest는 node로 보낼 요청을 만든다. 호출한 사용자의 API 키를 그대로 실어 보내므로
// 받는 노드도 같은 계정으로 권한을 확인한다.
func (a *App) peerRequest(q *request, node, method, uri string, body io.Reader) (*http.Request, error) {
	base, err := a.node.APIURL(q.r.Context(), node)
	if err != nil || base == "" {
		return nil, nodeDown(node)
	}
	req, err := http.NewRequestWithContext(q.r.Context(), method, base+uri, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", q.r.Header.Get("Authorization"))
	req.Header.Set(hopHeader, a.opt.ClusterSecret)
	return req, nil
}

// forward는 요청을 데이터가 있는 노드로 넘기고 그 응답을 그대로 돌려준다.
func (a *App) forward(q *request, node string) error {
	if q.hop {
		// 넘겨받은 요청을 또 넘기지 않는다. 노드마다 보는 내용이 잠깐 다를 때 요청이 돌지 않게 한다.
		return nodeDown(node)
	}
	req, err := a.peerRequest(q, node, q.r.Method, q.r.URL.RequestURI(), q.r.Body)
	if err != nil {
		return err
	}
	req.ContentLength = q.r.ContentLength
	if ct := q.r.Header.Get("Content-Type"); ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	res, err := a.peers.Do(req)
	if err != nil {
		return nodeDown(node)
	}
	defer res.Body.Close()
	h := q.w.Header()
	for k, v := range res.Header {
		h[k] = v
	}
	h.Set("X-Cloudinfra-Node", node)
	q.w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(q.w, res.Body)
	return nil
}

// databaseList는 계정의 DB 목록을 돌려준다. 다른 노드에 있는 DB의 크기는 그 노드에 물어 채우고,
// 그 노드가 답하지 않으면 크기를 비워 둔다.
func (a *App) databaseList(q *request) ([]map[string]any, error) {
	list, err := a.dbs.List(q.account.ID)
	if err != nil {
		return nil, err
	}
	self := a.node.Name()
	remote := map[string]map[string]int64{} // 노드 → DB id → 크기. 답이 없으면 nil
	out := make([]map[string]any, 0, len(list))
	for _, d := range list {
		row := map[string]any{"id": d.ID, "name": d.Name, "node": d.Node, "created_at": d.CreatedAt, "bytes": d.Bytes, "engine": d.Engine}
		if d.Login != "" {
			row["login"] = d.Login
		}
		if d.Node != self && !q.hop {
			sizes, asked := remote[d.Node]
			if !asked {
				sizes = a.peerSizes(q, d.Node)
				remote[d.Node] = sizes
			}
			if size, ok := sizes[d.ID]; ok {
				row["bytes"] = size
			} else {
				row["bytes"] = nil
			}
		}
		out = append(out, row)
	}
	return out, nil
}

func (a *App) peerSizes(q *request, node string) map[string]int64 {
	req, err := a.peerRequest(q, node, "GET", "/v1/databases", nil)
	if err != nil {
		return nil
	}
	res, err := a.peers.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	var body struct {
		Databases []struct {
			ID, Node string
			Bytes    int64
		}
	}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&body) != nil {
		return nil
	}
	sizes := map[string]int64{}
	for _, d := range body.Databases {
		if d.Node == node {
			sizes[d.ID] = d.Bytes
		}
	}
	return sizes
}
