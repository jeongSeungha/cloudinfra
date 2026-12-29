package server

import (
	"fmt"
	"github.com/jeongSeungha/cloudinfra/internal/control"
	"path/filepath"
	"testing"
	"time"
)

// nodeOf는 DB 목록에서 그 DB의 주 노드 이름을 찾는다.
func nodeOf(s *node, key, id string) string {
	s.t.Helper()
	for _, v := range s.call("GET", "/v1/databases", key, nil).json["databases"].([]any) {
		if d := v.(M); d["id"] == id {
			return d["node"].(string)
		}
	}
	return ""
}

func byName(n []*node, name string) *node {
	for _, s := range n {
		if s.opt.Cluster.Name == name {
			return s
		}
	}
	return nil
}

func TestDatabaseMovesWhenItsNodeDies(t *testing.T) {
	n := startCluster(t)
	key := n[0].signup("kim")
	id := n[0].newDB(key, "shop")
	want(t, n[0].sql(key, id, "CREATE TABLE t (v)").status, 200, "create table")
	for i := range 10 {
		want(t, n[1].sql(key, id, "INSERT INTO t VALUES (?)", i).status, 200, "insert")
	}

	n[0].stop()
	// 남은 노드 가운데 하나가 스스로 주 노드가 되어 DB를 이어받는다. 요청이 오기를 기다리지 않는다.
	eventually(t, 10*time.Second, "a live node takes the database over by itself", func() bool {
		d, err := n[1].app.store.GetDatabase(id, accountID(t, n[1], key))
		return err == nil && d != nil && d.Node != "n1"
	})
	want(t, n[1].scalar(key, id, "SELECT count(*) FROM t"), 10, "rows after the primary died")
	now := nodeOf(n[1], key, id)
	want(t, n[1].app.repl.Primary(), now, "the database is on the new primary")
	if now != "n2" && now != "n3" {
		t.Fatalf("primary after failover: %q", now)
	}
	// 쓰기도 된다: 남은 두 노드가 주 노드와 복제본이 된다
	want(t, n[2].sql(key, id, "INSERT INTO t VALUES (10)").status, 200, "write after failover")
	st := n[1].call("GET", "/v1/databases/"+id+"/replication", key, nil)
	want(t, st.json["node"], any(now), "replication reports the new primary")
	want(t, st.json["epoch"], any(float64(2)), "epoch after one failover")
	other := map[string]string{"n2": "n3", "n3": "n2"}[now]
	c := copies(n[1], key, id, "GET")
	want(t, c[other], [2]bool{true, true}, "copy on the other live node")
	want(t, c["n1"], [2]bool{false, false}, "copy on the dead node")

	// 옛 주 노드가 돌아오면 주 노드 자리를 되찾지 않고 복제본이 된다
	n[0].restart()
	eventually(t, 15*time.Second, "old primary becomes a copy", func() bool {
		return allIdentical(copies(n[1], key, id, "GET"), "n1", other)
	})
	want(t, nodeOf(n[0], key, id), now, "primary after the old one returned")
	eventually(t, 10*time.Second, "old primary puts its file aside", func() bool {
		return len(files(filepath.Join(n[0].dataDir, "dbs"))) == 0
	})
	want(t, len(files(filepath.Join(n[0].dataDir, "stale"))), 1, "old file kept aside")
	want(t, countIn(t, dbFile(t, n[0], "replicas", id), "SELECT count(*) FROM t"), 11, "rows in the old primary's new copy")
	// 옛 주 노드로 온 요청은 새 주 노드로 넘어간다
	via := n[0].sql(key, id, "INSERT INTO t VALUES (11)")
	want(t, via.status, 200, "write via the old primary")
	want(t, via.header.Get("X-Cloudinfra-Node"), now, "answered by")

	// 새 주 노드도 꺼지면 또 넘어간다
	byName(n, now).stop()
	eventually(t, 10*time.Second, "the database is served after the second failover", func() bool {
		return n[0].sql(key, id, "SELECT 1").status == 200
	})
	want(t, n[0].scalar(key, id, "SELECT count(*) FROM t"), 12, "rows after the second failover")
	want(t, n[0].call("GET", "/v1/databases/"+id+"/replication", key, nil).json["epoch"], any(float64(3)), "epoch after two failovers")
}

