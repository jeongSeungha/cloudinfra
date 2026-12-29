package server

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"zombiezen.com/go/sqlite"
	"zombiezen.com/go/sqlite/sqlitex"
)

// copies는 DB의 복제 상태를 물어, 노드 이름 → (in_sync, identical)로 돌려준다.
func copies(s *node, key, id, method string) map[string][2]bool {
	s.t.Helper()
	r := s.call(method, "/v1/databases/"+id+"/replication", key, nil)
	if r.status != 200 {
		s.t.Fatalf("replication status: %d %s", r.status, r.body)
	}
	out := map[string][2]bool{}
	for _, v := range r.json["copies"].([]any) {
		c := v.(M)
		out[c["node"].(string)] = [2]bool{c["in_sync"] == true, c["identical"] == true}
	}
	return out
}

func allIdentical(c map[string][2]bool, nodes ...string) bool {
	for _, name := range nodes {
		if c[name] != [2]bool{true, true} {
			return false
		}
	}
	return true
}

// dbFile은 노드의 폴더에서 DB 파일(주 노드면 dbs, 아니면 replicas)을 찾는다.
func dbFile(t *testing.T, s *node, kind, id string) string {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(s.dataDir, kind, "*", id+".db"))
	if len(m) != 1 {
		t.Fatalf("%s file for %s on %s: found %d", kind, id, s.opt.Cluster.Name, len(m))
	}
	return m[0]
}

// countIn은 복제본 파일을 복사해 SQLite로 열고 질의 결과의 숫자를 돌려준다.
func countIn(t *testing.T, file, sql string) int64 {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(t.TempDir(), "copy.db")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	conn, err := sqlite.OpenConn(tmp, sqlite.OpenReadWrite)
	if err != nil {
		t.Fatalf("open copy: %v", err)
	}
	defer conn.Close()
	var n int64
	err = sqlitex.ExecuteTransient(conn, sql, &sqlitex.ExecOptions{ResultFunc: func(st *sqlite.Stmt) error {
		n = st.ColumnInt64(0)
		return nil
	}})
	if err != nil {
		t.Fatalf("%s on copy: %v", sql, err)
	}
	return n
}

