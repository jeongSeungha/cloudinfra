package server

import (
	"context"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// 서비스 전용 MariaDB의 테스트는 이 컴퓨터에 mariadbd가 있어야 돈다.
// PATH에 없으면 TEST_MARIADB_BIN으로 폴더를 준다. 예: TEST_MARIADB_BIN=/opt/homebrew/opt/mariadb/bin
func mariaBin(t *testing.T) string {
	t.Helper()
	if dir := os.Getenv("TEST_MARIADB_BIN"); dir != "" {
		return dir
	}
	path, err := exec.LookPath("mariadbd")
	if err != nil {
		t.Skip("mariadbd가 없어 건너뜁니다 (TEST_MARIADB_BIN)")
	}
	return filepath.Dir(path)
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func managed(t *testing.T) func(*Options) {
	bin := mariaBin(t)
	return func(o *Options) {
		o.MariaBin, o.MariaPort, o.MariaTick = bin, freePort(t), 200*time.Millisecond
		o.Limits.QueryTimeout = 3 * time.Second
	}
}

// until은 cond가 참이 될 때까지 기다린다.
func until(t *testing.T, what string, limit time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("기다렸지만 되지 않았습니다: %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// direct는 노드의 MariaDB에 직접 물어 숫자 하나를 얻는다. 실패하면 -1.
func (n *node) direct(query string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	v := -1
	if n.app == nil || n.app.maria == nil {
		return v
	}
	_ = n.app.maria.DB().QueryRowContext(ctx, query).Scan(&v)
	return v
}

func (n *node) directExec(query string) {
	n.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := n.app.maria.DB().ExecContext(ctx, query); err != nil {
		n.t.Fatalf("%s: %v", query, err)
	}
}

// crash는 노드와 그 MariaDB를 정리할 틈 없이 끝낸다.
func (n *node) crash() {
	n.handler.Store(nil)
	n.app.maria.Kill()
	n.app.Close()
	n.app = nil
}

func alive(nodes []*node) *node {
	for _, n := range nodes {
		if n.app != nil {
			return n
		}
	}
	return nil
}

// mariaPrimary는 지금 MariaDB의 주 노드를 돌려준다. via로 물어본다.
func mariaPrimary(nodes []*node, via *node) *node {
	return byName(nodes, via.app.dbs.MariaPrimary())
}

// inSync는 살아 있는 복제본이 want개이고 모두 주 노드를 따라왔는지다.
func inSync(via *node, key, id string, want int) bool {
	r := via.call("GET", "/v1/databases/"+id+"/replication", key, nil)
	copies, _ := r.json["copies"].([]any)
	n := 0
	for _, c := range copies {
		if c.(M)["in_sync"] == true {
			n++
		}
	}
	return r.status == 200 && n == want
}

func TestManagedMariaSingleNode(t *testing.T) {
	tune := managed(t)
	s := start(t, tune)
	key := s.signup("kim")
	made := s.call("POST", "/v1/databases", key, M{"name": "shop"})
	want(t, made.status, 201, "create")
	want(t, made.json["engine"], any("mariadb"), "engine")
	id := made.json["id"].(string)
	want(t, s.sql(key, id, "CREATE TABLE item (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(50))").status, 200, "create table")
	want(t, s.sql(key, id, "INSERT INTO item (name) VALUES (?)", "사과").status, 200, "insert")
	want(t, s.scalar(key, id, "SELECT COUNT(*) FROM item"), 1, "rows")
	if s.call("GET", "/v1/databases", key, nil).json["databases"].([]any)[0].(M)["bytes"].(float64) <= 0 {
		t.Fatal("size not reported")
	}
	want(t, s.sql(key, id, "SELECT User FROM mysql.user").status, 403, "system tables stay closed")

	// 내렸다 올려도 데이터와 계정이 남는다
	opt := s.one.opt
	s.one.Close()
	app, err := New(opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.Close() })
	s2 := &server{t: t, dataDir: opt.DataDir, one: app}
	ts := newTestServer(t, app)
	s2.url = ts
	until(t, "primary after restart", 10*time.Second, func() bool { return s2.sql(key, id, "SELECT 1").status == 200 })
	want(t, s2.scalar(key, id, "SELECT COUNT(*) FROM item"), 1, "rows after restart")
}

func TestManagedMariaReplicates(t *testing.T) {
	// 끝에서 복제본의 MariaDB를 죽여 "복제본이 없을 때"를 본다. 그래서 다시 띄우지 않게 한다.
	tune := managed(t)
	nodes := startClusterWith(t, func(o *Options) { tune(o); o.MariaNoRestart = true })
	key := nodes[0].signup("kim")
	until(t, "a primary is chosen", 20*time.Second, func() bool { return nodes[0].app.dbs.MariaPrimary() != "" })
	primary := mariaPrimary(nodes, nodes[0])
	var replicas []*node
	for _, n := range nodes {
		if n != primary {
			replicas = append(replicas, n)
		}
	}
	// 복제본이 붙을 때까지는 쓰기를 받지 않는다
	until(t, "replicas attach", 30*time.Second, func() bool {
		return primary.direct("SELECT VARIABLE_VALUE FROM information_schema.GLOBAL_STATUS WHERE VARIABLE_NAME = 'Rpl_semi_sync_master_clients'") == 2
	})

	// 주 노드가 아닌 노드로 보내도 된다
	made := replicas[0].call("POST", "/v1/databases", key, M{"name": "shop"})
	want(t, made.status, 201, "create through a replica node")
	id := made.json["id"].(string)
	want(t, made.json["node"], any(primary.opt.Cluster.Name), "the database lives on the MariaDB primary")
	want(t, replicas[1].sql(key, id, "CREATE TABLE item (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(50))").status, 200, "create table")
	for i, n := range nodes {
		want(t, n.sql(key, id, "INSERT INTO item (name) VALUES (?)", fmt.Sprint("row ", i)).status, 200, "insert through "+n.opt.Cluster.Name)
	}
	until(t, "both replicas in sync", 10*time.Second, func() bool { return inSync(nodes[0], key, id, 2) })
	for _, r := range replicas {
		want(t, r.direct("SELECT COUNT(*) FROM `t_"+id+"`.item"), 3, "rows on replica "+r.opt.Cluster.Name)
		want(t, r.direct("SELECT @@read_only <> 'OFF'"), 1, "replica is read-only")
		want(t, r.direct("SELECT COUNT(*) FROM mysql.user WHERE User = 'u_"+id+"'"), 1, "account on replica")
	}

	// 복제본 하나가 없어도 쓰기는 된다 (하나가 받으면 된다)
	replicas[0].app.maria.Kill()
	want(t, primary.sql(key, id, "INSERT INTO item (name) VALUES ('one replica')").status, 200, "write with one replica")
	// 복제본이 모두 없으면 쓰기를 거절하고, 읽기는 된다
	replicas[1].app.maria.Kill()
	until(t, "primary notices", 10*time.Second, func() bool {
		return primary.direct("SELECT VARIABLE_VALUE FROM information_schema.GLOBAL_STATUS WHERE VARIABLE_NAME = 'Rpl_semi_sync_master_clients'") == 0
	})
	began := time.Now()
	refused := primary.sql(key, id, "INSERT INTO item (name) VALUES ('no replica')")
	want(t, refused.status, 503, "write without replicas")
	want(t, refused.errCode(), "not_replicated", "write without replicas")
	if time.Since(began) > 2*time.Second {
		t.Fatalf("refusing took %v", time.Since(began))
	}
	want(t, primary.scalar(key, id, "SELECT COUNT(*) FROM item"), 4, "reads still work, and the refused row is absent")
	want(t, primary.call("POST", "/v1/databases", key, M{"name": "second"}).errCode(), "not_replicated", "create without replicas")
}

func TestManagedMariaFailover(t *testing.T) {
	nodes := startClusterWith(t, managed(t))
	key := nodes[0].signup("kim")
	until(t, "a primary is chosen", 20*time.Second, func() bool { return nodes[0].app.dbs.MariaPrimary() != "" })
	old := mariaPrimary(nodes, nodes[0])
	until(t, "replicas attach", 30*time.Second, func() bool {
		return old.direct("SELECT VARIABLE_VALUE FROM information_schema.GLOBAL_STATUS WHERE VARIABLE_NAME = 'Rpl_semi_sync_master_clients'") == 2
	})
	id := old.newDB(key, "ledger")
	old.sql(key, id, "CREATE TABLE entry (id INT PRIMARY KEY)")
	acked := 0
	for i := 1; i <= 30; i++ {
		if old.sql(key, id, "INSERT INTO entry VALUES (?)", i).status == 200 {
			acked++
		}
	}
	want(t, acked, 30, "writes before the crash")

	// 복제본이 받지 못한 쓰기를 주 노드에만 남긴 채로 주 노드를 죽인다
	for _, n := range nodes {
		if n != old {
			n.directExec("STOP SLAVE IO_THREAD")
		}
	}
	old.directExec("SET GLOBAL rpl_semi_sync_master_enabled = OFF")
	old.directExec("INSERT INTO `t_" + id + "`.entry VALUES (999)")
	oldName := old.opt.Cluster.Name
	old.crash()
	for _, n := range nodes {
		if n != old {
			// 이미 이어받은 노드에서는 실패한다. 그래도 된다.
			_, _ = n.app.maria.DB().Exec("START SLAVE IO_THREAD")
		}
	}

	via := alive(nodes)
	began := time.Now()
	until(t, "another node takes over", 40*time.Second, func() bool {
		p := via.app.dbs.MariaPrimary()
		return p != "" && p != oldName && via.sql(key, id, "SELECT 1").status == 200
	})
	t.Logf("이어받기까지 %v", time.Since(began).Round(100*time.Millisecond))
	want(t, via.scalar(key, id, "SELECT COUNT(*) FROM entry"), 30, "every acknowledged write survived, and nothing else")
	until(t, "writes resume", 20*time.Second, func() bool { return via.sql(key, id, "INSERT INTO entry VALUES (31)").status == 200 })

	// 옛 주 노드가 돌아오면 복제본이 된다. 자기만 갖고 있던 쓰기는 버리고 새 주 노드에서 다시 받는다.
	old.restart()
	until(t, "the old primary rejoins in sync", 60*time.Second, func() bool { return inSync(via, key, id, 2) })
	want(t, via.app.dbs.MariaPrimary() != oldName, true, "the old primary does not take the role back")
	want(t, old.direct("SELECT COUNT(*) FROM `t_"+id+"`.entry WHERE id = 999"), 0, "the unreplicated write is gone from the old primary")
	want(t, old.direct("SELECT COUNT(*) FROM `t_"+id+"`.entry"), 31, "rows on the old primary")
	want(t, old.direct("SELECT @@read_only <> 'OFF'"), 1, "the old primary is read-only")
	want(t, old.sql(key, id, "INSERT INTO entry VALUES (32)").status, 200, "a write sent to the old primary is forwarded")
}

func newTestServer(t *testing.T, app *App) string {
	ts := httptest.NewServer(app)
	t.Cleanup(ts.Close)
	return ts.URL
}

// 서비스 전용 MariaDB를 쓰는 클러스터에서는 SQLite 엔진의 DB도 MariaDB의 주 노드에 있고, 주 노드가 죽으면 함께 넘어간다.
func TestSQLiteFollowsTheMariaPrimary(t *testing.T) {
	nodes := startClusterWith(t, managed(t))
	key := nodes[0].signup("kim")
	until(t, "a primary is chosen", 20*time.Second, func() bool { return nodes[0].app.dbs.MariaPrimary() != "" })
	old := mariaPrimary(nodes, nodes[0])
	oldName := old.opt.Cluster.Name
	var other *node
	for _, n := range nodes {
		if n != old {
			other = n
		}
	}
	until(t, "replicas attach", 30*time.Second, func() bool {
		return old.direct("SELECT VARIABLE_VALUE FROM information_schema.GLOBAL_STATUS WHERE VARIABLE_NAME = 'Rpl_semi_sync_master_clients'") == 2
	})

	// 주 노드가 아닌 노드로 만들어도 주 노드에 만들어진다
	made := other.call("POST", "/v1/databases", key, M{"name": "notes", "engine": "sqlite"})
	want(t, made.status, 201, "create a sqlite database via a replica")
	want(t, made.json["node"], any(oldName), "it lives on the MariaDB primary")
	lite := made.json["id"].(string)
	maria := old.newDB(key, "ledger")
	want(t, other.sql(key, lite, "CREATE TABLE note (v)").status, 200, "create table (sqlite)")
	want(t, other.sql(key, maria, "CREATE TABLE entry (id INT PRIMARY KEY)").status, 200, "create table (mariadb)")
	for i := range 10 {
		want(t, other.sql(key, lite, "INSERT INTO note VALUES (?)", i).status, 200, "insert (sqlite)")
		want(t, other.sql(key, maria, "INSERT INTO entry VALUES (?)", i).status, 200, "insert (mariadb)")
	}

	old.crash()
	via := alive(nodes)
	until(t, "both engines are served by the new primary", 40*time.Second, func() bool {
		p := via.app.dbs.MariaPrimary()
		return p != "" && p != oldName && nodeOf(via, key, lite) == p &&
			via.sql(key, lite, "SELECT 1").status == 200 && via.sql(key, maria, "SELECT 1").status == 200
	})
	want(t, via.scalar(key, lite, "SELECT count(*) FROM note"), 10, "sqlite rows after the takeover")
	want(t, via.scalar(key, maria, "SELECT COUNT(*) FROM entry"), 10, "mariadb rows after the takeover")
	until(t, "sqlite writes resume", 20*time.Second, func() bool { return via.sql(key, lite, "INSERT INTO note VALUES (10)").status == 200 })

	// 옛 주 노드가 돌아와도 SQLite 엔진의 DB는 새 주 노드에 남는다
	old.restart()
	until(t, "the old primary holds a copy", 30*time.Second, func() bool {
		return copies(via, key, lite, "GET")[oldName] == [2]bool{true, true}
	})
	want(t, nodeOf(old, key, lite), via.app.dbs.MariaPrimary(), "the sqlite database stays on the new primary")
	want(t, old.scalar(key, lite, "SELECT count(*) FROM note"), 11, "sqlite rows via the old primary")
}

// 서비스는 살아 있고 전용 MariaDB만 죽은 경우다. 주 노드에서 그러면 다른 노드가 이어받고,
// 죽은 MariaDB는 서비스가 다시 띄워 복제본으로 붙는다. 서비스는 내려가지 않는다.
func TestMariaDeathAloneTriggersFailover(t *testing.T) {
	nodes := startClusterWith(t, managed(t))
	key := nodes[0].signup("kim")
	until(t, "a primary is chosen", 20*time.Second, func() bool { return nodes[0].app.dbs.MariaPrimary() != "" })
	old := mariaPrimary(nodes, nodes[0])
	oldName := old.opt.Cluster.Name
	until(t, "replicas attach", 30*time.Second, func() bool {
		return old.direct("SELECT VARIABLE_VALUE FROM information_schema.GLOBAL_STATUS WHERE VARIABLE_NAME = 'Rpl_semi_sync_master_clients'") == 2
	})
	id := old.newDB(key, "ledger")
	lite := old.call("POST", "/v1/databases", key, M{"name": "notes", "engine": "sqlite"}).json["id"].(string)
	want(t, old.sql(key, id, "CREATE TABLE entry (id INT PRIMARY KEY)").status, 200, "create table")
	want(t, old.sql(key, lite, "CREATE TABLE note (v)").status, 200, "create table (sqlite)")
	for i := 1; i <= 20; i++ {
		want(t, old.sql(key, id, "INSERT INTO entry VALUES (?)", i).status, 200, "insert")
	}
	want(t, old.sql(key, lite, "INSERT INTO note VALUES (1)").status, 200, "insert (sqlite)")

	// MariaDB 프로세스만 죽인다. 서비스(App)는 그대로다.
	began := time.Now()
	old.app.maria.Kill()
	until(t, "another node takes over", 40*time.Second, func() bool {
		p := old.app.dbs.MariaPrimary()
		return p != "" && p != oldName && old.sql(key, id, "SELECT 1").status == 200
	})
	t.Logf("MariaDB만 죽은 뒤 이어받기까지 %v", time.Since(began).Round(100*time.Millisecond))
	now := mariaPrimary(nodes, old)
	want(t, old.scalar(key, id, "SELECT COUNT(*) FROM entry"), 20, "every acknowledged write survived")
	want(t, old.call("GET", "/v1/health", "", nil).status, 200, "the service on the old primary never went down")

	// 죽었던 MariaDB는 다시 떠서 복제본으로 붙는다
	until(t, "the old primary's MariaDB is back as a replica in sync", 90*time.Second, func() bool {
		return old.app.maria.Alive() && inSync(now, key, id, 2)
	})
	want(t, old.direct("SELECT @@read_only <> 'OFF'"), 1, "the restarted MariaDB is read-only")
	until(t, "writes resume", 20*time.Second, func() bool { return old.sql(key, id, "INSERT INTO entry VALUES (21)").status == 200 })
	until(t, "the new row reaches the restarted MariaDB", 20*time.Second, func() bool {
		return old.direct("SELECT COUNT(*) FROM `t_"+id+"`.entry") == 21
	})
	rec, _, err := old.app.store.GetMariaPrimary()
	if err != nil || rec == nil || rec.Down || rec.Node == oldName {
		t.Fatalf("primary record after the takeover: %+v %v", rec, err)
	}
	// SQLite 엔진의 DB도 새 주 노드로 간다
	until(t, "the sqlite database follows", 30*time.Second, func() bool {
		return nodeOf(old, key, lite) == now.opt.Cluster.Name && old.scalar(key, lite, "SELECT count(*) FROM note") == 1
	})

	// 복제본의 MariaDB만 죽으면 주 노드는 그대로이고, 죽은 것이 다시 떠서 따라온다
	var replica *node
	for _, n := range nodes {
		if n != now && n != old {
			replica = n
		}
	}
	replica.app.maria.Kill()
	until(t, "the replica's MariaDB is back in sync", 90*time.Second, func() bool {
		return replica.app.maria.Alive() && inSync(now, key, id, 2)
	})
	want(t, old.app.dbs.MariaPrimary(), now.opt.Cluster.Name, "the primary did not change when a replica's MariaDB died")
}

// 노드가 하나일 때: 전용 MariaDB가 죽으면 서비스가 다시 띄우고, 데이터가 그대로다.
func TestMariaDeathOnASingleNodeIsRestarted(t *testing.T) {
	s := start(t, managed(t))
	key := s.signup("kim")
	id := s.call("POST", "/v1/databases", key, M{"name": "shop"}).json["id"].(string)
	want(t, s.sql(key, id, "CREATE TABLE item (id INT PRIMARY KEY)").status, 200, "create table")
	want(t, s.sql(key, id, "INSERT INTO item VALUES (1)").status, 200, "insert")

	s.one.maria.Kill()
	want(t, s.sql(key, id, "SELECT 1").status != 200, true, "queries fail while MariaDB is dead")
	until(t, "MariaDB is restarted and serves again", 60*time.Second, func() bool {
		return s.sql(key, id, "INSERT INTO item VALUES (2)").status == 200
	})
	want(t, s.scalar(key, id, "SELECT COUNT(*) FROM item"), 2, "rows after the restart")
}