func TestTheMostAdvancedCopyTakesOver(t *testing.T) {
	n := startCluster(t)
	key := n[0].signup("kim")
	id := n[0].newDB(key, "shop")
	want(t, n[0].sql(key, id, "CREATE TABLE t (v)").status, 200, "create table")

	// n3은 요청을 받지 못해 뒤처진다. 쓰기는 n2가 받아 적어 성공한다.
	n[2].unreachable()
	for i := range 5 {
		want(t, n[0].sql(key, id, "INSERT INTO t VALUES (?)", i).status, 200, "write copied to n2 only")
	}
	n[0].stop()

	// n3이 요청을 못 받는 동안에는 DB가 열리지 않는다. n2가 주 노드가 됐으면 n3에게 물을 수 없어 이어받지 않고
	// (n3만 가진 쓰기가 있는지 알 수 없다), n3이 주 노드가 됐으면 n2가 n3에게 넘겨줄 수 없다.
	for range 10 {
		blocked := n[1].sql(key, id, "SELECT count(*) FROM t")
		want(t, blocked.status, 503, "not served while a node cannot be reached")
		time.Sleep(100 * time.Millisecond)
	}

	// n3이 돌아오면 DB가 주 노드로 간다. 뒤처진 n3이 주 노드여도 앞선 n2의 내용을 넘겨받으므로 쓰기 5개가 모두 있다.
	n[2].handler.Store(n[2].app)
	eventually(t, 15*time.Second, "the database is served again", func() bool {
		return n[2].sql(key, id, "SELECT 1").status == 200
	})
	want(t, n[2].scalar(key, id, "SELECT count(*) FROM t"), 5, "rows after takeover: the newest copy won")
	want(t, nodeOf(n[2], key, id), n[1].app.repl.Primary(), "the database is on the primary")
	eventually(t, 10*time.Second, "the other node catches up with the new primary", func() bool {
		return allIdentical(copies(n[1], key, id, "GET"), map[string]string{"n2": "n3", "n3": "n2"}[n[1].app.repl.Primary()])
	})
}

func TestStaleWritesAreRefusedAfterAPromise(t *testing.T) {
	n := startCluster(t)
	key := n[0].signup("kim")
	id := n[0].newDB(key, "shop")
	want(t, n[0].sql(key, id, "CREATE TABLE t (v)").status, 200, "create table")
	account := filepath.Base(filepath.Dir(dbFile(t, n[0], "dbs", id)))
	base := "/internal/db/" + account + "/" + id

	// 이어받기가 시작되면 다른 노드들이 "번호 2보다 낮은 것은 받지 않겠다"고 약속한다.
	// 여기서는 주 노드가 살아 있는데 그 약속만 받아 놓는다 (이어받기가 도중에 멈춘 상황).
	for _, s := range n[1:] {
		p := s.call("POST", base+"/promise?epoch=2", "", nil, hopHeader, clusterSecret)
		want(t, p.status, 200, "promise")
		want(t, p.json["copy"], any(true), "node has a copy")
		want(t, p.json["epoch"], any(float64(1)), "copy epoch")
	}
	// 옛 번호로 온 쓰기는 받지 않는다
	old := n[1].call("POST", base+"/apply?epoch=1&prev=1&seq=2&page_size=4096&db_pages=2", "", make([]byte, 4100), hopHeader, clusterSecret)
	want(t, old.status, 409, "apply with the old epoch")
	want(t, old.json["promise"], any(float64(2)), "the promise it was refused for")
	snap := n[1].call("PUT", base+"/snapshot?epoch=1&seq=9", "", "junk", hopHeader, clusterSecret)
	want(t, snap.status, 409, "snapshot with the old epoch")

	// 주 노드는 아직 주 노드이므로, 번호를 올려 다시 알리고 쓰기를 마친다
	want(t, n[0].sql(key, id, "INSERT INTO t VALUES (1)").status, 200, "write by the still-current primary")
	st := n[0].call("GET", "/v1/databases/"+id+"/replication", key, nil)
	want(t, st.json["node"], any("n1"), "primary")
	want(t, st.json["epoch"], any(float64(2)), "epoch raised past the promise")
	want(t, allIdentical(copies(n[0], key, id, "GET"), "n2", "n3"), true, "copies after the write")

	// 살아 있는 주 노드의 자리를 번호가 맞지 않는 요청으로 뺏을 수 없다
	steal := n[1].call("POST", base+"/promote?epoch=2&from=n1", "", nil, hopHeader, clusterSecret)
	want(t, steal.status, 500, "promote with a stale epoch")
	want(t, nodeOf(n[0], key, id), "n1", "primary unchanged")
	want(t, n[0].scalar(key, id, "SELECT count(*) FROM t"), 1, fmt.Sprintf("rows on %s", "n1"))
}

