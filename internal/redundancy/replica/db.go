package replica

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/control"
)

// State identifies how far a copy of a database has got.
// (Epoch, Seq)가 큰 쪽이 더 최신이다.
type State struct {
	Epoch uint64 `json:"epoch"` // DB 기록의 Epoch. 주 노드가 번호를 새로 세기 시작할 때마다 커진다
	Seq   uint64 `json:"seq"`   // 그 뒤로 적용한 쓰기의 수
	Hash  string `json:"hash,omitempty"`
}

func (s *State) newerThan(o *State) bool {
	return s.Epoch > o.Epoch || (s.Epoch == o.Epoch && s.Seq > o.Seq)
}

func (r *Replicator) primaryFile(account, id string) string {
	return filepath.Join(r.opt.DataDir, "dbs", account, id+".db")
}
func (r *Replicator) replicaFile(account, id string) string {
	return filepath.Join(r.opt.DataDir, "replicas", account, id+".db")
}

// 주 노드에서 내려온 노드가 가지고 있던 파일을 두는 곳. 복제되지 못한 쓰기가 들어 있을 수 있어 지우지 않는다.
func (r *Replicator) staleFile(account, id string) string {
	return filepath.Join(r.opt.DataDir, "stale", account, id+".db")
}

func (r *Replicator) findPrimary(id string) string {
	m, _ := filepath.Glob(filepath.Join(r.opt.DataDir, "dbs", "*", id+".db"))
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

func writeJSONFile(path string, v any) error {
	b, _ := json.Marshal(v)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readState(path string) *State {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var st State
	if json.Unmarshal(b, &st) != nil || st.Epoch == 0 {
		return nil
	}
	return &st
}

func fileHash(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Init는 방금 만든 DB의 번호를 정한다.
func (r *Replicator) Init(id string, epoch uint64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.prim[id] = &State{Epoch: epoch}
	r.mu.Unlock()
}

// state는 이 노드가 주 노드인 DB의 상태다. 호출하는 쪽이 그 DB를 잠그고 있어야 한다.
// 이어서 셀 수 있는 번호가 없으면(비정상 종료 뒤) DB 기록의 Epoch를 올리고 0부터 다시 센다.
// rec.Epoch는 지금 값으로 고쳐 둔다.
func (r *Replicator) state(rec *control.Database) (*State, error) {
	file := r.primaryFile(rec.AccountID, rec.ID)
	r.mu.Lock()
	st := r.prim[rec.ID]
	r.mu.Unlock()
	if st == nil {
		// 지난번에 정상 종료했으면 그때 적어 둔 값에서 이어서 센다. 한 번 읽으면 지운다:
		// 이번에 비정상 종료하면 다음에는 이 값을 믿을 수 없기 때문이다.
		st = readState(file + ".repl")
		os.Remove(file + ".repl")
	}
	if st == nil || st.Epoch != rec.Epoch {
		epoch, err := r.bump(rec, rec.Epoch+1)
		if err != nil {
			return nil, err
		}
		st = &State{Epoch: epoch}
	}
	r.mu.Lock()
	r.prim[rec.ID] = st
	r.mu.Unlock()
	return st, nil
}

// bump는 DB 기록의 Epoch를 atLeast 이상으로 올린다. 이 노드가 주 노드가 아니게 됐으면 ErrMoved다.
func (r *Replicator) bump(rec *control.Database, atLeast uint64) (uint64, error) {
	for range 5 {
		moved := false
		var epoch uint64
		ok, err := r.opt.Store.ChangeDatabase(rec.ID, rec.AccountID, func(d *control.Database) bool {
			if d.Node != r.opt.Self {
				moved = true
				return false
			}
			d.Epoch = max(d.Epoch+1, atLeast)
			epoch = d.Epoch
			return true
		})
		if err != nil {
			return 0, err
		}
		if moved {
			return 0, ErrMoved
		}
		if ok {
			rec.Epoch = epoch
			return epoch, nil
		}
	}
	return 0, ErrMoved
}

func dbPath(account, id, action string) string {
	return "/internal/db/" + account + "/" + id + "/" + action
}

// staleReply는 받는 노드가 "그 번호는 옛것이다"라고 답했을 때의 내용이다.
type staleReply struct {
	Promise uint64 `json:"promise"` // 이 값보다 작은 Epoch는 받지 않는다
}

// Ship sends one write to the other nodes. tx가 nil이면 할 일이 없다.
// 호출하는 쪽이 그 DB를 잠그고 있고, SQLite 연결을 닫은 뒤여야 한다 (그래야 파일이 온전하다).
// 다른 노드 한 곳 이상이 받아 적어야 nil을 돌려준다.
func (r *Replicator) Ship(rec *control.Database, tx *Tx) error {
	if !r.Enabled() || tx == nil {
		return nil
	}
	st, err := r.state(rec)
	if err != nil {
		return err
	}
	prev := st.Seq
	st.Seq++

	var body []byte
	if !tx.Whole {
		buf := bytes.NewBuffer(make([]byte, 0, len(tx.Pages)*(tx.PageSize+4)))
		for n, p := range tx.Pages {
			_ = binary.Write(buf, binary.BigEndian, n)
			buf.Write(p)
		}
		body = buf.Bytes()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ok, promised := r.send(ctx, rec, *st, prev, tx, body)
	if promised > 0 || ok < 1 {
		// 다른 노드가 이 노드를 옛 주 노드로 보고 있을 수 있다. 기록을 다시 읽어 확인한다.
		cur, err := r.opt.Store.GetDatabase(rec.ID, rec.AccountID)
		if err != nil {
			return err
		}
		if cur == nil || cur.Node != r.opt.Self {
			return ErrMoved
		}
		if promised > 0 {
			// 이어받기가 시작됐다가 끝나지 않았다. 번호를 올려 다시 주 노드임을 알리고 파일을 통째로 보낸다.
			epoch, err := r.bump(cur, promised)
			if err != nil {
				return err
			}
			rec.Epoch = epoch
			st.Epoch, st.Seq = epoch, 0
			ok, _ = r.send(ctx, rec, *st, 0, tx, nil)
		}
	}
	if ok < 1 && !r.alone() {
		return ErrNotReplicated
	}
	return nil
}

// send는 쓰기 하나를 살아 있는 노드 모두에 보낸다. body가 nil이면 파일을 통째로 보낸다.
// 받은 노드의 수와, 옛 번호라며 거절한 노드가 알려 준 가장 큰 약속 번호를 돌려준다.
func (r *Replicator) send(ctx context.Context, rec *control.Database, st State, prev uint64, tx *Tx, body []byte) (ok int, promised uint64) {
	q := url.Values{"epoch": {u64(st.Epoch)}, "prev": {u64(prev)}, "seq": {u64(st.Seq)},
		"page_size": {strconv.Itoa(tx.PageSize)}, "db_pages": {u64(uint64(tx.DBPages))}}
	var mu sync.Mutex
	note := func(data []byte) {
		var s staleReply
		if json.Unmarshal(data, &s) == nil && s.Promise > 0 {
			mu.Lock()
			promised = max(promised, s.Promise)
			mu.Unlock()
		}
	}
	ok = r.each(ctx, func(p Peer) error {
		if body != nil {
			c, cancel := context.WithTimeout(ctx, 5*time.Second)
			code, data, err := r.call(c, p, "POST", dbPath(rec.AccountID, rec.ID, "apply")+"?"+q.Encode(), body)
			cancel()
			if err == nil && code == 200 {
				return nil
			}
			if err == nil && code == 409 {
				note(data)
			}
		}
		// 그 노드의 복제본이 없거나 순서가 맞지 않는다. 파일을 통째로 보낸다.
		data, err := r.sendSnapshot(ctx, p, rec, st)
		note(data)
		return err
	})
	return ok, promised
}

func u64(n uint64) string { return strconv.FormatUint(n, 10) }

// sendSnapshot은 파일을 통째로 보낸다. 거절당하면 그 응답의 내용도 돌려준다.
func (r *Replicator) sendSnapshot(ctx context.Context, p Peer, rec *control.Database, st State) ([]byte, error) {
	f, err := os.Open(r.primaryFile(rec.AccountID, rec.ID))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	q := url.Values{"epoch": {u64(st.Epoch)}, "seq": {u64(st.Seq)}}
	res, err := r.do(ctx, p, "PUT", dbPath(rec.AccountID, rec.ID, "snapshot")+"?"+q.Encode(), f, info.Size())
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		data, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return data, fmt.Errorf("snapshot to %s: %d", p.Name, res.StatusCode)
	}
	return nil, nil
}

// Sync는 복제본이 주 노드와 같은 데까지 왔는지 보고, 아니면 파일을 통째로 보낸다.
// 호출하는 쪽이 그 DB를 잠그고 있어야 한다. 맞춘(또는 이미 맞는) 노드의 수를 돌려준다.
func (r *Replicator) Sync(rec *control.Database) int {
	if !r.Enabled() {
		return 0
	}
	if _, err := os.Stat(r.primaryFile(rec.AccountID, rec.ID)); err != nil {
		return 0
	}
	s, err := r.state(rec)
	if err != nil {
		return 0
	}
	st := *s
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	return r.each(ctx, func(p Peer) error {
		if got := r.peerState(ctx, p, rec.AccountID, rec.ID, false); got != nil && got.Epoch == st.Epoch && got.Seq == st.Seq {
			return nil
		}
		_, err := r.sendSnapshot(ctx, p, rec, st)
		return err
	})
}

func (r *Replicator) peerState(ctx context.Context, p Peer, account, id string, hash bool) *State {
	path := dbPath(account, id, "state")
	if hash {
		path += "?hash=1"
	}
	c, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	code, body, err := r.call(c, p, "GET", path, nil)
	if err != nil || code != 200 {
		return nil
	}
	var st State
	if json.Unmarshal(body, &st) != nil || st.Epoch == 0 {
		return nil
	}
	return &st
}

// Forget는 DB를 지울 때 부른다. 다른 노드의 복제본도 지우게 한다 (못 지운 것은 그 노드가 나중에 치운다).
func (r *Replicator) Forget(account, id string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	delete(r.prim, id)
	r.mu.Unlock()
	os.Remove(r.primaryFile(account, id) + ".repl")
	if !r.Enabled() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r.each(ctx, func(p Peer) error {
		_, _, err := r.call(ctx, p, "DELETE", dbPath(account, id, "copy"), nil)
		return err
	})
}

// CopyStatus is one node's copy of a database, as seen from the primary.
type CopyStatus struct {
	Node      string `json:"node"`
	Alive     bool   `json:"alive"`
	InSync    bool   `json:"in_sync"`   // 주 노드와 같은 쓰기까지 적용했다
	Identical bool   `json:"identical"` // 파일 내용이 주 노드와 같다
}

// DBStatus는 복제본마다 주 노드와 같은지 실제 파일 내용을 비교해 알려 준다.
// 호출하는 쪽이 그 DB를 잠그고 있어야 한다.
func (r *Replicator) DBStatus(ctx context.Context, rec *control.Database) (State, []CopyStatus) {
	copies := []CopyStatus{}
	if !r.Enabled() {
		return State{}, copies
	}
	s, err := r.state(rec)
	if err != nil {
		return State{}, copies
	}
	st := *s
	mine := fileHash(r.primaryFile(rec.AccountID, rec.ID))
	peers, _ := r.opt.Peers(ctx)
	out := make([]CopyStatus, len(peers))
	var wg sync.WaitGroup
	for i, p := range peers {
		out[i] = CopyStatus{Node: p.Name, Alive: p.Alive}
		if !p.Alive || p.URL == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := r.peerState(ctx, p, rec.AccountID, rec.ID, true); got != nil {
				out[i].InSync = got.Epoch == st.Epoch && got.Seq == st.Seq
				out[i].Identical = mine != "" && got.Hash == mine
			}
		}()
	}
	wg.Wait()
	return st, out
}

// Resend는 내용이 주 노드와 다른 복제본에 파일을 통째로 다시 보낸다.
// 호출하는 쪽이 그 DB를 잠그고 있어야 한다.
func (r *Replicator) Resend(ctx context.Context, rec *control.Database) {
	if !r.Enabled() {
		return
	}
	s, err := r.state(rec)
	if err != nil {
		return
	}
	st := *s
	mine := fileHash(r.primaryFile(rec.AccountID, rec.ID))
	r.each(ctx, func(p Peer) error {
		if got := r.peerState(ctx, p, rec.AccountID, rec.ID, true); got != nil && got.Epoch == st.Epoch && got.Seq == st.Seq && got.Hash == mine {
			return nil
		}
		_, err := r.sendSnapshot(ctx, p, rec, st)
		return err
	})
}

func valid(account, id string) bool { return idRe.MatchString(account) && idRe.MatchString(id) }

// Apply writes the pages of one write into this node's copy.
// 이 복제본이 바로 앞의 쓰기(prev)까지 적용한 상태가 아니면 false를 돌려준다. 그러면 주 노드가 파일을 통째로 보낸다.
// promise는 이 노드가 약속한 번호다. 0이 아니면 보낸 쪽의 번호가 그보다 낮아 받지 않았다는 뜻이다.
func (r *Replicator) Apply(account, id string, st State, prev uint64, pageSize int, dbPages uint32, body []byte) (ok bool, promise uint64, err error) {
	if !valid(account, id) || pageSize < 512 || pageSize > 65536 || len(body)%(pageSize+4) != 0 {
		return false, 0, errors.New("replica: bad apply request")
	}
	defer r.recv.lock(id)()
	file := r.replicaFile(account, id)
	if p := r.readPromise(file); st.Epoch < p {
		return false, p, nil
	}
	have := readState(file + ".state")
	if have == nil || have.Epoch != st.Epoch || have.Seq != prev {
		return false, 0, nil
	}
	// 쓰는 도중에 죽으면 파일이 어중간해진다. 상태를 먼저 지워 두면 그런 복제본은 다음에 통째로 다시 받는다.
	os.Remove(file + ".state")
	f, err := os.OpenFile(file, os.O_RDWR, 0o600)
	if err != nil {
		return false, 0, nil
	}
	defer f.Close()
	for off := 0; off < len(body); off += pageSize + 4 {
		n := binary.BigEndian.Uint32(body[off:])
		if n == 0 {
			return false, 0, errors.New("replica: bad page number")
		}
		if _, err := f.WriteAt(body[off+4:off+4+pageSize], int64(n-1)*int64(pageSize)); err != nil {
			return false, 0, err
		}
	}
	if err := f.Truncate(int64(dbPages) * int64(pageSize)); err != nil {
		return false, 0, err
	}
	if err := f.Sync(); err != nil {
		return false, 0, err
	}
	return true, 0, writeJSONFile(file+".state", State{Epoch: st.Epoch, Seq: st.Seq})
}

// Snapshot replaces this node's copy with the whole file.
// promise가 0이 아니면 보낸 쪽의 번호가 옛것이라 받지 않았다는 뜻이다.
func (r *Replicator) Snapshot(account, id string, st State, body io.Reader) (promise uint64, err error) {
	if !valid(account, id) || st.Epoch == 0 {
		return 0, errors.New("replica: bad snapshot request")
	}
	defer r.recv.lock(id)()
	file := r.replicaFile(account, id)
	if p := r.readPromise(file); st.Epoch < p {
		return p, nil
	}
	if have := readState(file + ".state"); have != nil && have.Epoch > st.Epoch {
		return have.Epoch, nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return 0, err
	}
	tmp := file + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	_, err = io.Copy(f, body)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return 0, err
	}
	os.Remove(file + ".state")
	if err := os.Rename(tmp, file); err != nil {
		return 0, err
	}
	return 0, writeJSONFile(file+".state", State{Epoch: st.Epoch, Seq: st.Seq})
}

// CopyState reports how far this node's copy has got. 복제본이 없으면 nil.
func (r *Replicator) CopyState(account, id string, withHash bool) *State {
	if !valid(account, id) {
		return nil
	}
	defer r.recv.lock(id)()
	file := r.replicaFile(account, id)
	st := readState(file + ".state")
	if st != nil && withHash {
		st.Hash = fileHash(file)
	}
	return st
}

// DropCopy removes this node's copy.
func (r *Replicator) DropCopy(account, id string) {
	if !valid(account, id) {
		return
	}
	defer r.recv.lock(id)()
	file := r.replicaFile(account, id)
	for _, suffix := range []string{".state", "", ".part", ".promise"} {
		os.Remove(file + suffix)
	}
}

func (r *Replicator) repairDatabases() {
	for _, d := range ids(filepath.Join(r.opt.DataDir, "dbs")) {
		if r.stopping() {
			return
		}
		rec, err := r.opt.Store.GetDatabase(d[1], d[0])
		if err != nil {
			continue
		}
		func() {
			defer r.opt.LockDB(d[1])()
			file := r.primaryFile(d[0], d[1])
			switch {
			case rec == nil:
				// 지워진 DB다 (이 노드가 꺼져 있는 동안 지워졌다). 막 만드는 중인 DB는 건드리지 않는다.
				if info, err := os.Stat(file); err == nil && time.Since(info.ModTime()) > time.Minute {
					for _, suffix := range []string{"", "-wal", "-shm", "-journal", ".repl"} {
						os.Remove(file + suffix)
					}
				}
			case rec.Node != r.opt.Self:
				// 이 노드가 꺼져 있는 동안 다른 노드가 이어받았다
				r.demote(d[0], d[1])
			default:
				r.Sync(rec)
			}
		}()
	}
}

func (r *Replicator) dropOrphanCopies() {
	for _, d := range ids(filepath.Join(r.opt.DataDir, "replicas")) {
		if r.stopping() {
			return
		}
		rec, err := r.opt.Store.GetDatabase(d[1], d[0])
		switch {
		case err != nil:
		case rec == nil:
			// 목록에 없는 DB의 복제본은 지워진 DB의 것이다
			r.DropCopy(d[0], d[1])
		case rec.Node == r.opt.Self:
			// 이 노드가 주 노드다. 이어받다 만 것이면 마저 옮기고, 아니면 남은 복제본을 지운다.
			r.Adopt(d[0], d[1])
			if _, err := os.Stat(r.primaryFile(d[0], d[1])); err == nil {
				unlock := r.recv.lock(d[1])
				os.Remove(r.replicaFile(d[0], d[1]) + ".state")
				os.Remove(r.replicaFile(d[0], d[1]))
				unlock()
			}
		}
	}
}
