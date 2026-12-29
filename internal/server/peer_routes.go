package server

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/jeongSeungha/cloudinfra/internal/redundancy/replica"
)

// internal은 노드끼리만 쓰는 주소(/internal/…)를 처리한다. 복제에 쓴다.
// 클러스터의 비밀 값이 맞는 요청만 받고, 아니면 없는 주소인 것처럼 답한다.
func (a *App) internal(q *request) {
	w, r := q.w, q.r
	if r.URL.Path == localOperatorPath {
		a.localOperator(q)
		return
	}
	if !q.hop {
		http.NotFound(w, r)
		return
	}
	p := strings.Split(strings.Trim(r.URL.Path, "/"), "/") // internal, 종류, …
	query := r.URL.Query()
	num := func(name string) uint64 { n, _ := strconv.ParseUint(query.Get(name), 10, 64); return n }
	fail := func(err error) { http.Error(w, err.Error(), 500) }

	switch {
	// 서비스 전용 MariaDB
	case len(p) == 3 && p[1] == "maria" && r.Method == "GET":
		m := a.dbs.Maria()
		if m == nil || !m.Managed() {
			http.NotFound(w, r)
			return
		}
		switch p[2] {
		case "pos": // 어디까지 적용했는지. 이어받을 노드를 고를 때와 복제 상태를 볼 때 쓴다
			seq, healthy := m.Pos(r.Context(), query.Get("wait") == "1")
			h := 0
			if healthy {
				h = 1
			}
			_, _ = io.WriteString(w, strconv.FormatUint(seq, 10)+" "+strconv.Itoa(h)+"\n")
		case "state": // 이 노드의 복제 기록에 있는 쓰기. 복제본이 붙기 전에 자기에게만 있는 쓰기가 있는지 견준다
			state, err := m.State(r.Context())
			if err != nil {
				http.Error(w, "unavailable", 503)
				return
			}
			_, _ = io.WriteString(w, state+"\n")
		case "dump": // 복제본이 통째로 다시 받을 때 쓴다
			if err := m.DumpTo(r.Context(), w); err != nil {
				// 이미 일부를 보냈을 수 있다. 받는 쪽은 끝 표시가 없으면 버린다.
				fail(err)
			}
		default:
			http.NotFound(w, r)
		}
	// 데이터베이스 복제본
	case len(p) == 5 && p[1] == "db":
		account, id := p[2], p[3]
		st := replica.State{Epoch: num("epoch"), Seq: num("seq")}
		switch {
		case p[4] == "apply" && r.Method == "POST":
			body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
			if err != nil {
				fail(err)
				return
			}
			ok, promise, err := a.repl.Apply(account, id, st, num("prev"), int(num("page_size")), uint32(num("db_pages")), body)
			switch {
			case err != nil:
				fail(err)
			case !ok:
				// 순서가 맞지 않거나(파일을 통째로 보내 달라는 뜻), 보낸 쪽이 옛 주 노드다(promise가 0이 아니다)
				writeJSON(w, 409, map[string]any{"promise": promise})
			default:
				w.WriteHeader(200)
			}
		case p[4] == "snapshot" && r.Method == "PUT":
			promise, err := a.repl.Snapshot(account, id, st, r.Body)
			switch {
			case err != nil:
				fail(err)
			case promise > 0:
				writeJSON(w, 409, map[string]any{"promise": promise})
			default:
				w.WriteHeader(200)
			}
		case p[4] == "promise" && r.Method == "POST":
			// 주 노드를 바꾸기 전에 묻는다: 이제 이 번호보다 낮은 것은 받지 않고, 복제본이 어디까지 왔는지 답한다
			got := a.repl.Promise(account, id, num("epoch"))
			if got == nil {
				writeJSON(w, 200, map[string]any{"copy": false})
				return
			}
			writeJSON(w, 200, map[string]any{"copy": true, "epoch": got.Epoch, "seq": got.Seq})
		case p[4] == "promote" && r.Method == "POST":
			if err := a.repl.Promote(account, id, query.Get("from"), num("epoch")); err != nil {
				fail(err)
				return
			}
			w.WriteHeader(200)
		case p[4] == "yield" && r.Method == "POST":
			// 주 노드가 보낸다: 이 노드가 가진 DB를 주 노드에게 넘긴다
			epoch, err := a.repl.Yield(r.Context(), account, id, query.Get("to"))
			if err != nil {
				fail(err)
				return
			}
			writeJSON(w, 200, map[string]any{"epoch": epoch})
		case p[4] == "state" && r.Method == "GET":
			got := a.repl.CopyState(account, id, query.Get("hash") != "")
			if got == nil {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, 200, got)
		case p[4] == "copy" && r.Method == "DELETE":
			a.repl.DropCopy(account, id)
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}

	// 파일 내용 조각
	case len(p) == 4 && p[1] == "blob":
		account, hash := p[2], p[3]
		switch r.Method {
		case "PUT":
			if err := a.repl.StoreBlob(account, hash, r.Body); err != nil {
				fail(err)
				return
			}
			w.WriteHeader(200)
		case "HEAD", "GET":
			if !a.repl.HasBlob(account, hash) {
				http.NotFound(w, r)
				return
			}
			f, err := os.Open(a.repl.BlobPath(account, hash))
			if err != nil {
				http.NotFound(w, r)
				return
			}
			defer f.Close()
			if info, err := f.Stat(); err == nil {
				w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
			}
			w.WriteHeader(200)
			if r.Method == "GET" {
				_, _ = io.Copy(w, f)
			}
		case "DELETE":
			a.repl.RemoveBlobIfUnused(account, hash)
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	case len(p) == 3 && p[1] == "blobs" && p[2] == "missing" && r.Method == "POST":
		var body struct {
			Account string
			Hashes  []string
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&body); err != nil {
			http.Error(w, "bad request", 400)
			return
		}
		writeJSON(w, 200, map[string]any{"missing": a.repl.Missing(body.Account, body.Hashes)})
	default:
		http.NotFound(w, r)
	}
}
