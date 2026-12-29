package replica

import (
	"context"
	"encoding/json"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/control"
)

// 이 파일은 주 노드가 다른 노드에 있는 DB를 가져오는 부분이다 (주 노드를 정하는 것은 primary.go).
// 방법은 둘이다. 그 DB를 가진 노드가 살아 있으면 넘겨 달라고 하고(askYield → 그 노드의 Yield),
// 죽었으면 남은 노드 가운데 가장 앞선 복제본으로 이어받는다(Failover → Promise, Promote).

// TakeOver는 다른 노드에 있는 DB를 주 노드인 이 노드로 가져온다. 이 노드가 주 노드가 아니면 하지 않는다.
func (r *Replicator) TakeOver(ctx context.Context, rec *control.Database) error {
	if !r.Enabled() {
		return ErrNoFailover
	}
	defer r.taking.lock(rec.ID)()
	// 가장 앞선 복제본이 다른 노드에 있으면 그 노드가 먼저 이어받고(1번째), 이 노드가 넘겨받는다(2번째).
	for range 3 {
		cur, err := r.opt.Store.GetDatabase(rec.ID, rec.AccountID)
		if err != nil {
			return err
		}
		if cur == nil || cur.Node == r.opt.Self {
			return nil
		}
		if r.Primary() != r.opt.Self {
			return ErrNoFailover
		}
		r.setAside(cur.AccountID, cur.ID)
		if p := r.peer(ctx, cur.Node); p != nil && p.Alive && p.URL != "" {
			err = r.askYield(ctx, *p, cur)
		} else {
			err = r.Failover(ctx, cur)
		}
		if err != nil {
			return err
		}
	}
	return ErrNoFailover
}

// setAside는 이 노드가 예전에 주 노드였을 때의 파일이 남아 있으면 치워 둔다.
// 그대로 두면 넘겨받은 뒤에 그 옛 파일을 지금 것으로 알고 열게 된다.
func (r *Replicator) setAside(account, id string) {
	if _, err := os.Stat(r.primaryFile(account, id)); err != nil {
		return
	}
	defer r.opt.LockDB(id)()
	if rec, err := r.opt.Store.GetDatabase(id, account); err != nil || rec == nil || rec.Node == r.opt.Self {
		return
	}
	r.demote(account, id)
}

func (r *Replicator) askYield(ctx context.Context, p Peer, rec *control.Database) error {
	c, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	code, body, err := r.call(c, p, "POST", dbPath(rec.AccountID, rec.ID, "yield")+"?to="+url.QueryEscape(r.opt.Self), nil)
	var reply struct{ Epoch uint64 }
	if err != nil || code != 200 || json.Unmarshal(body, &reply) != nil || reply.Epoch == 0 {
		return ErrNoFailover
	}
	defer r.opt.LockDB(rec.ID)()
	unlock := r.recv.lock(rec.ID)
	if readState(r.replicaFile(rec.AccountID, rec.ID)+".state") != nil {
		err = r.adoptLocked(rec.AccountID, rec.ID)
	}
	unlock()
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.prim[rec.ID] = &State{Epoch: reply.Epoch}
	r.mu.Unlock()
	log.Printf("replica: took database %s over from %s (epoch %d)", rec.ID, p.Name, reply.Epoch)
	if cur, err := r.opt.Store.GetDatabase(rec.ID, rec.AccountID); err == nil && cur != nil && cur.Node == r.opt.Self {
		r.Sync(cur)
	}
	return nil
}

