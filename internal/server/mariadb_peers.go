package server

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/jeongSeungha/cloudinfra/internal/cluster"
)

// mariaPeers는 MariaDB 엔진이 다른 노드에 닿는 길이다.
type mariaPeers struct {
	node   *cluster.Node
	client *http.Client
	secret string
}

func (p *mariaPeers) Others(ctx context.Context) ([]string, error) {
	members, err := p.node.Members(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range members {
		if !m.Self {
			out = append(out, m.Name)
		}
	}
	return out, nil
}

func (p *mariaPeers) Alive(ctx context.Context, node string) bool {
	url, err := p.node.APIURL(ctx, node)
	return err == nil && url != ""
}

func (p *mariaPeers) Get(ctx context.Context, node, path string) (io.ReadCloser, error) {
	base, err := p.node.APIURL(ctx, node)
	if err != nil || base == "" {
		return nil, errors.New("노드 " + node + "가 응답하지 않습니다")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(hopHeader, p.secret)
	res, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 200 {
		res.Body.Close()
		return nil, errors.New("노드 " + node + ": " + res.Status)
	}
	return res.Body, nil
}