func TestDatabaseWritesReachTheOtherNodes(t *testing.T) {
	n := startCluster(t)
	key := n[0].signup("kim")
	id := n[0].newDB(key, "shop")

	// 만들자마자 다른 두 노드에 빈 복제본이 있다
	want(t, allIdentical(copies(n[0], key, id, "GET"), "n2", "n3"), true, "copies of the empty database")

	check := func(what string) {
		t.Helper()
		c := copies(n[1], key, id, "GET") // 다른 노드로 물어도 주 노드가 답한다
		if !allIdentical(c, "n2", "n3") {
			t.Fatalf("%s: copies differ: %v", what, c)
		}
		primary, _ := os.ReadFile(dbFile(t, n[0], "dbs", id))
		for _, s := range n[1:] {
			copied, _ := os.ReadFile(dbFile(t, s, "replicas", id))
			if !bytes.Equal(primary, copied) {
				t.Fatalf("%s: file on %s differs from the primary", what, s.opt.Cluster.Name)
			}
		}
	}

	want(t, n[0].sql(key, id, "CREATE TABLE item (id INTEGER PRIMARY KEY, name TEXT, at TEXT)").status, 200, "create table")
	check("after CREATE TABLE")
	// 실행할 때마다 값이 달라지는 함수도 주 노드에서 나온 값 그대로 복제된다
	want(t, n[2].sql(key, id, "INSERT INTO item (name, at) VALUES (hex(randomblob(8)), datetime('now'))").status, 200, "insert with random()")
	check("after INSERT with random values")
	// 기본 키가 없는 표와 색인
	want(t, n[0].sql(key, id, "CREATE TABLE log (line TEXT)").status, 200, "table without a key")
	want(t, n[0].sql(key, id, "CREATE INDEX log_line ON log (line)").status, 200, "index")
	batch := n[0].call("POST", "/v1/databases/"+id+"/batch", key, M{"statements": []M{
		{"sql": "INSERT INTO log VALUES ('a')"}, {"sql": "INSERT INTO log VALUES ('b')"}, {"sql": "UPDATE item SET name = 'pen'"},
	}})
	want(t, batch.status, 200, "batch")
	check("after a batch")
	// 실패해서 되돌린 묶음은 복제본도 바꾸지 않는다
	bad := n[0].call("POST", "/v1/databases/"+id+"/batch", key, M{"statements": []M{
		{"sql": "INSERT INTO log VALUES ('c')"}, {"sql": "INSERT INTO nothing VALUES (1)"},
	}})
	want(t, bad.status, 400, "failing batch")
	check("after a rolled-back batch")
	want(t, n[0].sql(key, id, "DELETE FROM log WHERE line = 'a'").status, 200, "delete")
	want(t, n[0].sql(key, id, "DROP INDEX log_line").status, 200, "drop index")
	check("after DELETE and DROP INDEX")

	// 복제본은 그대로 열 수 있는 DB 파일이다
	replica := dbFile(t, n[2], "replicas", id)
	want(t, countIn(t, replica, "SELECT count(*) FROM log"), 1, "rows in the copy's log table")
	want(t, countIn(t, replica, "SELECT count(*) FROM item WHERE name = 'pen'"), 1, "rows in the copy's item table")
	want(t, countIn(t, replica, "PRAGMA integrity_check(1)"), 0, "integrity check (the text 'ok' reads as 0)")

	// 한 번에 많이 바뀌면 파일을 통째로 보낸다
	big := n[0].sql(key, id, "WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 12000) INSERT INTO log SELECT hex(randomblob(500)) FROM c")
	want(t, big.status, 200, "12MB insert")
	check("after a large write")
	want(t, countIn(t, dbFile(t, n[1], "replicas", id), "SELECT count(*) FROM log"), 12001, "rows after the large write")
	// 그 뒤의 작은 쓰기는 다시 페이지 단위로 이어진다
	want(t, n[0].sql(key, id, "DELETE FROM log").status, 200, "delete all")
	check("after deleting everything")

	// 지우면 복제본도 없어진다
	want(t, n[1].call("DELETE", "/v1/databases/"+id, key, nil).status, 204, "delete database")
	for _, s := range n {
		want(t, len(files(filepath.Join(s.dataDir, "replicas"))), 0, "copies left on "+s.opt.Cluster.Name)
	}
}

func TestWriteIsRefusedWhenNoOtherNodeTakesIt(t *testing.T) {
	n := startCluster(t)
	key := n[0].signup("kim")
	id := n[0].newDB(key, "shop")
	want(t, n[0].sql(key, id, "CREATE TABLE t (v)").status, 200, "create table")
	n[0].call("PUT", "/v1/buckets/files", key, nil)

	// 다른 두 노드는 살아 있지만 요청을 받지 못한다
	n[1].unreachable()
	n[2].unreachable()
	w := n[0].sql(key, id, "INSERT INTO t VALUES (1)")
	want(t, w.status, 503, "write with no node to copy to")
	want(t, w.errCode(), "not_replicated", "error code")
	up := n[0].call("PUT", "/v1/buckets/files/objects/a.txt", key, "hello")
	want(t, up.errCode(), "not_replicated", "upload with no node to copy to")
	want(t, n[0].call("GET", "/v1/buckets/files/objects/a.txt", key, nil).status, 404, "refused upload is not listed")
	want(t, len(files(filepath.Join(n[0].dataDir, "blobs"))), 0, "blob of the refused upload")
	// 읽기는 된다
	want(t, n[0].sql(key, id, "SELECT count(*) FROM t").status, 200, "read")

	// 한 노드만 돌아와도 쓰기가 된다
	n[1].handler.Store(n[1].app)
	want(t, n[0].sql(key, id, "INSERT INTO t VALUES (2)").status, 200, "write with one other node")
	want(t, n[0].call("PUT", "/v1/buckets/files/objects/a.txt", key, "hello").status, 201, "upload with one other node")
	// 뒤처진 노드는 돌아온 뒤에 따라잡는다. 복제되지 못했다고 답한 쓰기도 주 노드에 남아 있어 함께 간다.
	n[2].handler.Store(n[2].app)
	eventually(t, 10*time.Second, "n3 catches up", func() bool {
		return allIdentical(copies(n[0], key, id, "GET"), "n2", "n3")
	})
	want(t, countIn(t, dbFile(t, n[2], "replicas", id), "SELECT count(*) FROM t"), 2, "rows on the node that was behind")
	eventually(t, 10*time.Second, "n3 gets the file", func() bool {
		return len(files(filepath.Join(n[2].dataDir, "blobs"))) == 1
	})
}