// Yield는 이 노드가 가진 DB를 주 노드 to에게 넘긴다. 새 세대 번호를 돌려준다.
//
// DB를 잠근 채로 한다: to의 복제본을 이 노드의 파일과 같게 맞추고, 그 뒤에 기록을 바꾼다.
// 그 사이에 쓰기가 끼어들지 못하므로 넘기면서 잃는 쓰기가 없다. 넘긴 뒤 이 노드의 파일은 복제본이 된다.
func (r *Replicator) Yield(ctx context.Context, account, id, to string) (uint64, error) {
	if !r.Enabled() || !valid(account, id) || to == r.opt.Self || r.Primary() != to {
		return 0, ErrNoFailover
	}
	p := r.peer(ctx, to)
	if p == nil || !p.Alive || p.URL == "" {
		return 0, ErrNoFailover
	}
	defer r.opt.LockDB(id)()
	rec, err := r.opt.Store.GetDatabase(id, account)
	if err != nil {
		return 0, err
	}
	if rec == nil || rec.Node != r.opt.Self {
		return 0, ErrMoved
	}
	r.Adopt(account, id)
	file := r.primaryFile(account, id)
	if _, err := os.Stat(file); err != nil {
		return 0, ErrNoFailover
	}
	var st State
	same := false
	for range 3 {
		s, err := r.state(rec)
		if err != nil {
			return 0, err
		}
		st = *s
		if got := r.peerState(ctx, *p, account, id, false); got != nil && got.Epoch == st.Epoch && got.Seq == st.Seq {
			same = true
			break
		}
		data, err := r.sendSnapshot(ctx, *p, rec, st)
		if err == nil {
			same = true
			break
		}
		// 끝나지 않은 이어받기의 약속이 남아 있으면 번호를 그만큼 올려 다시 보낸다
		var stale staleReply
		if json.Unmarshal(data, &stale) != nil || stale.Promise == 0 {
			return 0, err
		}
		epoch, err := r.bump(rec, stale.Promise)
		if err != nil {
			return 0, err
		}
		r.mu.Lock()
		r.prim[id] = &State{Epoch: epoch}
		r.mu.Unlock()
	}
	if !same {
		return 0, ErrNoFailover
	}
	next := rec.Epoch + 1
	ok, err := r.opt.Store.ChangeDatabase(id, account, func(d *control.Database) bool {
		if d.Node != r.opt.Self || d.Epoch != rec.Epoch {
			return false
		}
		d.Node, d.Epoch = to, next
		return true
	})
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, ErrMoved
	}
	// 기록을 바꾼 뒤에 파일을 복제본 자리로 옮긴다. 이 사이에 죽으면 주기 작업이 파일을 치워 두고 새 주 노드가 다시 보낸다.
	unlock := r.recv.lock(id)
	copyFile := r.replicaFile(account, id)
	_ = os.MkdirAll(filepath.Dir(copyFile), 0o700)
	os.Remove(copyFile + ".state")
	if err := os.Rename(file, copyFile); err == nil {
		_ = writeJSONFile(copyFile+".state", State{Epoch: st.Epoch, Seq: st.Seq})
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal", ".repl"} {
		os.Remove(file + suffix)
	}
	unlock()
	r.mu.Lock()
	delete(r.prim, id)
	r.mu.Unlock()
	log.Printf("replica: handed database %s over to %s (epoch %d)", id, to, next)
	return next, nil
}

// Failover는 가진 노드가 죽은 DB를 가장 최신 복제본을 가진 노드가 이어받게 한다. 주 노드가 부른다 (TakeOver).
// 고른 노드가 이 노드가 아니면, 그 노드가 이어받은 뒤에 TakeOver가 이 노드로 넘겨받는다.
//
// 순서: (1) 옛 주 노드를 뺀 모든 노드에게 "이제 새 번호보다 낮은 것은 받지 않겠다"는 약속과 함께
// 복제본이 어디까지 왔는지 묻는다. 한 곳이라도 답하지 않으면 그만둔다: 그 노드만 가진 쓰기가 있을 수 있다.
// (2) 가장 앞선 노드에게 주 노드가 되라고 한다. 그 노드는 합의 저장소의 기록을 바꾼 뒤에 자기 복제본을 연다.
//
// 약속 때문에, 죽은 줄 알았던 옛 주 노드가 그 사이에 보낸 쓰기는 어느 노드에도 받아들여지지 않는다.
func (r *Replicator) Failover(ctx context.Context, rec *control.Database) error {
	if !r.Enabled() {
		return ErrNoFailover
	}
	peers, err := r.opt.Peers(ctx)
	if err != nil {
		return err
	}
	epoch := rec.Epoch + 1
	type candidate struct {
		name string
		peer *Peer // nil이면 이 노드
		st   *State
	}
	cands := []candidate{{name: r.opt.Self, st: r.Promise(rec.AccountID, rec.ID, epoch)}}
	for _, p := range peers {
		if p.Name == rec.Node {
			continue
		}
		if !p.Alive || p.URL == "" {
			return ErrNoFailover
		}
		c, cancel := context.WithTimeout(ctx, 10*time.Second)
		code, body, err := r.call(c, p, "POST", dbPath(rec.AccountID, rec.ID, "promise")+"?epoch="+u64(epoch), nil)
		cancel()
		var reply struct {
			Copy bool
			State
		}
		if err != nil || code != 200 || json.Unmarshal(body, &reply) != nil {
			return ErrNoFailover
		}
		c2 := candidate{name: p.Name, peer: &p}
		if reply.Copy {
			c2.st = &State{Epoch: reply.Epoch, Seq: reply.Seq}
		}
		cands = append(cands, c2)
	}
	var best *candidate
	for i := range cands {
		c := &cands[i]
		if c.st == nil {
			continue
		}
		// 같은 데까지 왔으면 먼저 넣은 이 노드를 고른다: 주 노드가 바로 이어받는다
		if best == nil || c.st.newerThan(best.st) {
			best = c
		}
	}
	if best == nil {
		return ErrNoFailover // 복제본을 가진 노드가 없다
	}
	if best.peer == nil {
		return r.Promote(rec.AccountID, rec.ID, rec.Node, epoch)
	}
	q := url.Values{"epoch": {u64(epoch)}, "from": {rec.Node}}
	code, _, err := r.call(ctx, *best.peer, "POST", dbPath(rec.AccountID, rec.ID, "promote")+"?"+q.Encode(), nil)
	if err != nil || code != 200 {
		return ErrNoFailover
	}
	return nil
}

