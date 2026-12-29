package control

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
)

type UsageDay struct {
	Day                         string
	Requests, BytesIn, BytesOut int64
}

func usageKey(accountID, day, node string) string { return "/u/" + accountID + "/" + day + "/" + node }

// AddUsage는 메모리에 더해 두고, 2초마다 합의 저장소에 쓴다. 요청마다 합의를 거치면 느려지기 때문이다.
// 노드가 갑자기 죽으면 마지막 2초의 사용량은 잃는다.
func (s *Store) AddUsage(accountID, day string, requests, bytesIn, bytesOut int64) error {
	id := accountID + "/" + day
	s.mu.Lock()
	u := s.usage[id]
	s.mu.Unlock()
	if u == nil {
		// 이 노드가 다시 뜬 뒤라면 전에 쓴 값에서 이어 간다
		loaded := &UsageDay{Day: day}
		if _, err := s.get(usageKey(accountID, day, s.node), loaded); err != nil {
			return err
		}
		s.mu.Lock()
		if u = s.usage[id]; u == nil {
			u = loaded
			s.usage[id] = u
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	u.Requests += requests
	u.BytesIn += bytesIn
	u.BytesOut += bytesOut
	s.dirty[id] = true
	s.mu.Unlock()
	return nil
}

func (s *Store) flushLoop() {
	defer close(s.done)
	t := time.NewTicker(flushEvery)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			c, cancel := context.WithTimeout(context.Background(), flushEvery)
			go func() { // 종료가 시작되면 쓰던 것을 멈춘다
				select {
				case <-s.stop:
					cancel()
				case <-c.Done():
				}
			}()
			_ = s.flushUsage(c)
			cancel()
		}
	}
}

// flushUsage는 바뀐 사용량을 적는다. 못 적은 것은 다음 차례에 다시 적는다.
func (s *Store) flushUsage(c context.Context) error {
	s.mu.Lock()
	pending := map[string]UsageDay{}
	for id := range s.dirty {
		pending[id] = *s.usage[id]
	}
	clear(s.dirty)
	s.mu.Unlock()

	var first error
	for id, u := range pending {
		account, day, _ := strings.Cut(id, "/")
		_, err := s.cli.Put(c, usageKey(account, day, s.node), enc(u))
		if err != nil {
			s.mu.Lock()
			s.dirty[id] = true // 다음에 다시 쓴다
			s.mu.Unlock()
			if first == nil {
				first = wrap(err)
			}
		}
	}
	return first
}

// ListUsage는 모든 노드의 사용량을 날짜별로 합쳐, 최근 날짜부터 days개 돌려준다.
func (s *Store) ListUsage(accountID string, days int) ([]UsageDay, error) {
	c, cancel := ctx()
	defer cancel()
	prefix := "/u/" + accountID + "/"
	res, err := s.cli.Get(c, prefix, clientv3.WithPrefix())
	if err != nil {
		return nil, wrap(err)
	}
	total := map[string]*UsageDay{}
	add := func(day string, u UsageDay) {
		t := total[day]
		if t == nil {
			t = &UsageDay{Day: day}
			total[day] = t
		}
		t.Requests += u.Requests
		t.BytesIn += u.BytesIn
		t.BytesOut += u.BytesOut
	}
	for _, kv := range res.Kvs {
		day, node, _ := strings.Cut(strings.TrimPrefix(string(kv.Key), prefix), "/")
		if node == s.node {
			continue // 이 노드의 값은 아직 쓰지 않은 것까지 메모리에서 읽는다
		}
		var u UsageDay
		if json.Unmarshal(kv.Value, &u) == nil {
			add(day, u)
		}
	}
	mine := map[string]bool{}
	s.mu.Lock()
	for id, u := range s.usage {
		if account, day, _ := strings.Cut(id, "/"); account == accountID {
			add(day, *u)
			mine[day] = true
		}
	}
	s.mu.Unlock()
	for _, kv := range res.Kvs {
		day, node, _ := strings.Cut(strings.TrimPrefix(string(kv.Key), prefix), "/")
		if node != s.node || mine[day] {
			continue // 메모리에 없는 날(다시 뜨기 전의 기록)만 저장된 값을 쓴다
		}
		var u UsageDay
		if json.Unmarshal(kv.Value, &u) == nil {
			add(day, u)
		}
	}
	out := make([]UsageDay, 0, len(total))
	for _, u := range total {
		out = append(out, *u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Day > out[j].Day })
	if len(out) > days {
		out = out[:days]
	}
	return out, nil
}