func TestCopiesCatchUpAfterRestarts(t *testing.T) {
	// 주 노드를 잠깐 내렸다 올려도 다른 노드가 이어받지 않게 한다. 여기서 보는 것은 복제본이 따라잡는 일이다.
	n := startClusterWith(t, func(o *Options) { o.PrimaryTick = time.Hour })
	key := n[0].signup("kim")
	id := n[0].newDB(key, "shop")
	want(t, n[0].sql(key, id, "CREATE TABLE t (v)").status, 200, "create table")
	gone := n[0].newDB(key, "gone")

	// n3이 꺼져 있는 동안 쓰고, DB 하나를 지운다
	n[2].stop()
	for i := range 5 {
		want(t, n[0].sql(key, id, "INSERT INTO t VALUES (?)", i).status, 200, "write while n3 is down")
	}
	want(t, n[0].call("DELETE", "/v1/databases/"+gone, key, nil).status, 204, "delete while n3 is down")
	c := copies(n[0], key, id, "GET")
	want(t, c["n2"], [2]bool{true, true}, "n2 while n3 is down")
	want(t, c["n3"], [2]bool{false, false}, "n3 while it is down")

	n[2].restart()
	eventually(t, 15*time.Second, "n3 catches up", func() bool {
		return allIdentical(copies(n[0], key, id, "GET"), "n2", "n3")
	})
	want(t, countIn(t, dbFile(t, n[2], "replicas", id), "SELECT count(*) FROM t"), 5, "rows on n3")
	eventually(t, 10*time.Second, "n3 drops the copy of the deleted database", func() bool {
		m, _ := filepath.Glob(filepath.Join(n[2].dataDir, "replicas", "*", gone+".db"))
		return len(m) == 0
	})

	// 주 노드를 정상 종료했다 띄우면 번호를 이어서 센다: 복제본을 다시 보낼 필요가 없다
	before, _ := os.Stat(dbFile(t, n[1], "replicas", id))
	n[0].stop()
	n[0].restart()
	eventually(t, 15*time.Second, "n1 is back", func() bool {
		return n[0].call("GET", "/v1/databases", key, nil).status == 200
	})
	want(t, allIdentical(copies(n[0], key, id, "GET"), "n2", "n3"), true, "copies right after the primary restarts")
	time.Sleep(time.Second) // 주기 작업이 몇 번 돈다
	after, _ := os.Stat(dbFile(t, n[1], "replicas", id))
	want(t, after.ModTime(), before.ModTime(), "copy on n2 was not rewritten")
	want(t, n[0].sql(key, id, "INSERT INTO t VALUES (99)").status, 200, "write after the restart")
	want(t, allIdentical(copies(n[0], key, id, "GET"), "n2", "n3"), true, "copies after a write")
}

func TestDamagedCopyIsFoundAndFixed(t *testing.T) {
	n := startCluster(t)
	key := n[0].signup("kim")
	id := n[0].newDB(key, "shop")
	want(t, n[0].sql(key, id, "CREATE TABLE t (v)").status, 200, "create table")
	want(t, n[0].sql(key, id, "INSERT INTO t VALUES ('important')").status, 200, "insert")

	// n2의 복제본 파일을 몰래 고친다
	file := dbFile(t, n[1], "replicas", id)
	data, _ := os.ReadFile(file)
	data[len(data)-10] ^= 0xff
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	c := copies(n[0], key, id, "GET")
	want(t, c["n2"], [2]bool{true, false}, "damaged copy: up to date by count, different by content")
	want(t, c["n3"], [2]bool{true, true}, "untouched copy")

	c = copies(n[0], key, id, "POST")
	want(t, allIdentical(c, "n2", "n3"), true, "after asking for a repair")
}