func TestFailoverSurvivesARestartOfEveryNode(t *testing.T) {
	n := startCluster(t)
	key := n[0].signup("kim")
	id := n[0].newDB(key, "shop")
	want(t, n[0].sql(key, id, "CREATE TABLE t (v)").status, 200, "create table")
	want(t, n[0].sql(key, id, "INSERT INTO t VALUES ('kept')").status, 200, "insert")

	// 노드를 하나씩 내렸다 올린다. 그때마다 DB는 살아 있는 노드에서 계속 된다.
	for round, s := range n {
		s.stop()
		alive := n[(round+1)%3]
		// 내려간 노드가 주 노드였으면 남은 노드가 이어받을 때까지 잠깐 걸린다
		eventually(t, 10*time.Second, fmt.Sprintf("served while n%d is down", round+1), func() bool {
			return alive.sql(key, id, "SELECT 1").status == 200
		})
		want(t, alive.sql(key, id, "INSERT INTO t VALUES (?)", round).status, 200, fmt.Sprintf("write while n%d is down", round+1))
		s.restart()
		eventually(t, 20*time.Second, fmt.Sprintf("all copies match after n%d returned", round+1), func() bool {
			r := alive.call("GET", "/v1/databases/"+id+"/replication", key, nil)
			if r.status != 200 {
				return false
			}
			for _, v := range r.json["copies"].([]any) {
				if c := v.(M); c["in_sync"] != true || c["identical"] != true {
					return false
				}
			}
			return true
		})
	}
	want(t, n[0].scalar(key, id, "SELECT count(*) FROM t"), 4, "rows after every node restarted once")
	time.Sleep(500 * time.Millisecond)
	total := 0
	for _, s := range n {
		total += len(files(filepath.Join(s.dataDir, "dbs")))
	}
	want(t, total, 1, "primary files across all nodes")
}

// 주 노드가 바뀌면 새 주 노드가 살아 있는 옛 주 노드에게서 DB를 넘겨받는다. 그동안 성공으로 답한 쓰기는 하나도 잃지 않는다.
func TestPrimaryGathersDatabasesFromALiveNode(t *testing.T) {
	n := startCluster(t)
	key := n[0].signup("kim")
	id := n[0].newDB(key, "shop")
	idle := n[0].newDB(key, "idle")
	want(t, n[0].sql(key, id, "CREATE TABLE t (v INTEGER)").status, 200, "create table")

	// 쓰기를 계속 보내면서 주 노드 기록을 n2로 바꾼다
	stop, done := make(chan struct{}), make(chan int)
	go func() {
		acked := 0
		for i := 0; ; i++ {
			select {
			case <-stop:
				done <- acked
				return
			default:
			}
			if n[2].sql(key, id, "INSERT INTO t VALUES (?)", i).status == 200 {
				acked++
			}
		}
	}()
	time.Sleep(200 * time.Millisecond)
	rec, rev, err := n[0].app.store.GetPrimary()
	if err != nil || rec == nil || rec.Node != "n1" {
		t.Fatalf("primary before the change: %+v %v", rec, err)
	}
	if ok, err := n[0].app.store.SetPrimary(rev, control.Primary{Node: "n2", Epoch: rec.Epoch + 1}); err != nil || !ok {
		t.Fatalf("change the primary: %v %v", ok, err)
	}
	eventually(t, 15*time.Second, "n2 holds both databases", func() bool {
		return nodeOf(n[1], key, id) == "n2" && nodeOf(n[1], key, idle) == "n2"
	})
	time.Sleep(300 * time.Millisecond)
	close(stop)
	acked := <-done
	if acked == 0 {
		t.Fatal("no write succeeded")
	}
	want(t, n[0].scalar(key, id, "SELECT count(*) FROM t"), float64(acked), "rows = writes answered with success")
	want(t, n[0].sql(key, id, "INSERT INTO t VALUES (-1)").header.Get("X-Cloudinfra-Node"), "n2", "answered by")

	// 넘겨준 노드의 파일은 복제본이 된다. 치워 둔 파일은 없다 (잃은 쓰기가 없으므로)
	want(t, len(files(filepath.Join(n[0].dataDir, "dbs"))), 0, "primary files left on n1")
	want(t, len(files(filepath.Join(n[0].dataDir, "stale"))), 0, "files put aside on n1")
	want(t, len(files(filepath.Join(n[1].dataDir, "dbs"))), 2, "primary files on n2")
	eventually(t, 10*time.Second, "n1 and n3 are copies of n2", func() bool {
		return allIdentical(copies(n[1], key, id, "GET"), "n1", "n3") && allIdentical(copies(n[1], key, idle, "GET"), "n1", "n3")
	})
	// 새 DB도 주 노드에 만들어진다
	want(t, n[0].call("POST", "/v1/databases", key, M{"name": "later"}).json["node"], any("n2"), "node of a database made after the change")

	// 주 노드가 아닌 노드는 넘겨 달라고 할 수 없다
	account := accountID(t, n[0], key)
	steal := n[1].call("POST", "/internal/db/"+account+"/"+id+"/yield?to=n3", "", nil, hopHeader, clusterSecret)
	want(t, steal.status, 500, "yield to a node that is not the primary")
	want(t, nodeOf(n[0], key, id), "n2", "database stayed on the primary")
}