func (r *Replicator) readPromise(file string) uint64 {
	b, _ := os.ReadFile(file + ".promise")
	n, _ := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	return n
}

// Promise는 이 노드가 epoch보다 낮은 번호의 쓰기를 더 받지 않게 하고, 복제본의 상태를 돌려준다 (없으면 nil).
func (r *Replicator) Promise(account, id string, epoch uint64) *State {
	if !valid(account, id) {
		return nil
	}
	defer r.recv.lock(id)()
	file := r.replicaFile(account, id)
	if epoch > r.readPromise(file) {
		_ = os.MkdirAll(filepath.Dir(file), 0o700)
		_ = os.WriteFile(file+".promise", []byte(u64(epoch)), 0o600)
	}
	return readState(file + ".state")
}

// Promote는 이 노드를 그 DB의 주 노드로 만든다. from은 옛 주 노드, epoch는 새 번호다.
func (r *Replicator) Promote(account, id, from string, epoch uint64) error {
	if !valid(account, id) {
		return ErrNoFailover
	}
	defer r.opt.LockDB(id)()
	unlock := r.recv.lock(id)
	if readState(r.replicaFile(account, id)+".state") == nil {
		unlock()
		// 다른 요청이 먼저 이 노드를 주 노드로 만들었을 수 있다
		if rec, err := r.opt.Store.GetDatabase(id, account); err == nil && rec != nil && rec.Node == r.opt.Self {
			return nil
		}
		return ErrNoFailover
	}
	var rec control.Database
	ok, err := r.opt.Store.ChangeDatabase(id, account, func(d *control.Database) bool {
		if d.Node != from || d.Epoch != epoch-1 {
			return false
		}
		d.Node, d.Epoch = r.opt.Self, epoch
		rec = *d
		return true
	})
	if err != nil || !ok {
		unlock()
		if err == nil {
			err = ErrNoFailover
		}
		return err
	}
	// 기록을 바꾼 뒤에 파일을 옮긴다. 이 사이에 죽으면 다음에 adopt가 마저 옮긴다.
	err = r.adoptLocked(account, id)
	unlock()
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.prim[id] = &State{Epoch: epoch}
	r.mu.Unlock()
	log.Printf("replica: took over database %s from %s (epoch %d)", id, from, epoch)
	r.Sync(&rec)
	return nil
}

// adoptLocked는 복제본 파일을 주 노드의 자리로 옮긴다. 복제본 잠금을 잡고 불러야 한다.
func (r *Replicator) adoptLocked(account, id string) error {
	from, to := r.replicaFile(account, id), r.primaryFile(account, id)
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	// 예전에 주 노드였을 때의 파일이 아직 남아 있으면 덮어쓰지 않고 치워 둔다
	if _, err := os.Stat(to); err == nil {
		keep := r.staleFile(account, id)
		_ = os.MkdirAll(filepath.Dir(keep), 0o700)
		_ = os.Rename(to, keep)
	}
	for _, suffix := range []string{"-wal", "-shm", ".repl"} {
		os.Remove(to + suffix)
	}
	if err := os.Rename(from, to); err != nil {
		return err
	}
	os.Remove(from + ".state")
	return nil
}

// Adopt는 이 노드가 주 노드인데 파일이 아직 복제본 자리에 있으면 옮긴다 (이어받는 도중에 죽었던 경우).
func (r *Replicator) Adopt(account, id string) {
	if !r.Enabled() {
		return
	}
	if _, err := os.Stat(r.primaryFile(account, id)); err == nil {
		return
	}
	defer r.recv.lock(id)()
	if readState(r.replicaFile(account, id)+".state") != nil {
		_ = r.adoptLocked(account, id)
	}
}

// demote는 이 노드가 더 이상 주 노드가 아닌 DB의 파일을 치워 둔다. 호출하는 쪽이 그 DB를 잠그고 있어야 한다.
func (r *Replicator) demote(account, id string) {
	file, keep := r.primaryFile(account, id), r.staleFile(account, id)
	_ = os.MkdirAll(filepath.Dir(keep), 0o700)
	if err := os.Rename(file, keep); err != nil {
		os.Remove(file)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal", ".repl"} {
		os.Remove(file + suffix)
	}
	r.mu.Lock()
	delete(r.prim, id)
	r.mu.Unlock()
	log.Printf("replica: database %s now lives on another node; the old file is kept in stale/", id)
}