func TestFilesSurviveANodeAndCatchUp(t *testing.T) {
	n := startCluster(t)
	key := n[0].signup("kim")
	want(t, n[0].call("PUT", "/v1/buckets/docs", key, nil).status, 201, "create bucket on n1")
	first := make([]byte, 200_000)
	rand.Read(first)
	want(t, n[0].call("PUT", "/v1/buckets/docs/objects/first.bin", key, first).status, 201, "upload via n1")

	// 버킷을 만들고 파일을 올린 노드가 꺼져도 읽고 쓸 수 있다
	n[0].stop()
	got := n[1].call("GET", "/v1/buckets/docs/objects/first.bin", key, nil)
	want(t, got.status, 200, "download while n1 is down")
	if !bytes.Equal(got.body, first) {
		t.Fatal("content differs")
	}
	second := []byte("written while n1 was down")
	want(t, n[2].call("PUT", "/v1/buckets/docs/objects/second.txt", key, second).status, 201, "upload while n1 is down")
	st := n[1].call("GET", "/v1/buckets/docs/replication", key, nil)
	want(t, st.status, 200, "bucket replication")
	want(t, st.json["objects"], any(float64(2)), "object count")
	for _, v := range st.json["nodes"].([]any) {
		m := v.(M)
		if m["node"] == "n1" {
			want(t, m["alive"], any(false), "n1 alive")
			want(t, m["missing"], any(nil), "n1 missing is unknown")
		} else {
			want(t, m["missing"], any(float64(0)), fmt.Sprintf("missing on %v", m["node"]))
		}
	}

	// 돌아온 노드는 없는 조각을 받아 온다
	n[0].restart()
	eventually(t, 15*time.Second, "n1 holds both files", func() bool {
		return len(files(filepath.Join(n[0].dataDir, "blobs"))) == 2
	})
	want(t, string(n[0].call("GET", "/v1/buckets/docs/objects/second.txt", key, nil).body), string(second), "download via n1")

	// 조각이 없는 노드로 요청이 와도, 그 자리에서 받아 와 내려 준다
	want(t, n[1].call("DELETE", "/v1/buckets/docs/objects/second.txt", key, nil).status, 204, "delete")
	blobs, _ := filepath.Glob(filepath.Join(n[2].dataDir, "blobs", "*", "*", "*"))
	want(t, len(blobs), 1, "blobs on n3 after the delete")
	os.Remove(blobs[0])
	lost := n[2].call("GET", "/v1/buckets/docs/objects/first.bin", key, nil)
	want(t, lost.status, 200, "download from a node that lost the blob")
	if !bytes.Equal(lost.body, first) {
		t.Fatal("content differs after refetch")
	}
	// 다른 노드가 보낸 내용이 이름(해시)과 다르면 받지 않는다
	fake := n[2].call("PUT", "/internal/blob/"+filepath.Base(filepath.Dir(filepath.Dir(blobs[0])))+"/"+fmt.Sprintf("%064x", 1), "", "not that content", hopHeader, clusterSecret)
	want(t, fake.status, 500, "blob whose content does not match its name")
}

func TestInternalRoutesNeedTheSecret(t *testing.T) {
	n := startCluster(t)
	key := n[0].signup("kim")
	id := n[0].newDB(key, "shop")
	account := filepath.Base(filepath.Dir(dbFile(t, n[0], "dbs", id)))
	state := "/internal/db/" + account + "/" + id + "/state"

	want(t, n[1].call("GET", state, "", nil, hopHeader, clusterSecret).status, 200, "with the secret")
	want(t, n[1].call("GET", state, "", nil).status, 404, "without the secret")
	want(t, n[1].call("GET", state, key, nil).status, 404, "with only a user's key")
	want(t, n[1].call("GET", state, key, nil, hopHeader, "guess").status, 404, "with a wrong secret")
	want(t, n[1].call("DELETE", "/internal/db/"+account+"/"+id+"/copy", key, nil).status, 404, "delete a copy without the secret")
	want(t, len(files(filepath.Join(n[1].dataDir, "replicas"))) > 0, true, "copy still there")
	// 경로에 이상한 이름을 넣어도 폴더 밖으로 나가지 않는다
	want(t, n[1].call("PUT", "/internal/db/..%2f..%2fx/"+id+"/snapshot?epoch=e&seq=1", "", "x", hopHeader, clusterSecret).status, 404, "slashes in a snapshot path")
	want(t, n[1].call("PUT", "/internal/db/../"+id+"/snapshot?epoch=e&seq=1", "", "x", hopHeader, clusterSecret).status, 500, "dots as the account in a snapshot path")
}
