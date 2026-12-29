package server

import (
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/cluster"
	"github.com/jeongSeungha/cloudinfra/internal/config"
	"github.com/jeongSeungha/cloudinfra/internal/redundancy/pair"
)

// 이중화(노드 2대)의 테스트. 한 프로세스 안에 노드 둘을 띄운다.

type pnode struct {
	*server
	pair *Pair
	opt  Options
	po   PairOptions
	cut  atomic.Bool // 참이면 평소의 길로 오는 요청에 답하지 않는다 (Wi-Fi가 끊긴 것처럼)
}

func (n *pnode) stop() {
	if n.pair != nil {
		n.pair.Close()
		n.pair = nil
	}
}

func (n *pnode) restart() {
	n.t.Helper()
	p, err := NewPair(n.opt, n.po)
	if err != nil {
		n.t.Fatalf("restart %s: %v", n.opt.Cluster.Name, err)
	}
	n.pair = p
}

func (n *pnode) status() pair.Status {
	if n.pair == nil {
		return pair.Status{}
	}
	return n.pair.Status()
}

func (n *pnode) is(role string, gen uint64) bool {
	st := n.status()
	return st.Role == role && st.Generation == gen && st.Serving
}

// closedPort는 아무도 듣지 않는 주소다. 접속하면 거절당한다 (닿기는 한다).
func closedPort(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// startPair는 노드 a와 b를 이중화로 띄우고, a가 주 노드, b가 대기 노드로 뜰 때까지 기다린다.
func startPair(t *testing.T, tune func(*Options, *PairOptions)) (a, b *pnode) {
	t.Helper()
	names := []string{"a", "b"}
	peers := []string{freeURL(t), freeURL(t)}
	members := "a=" + peers[0] + ",b=" + peers[1]
	l := config.DefaultLimits()
	l.RequestsPerMinute, l.SignupsPerHour, l.LoginFailsPer10Min = 1e9, 1e9, 1e9
	nodes := make([]*pnode, 2)
	for i := range names {
		n := &pnode{}
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if p := n.pair; p != nil && !n.cut.Load() {
				p.ServeHTTP(w, r)
				return
			}
			http.Error(w, "down", 503)
		}))
		t.Cleanup(ts.Close)
		dir := t.TempDir()
		n.server = &server{t: t, url: ts.URL, dataDir: dir}
		nodes[i] = n
	}
	for i, name := range names {
		n := nodes[i]
		n.opt = Options{
			DataDir: n.dataDir, InviteCode: invite, Limits: l, ClusterSecret: clusterSecret, ClusterReady: 20 * time.Second,
			RepairEvery: 200 * time.Millisecond, BlobGrace: time.Second,
			Cluster: cluster.Config{Name: name, PeerURL: peers[i], ClientURL: freeURL(t), Members: members,
				APIURL: n.url, TickMs: 20, ElectionMs: 200, Quiet: true},
		}
		n.po = PairOptions{PeerURL: nodes[1-i].url, FailAfter: 800 * time.Millisecond, Tick: 100 * time.Millisecond, StandbyReady: 5 * time.Second}
		if tune != nil {
			tune(&n.opt, &n.po)
		}
		n.restart()
	}
	t.Cleanup(func() {
		for _, n := range nodes {
			n.stop()
		}
	})
	a, b = nodes[0], nodes[1]
	eventually(t, 30*time.Second, "a is primary, b is standby", func() bool {
		return a.is(pair.Primary, 1) && b.is(pair.Standby, 1)
	})
	return a, b
}

// healthy는 대기 노드가 "온전히 따라가고 있다"고 판단할 때까지 기다린다. 그래야 스스로 이어받는다.
func (n *pnode) waitHealthy() {
	n.t.Helper()
	eventually(n.t, 20*time.Second, "standby healthy", func() bool { return n.pair != nil && time.Since(time.Unix(0, n.pair.healthyAt.Load())) < time.Second })
}

// okSoon은 요청이 200으로 답할 때까지 되풀이한다 (역할이 바뀌는 동안에는 503이 온다).
func okSoon(t *testing.T, what string, call func() response) response {
	t.Helper()
	var r response
	eventually(t, 30*time.Second, what, func() bool {
		r = call()
		return r.status == 200 || r.status == 201
	})
	return r
}

func TestPairReplicatesAndForwards(t *testing.T) {
	a, b := startPair(t, nil)
	key := a.signup("kim")
	id := a.newDB(key, "shop")
	want(t, a.sql(key, id, "CREATE TABLE t(x)").status, 200, "create table")
	want(t, a.sql(key, id, "INSERT INTO t VALUES (1),(2)").status, 200, "insert")

	// 대기 노드로 요청해도 같은 계정과 데이터가 보인다
	want(t, b.scalar(key, id, "SELECT count(*) FROM t"), 2, "rows through standby")
	want(t, b.call("GET", "/v1/health", "", nil).json["pair"], any(pair.Standby), "standby role in health")
	want(t, a.call("GET", "/v1/health", "", nil).json["pair"], any(pair.Primary), "primary role in health")

	// 대기 노드는 투표하지 않는 구성원이다
	if !b.pair.app.Load().node.IsLearner() || a.pair.app.Load().node.IsLearner() {
		t.Fatal("b should be a learner and a should not")
	}
	// 대기 노드로 쓴 것도 된다 (주 노드로 넘어간다)
	want(t, b.sql(key, id, "INSERT INTO t VALUES (3)").status, 200, "write through standby")
	want(t, a.scalar(key, id, "SELECT count(*) FROM t"), 3, "rows on primary")
}

func TestPairPrimaryRunsAloneWhenStandbyIsDown(t *testing.T) {
	a, b := startPair(t, nil)
	key := a.signup("kim")
	id := a.newDB(key, "shop")
	want(t, a.sql(key, id, "CREATE TABLE t(x)").status, 200, "create table")
	want(t, a.call("PUT", "/v1/buckets/docs", key, nil).status, 201, "bucket")

	b.stop()
	// 대기 노드가 꺼졌다고 판단하기 전에는 복제하지 못한 쓰기를 거절하고, 판단한 뒤에는 혼자 받는다
	okSoon(t, "write alone", func() response { return a.sql(key, id, "INSERT INTO t VALUES (1)") })
	okSoon(t, "upload alone", func() response { return a.call("PUT", "/v1/buckets/docs/objects/a.txt", key, "hello") })
	want(t, a.pair.app.Load().node.IsLearner(), false, "primary still votes")
	if st := a.status(); st.Role != pair.Primary || st.Generation != 1 {
		t.Fatalf("primary changed: %+v", st)
	}

	// 대기 노드가 돌아오면 꺼져 있던 동안의 쓰기를 받는다
	b.restart()
	eventually(t, 30*time.Second, "b back as standby", func() bool { return b.is(pair.Standby, 1) })
	b.waitHealthy()
	eventually(t, 20*time.Second, "b has the copy", func() bool {
		return len(files(filepath.Join(b.dataDir, "replicas"))) > 0 && len(files(filepath.Join(b.dataDir, "blobs"))) > 0
	})
}

func TestPairStandbyTakesOverAndOldPrimaryRejoins(t *testing.T) {
	witness := closedPort(t) // 접속을 거절하는 주소: 닿는 공유기 구실을 한다
	a, b := startPair(t, func(o *Options, po *PairOptions) { po.Witness = witness })
	key := a.signup("kim")
	id := a.newDB(key, "shop")
	want(t, a.sql(key, id, "CREATE TABLE t(x)").status, 200, "create table")
	want(t, a.sql(key, id, "INSERT INTO t VALUES (1),(2)").status, 200, "insert")
	want(t, a.call("PUT", "/v1/buckets/docs", key, nil).status, 201, "bucket")
	want(t, a.call("PUT", "/v1/buckets/docs/objects/a.txt", key, "hello").status, 201, "upload")
	b.waitHealthy()

	// 주 노드가 죽으면 대기 노드가 스스로 이어받는다. 계정, 키, DB, 파일이 그대로다.
	a.stop()
	eventually(t, 30*time.Second, "b takes over", func() bool { return b.is(pair.Primary, 2) })
	want(t, b.pair.app.Load().node.IsLearner(), false, "b votes now")
	r := okSoon(t, "read after takeover", func() response { return b.sql(key, id, "SELECT count(*) FROM t") })
	want(t, r.rows()[0][0], any(float64(2)), "rows after takeover")
	okSoon(t, "write after takeover", func() response { return b.sql(key, id, "INSERT INTO t VALUES (3)") })
	got := okSoon(t, "download after takeover", func() response { return b.call("GET", "/v1/buckets/docs/objects/a.txt", key, nil) })
	want(t, string(got.body), "hello", "file after takeover")

	// 옛 주 노드가 돌아오면 스스로 물러나 대기 노드가 되고, 옛 합의 저장소는 치워 둔다
	a.restart()
	eventually(t, 40*time.Second, "a rejoins as standby", func() bool { return a.is(pair.Standby, 2) })
	if got, _ := filepath.Glob(filepath.Join(a.dataDir, "stale", "consensus-*")); len(got) == 0 {
		t.Fatal("old consensus data was not kept")
	}
	r = okSoon(t, "read through old primary", func() response { return a.sql(key, id, "SELECT count(*) FROM t") })
	want(t, r.rows()[0][0], any(float64(3)), "rows through old primary")

	// 한 번 더: 이번에는 b가 죽고 a가 이어받는다. b가 주 노드였던 동안의 쓰기가 a에 있어야 한다.
	a.waitHealthy()
	b.stop()
	eventually(t, 30*time.Second, "a takes over", func() bool { return a.is(pair.Primary, 3) })
	r = okSoon(t, "read after second takeover", func() response { return a.sql(key, id, "SELECT count(*) FROM t") })
	want(t, r.rows()[0][0], any(float64(3)), "rows after second takeover")
}

func TestPairHotlineStopsTakeoverAndSplitBrainResolves(t *testing.T) {
	a, b := startPair(t, func(o *Options, po *PairOptions) { po.Hotline, po.HotlinePort = "127.0.0.0/8", -1 })
	key := a.signup("kim")
	b.waitHealthy()
	eventually(t, 10*time.Second, "b knows a's hotline", func() bool {
		st, _ := pair.Load(b.dataDir)
		return st.PeerHotline != ""
	})

	// 평소의 길만 끊긴다. 핫라인으로는 주 노드가 보이므로 대기 노드는 이어받지 않는다.
	a.cut.Store(true)
	time.Sleep(4 * b.po.FailAfter)
	if st := b.status(); st.Role != pair.Standby {
		t.Fatalf("b took over although the hotline shows a alive: %+v", st)
	}

	// 두 노드 사이의 길이 핫라인까지 모두 끊기면 대기 노드는 주 노드가 죽었다고 보고 이어받는다.
	// a는 살아 있으므로 둘 다 주 노드가 된다 (스플릿 브레인).
	b.cut.Store(true)
	for _, n := range []*pnode{a, b} {
		n.pair.mu.Lock()
		n.pair.hotOff = true
		n.pair.mu.Unlock()
	}
	eventually(t, 30*time.Second, "b takes over", func() bool { return b.is(pair.Primary, 2) })
	if st := a.status(); st.Role != pair.Primary || st.Generation != 1 {
		t.Fatalf("a should still think it is primary: %+v", st)
	}

	// 길이 다시 이어지면 세대가 낮은 a가 물러난다
	a.cut.Store(false)
	b.cut.Store(false)
	eventually(t, 40*time.Second, "a steps down", func() bool { return a.is(pair.Standby, 2) })
	okSoon(t, "account survives on the new primary", func() response { return b.call("GET", "/v1/account", key, nil) })
}

func TestPairWitnessUnreachable(t *testing.T) {
	// 답이 없는 주소: 닿지 않는 공유기 구실을 한다
	a, b := startPair(t, func(o *Options, po *PairOptions) { po.Witness = "10.255.255.1:9" })
	key := a.signup("kim")
	id := a.newDB(key, "shop")
	want(t, a.sql(key, id, "CREATE TABLE t(x)").status, 200, "create table")
	b.waitHealthy()

	// 대기 노드가 꺼졌는데 공유기도 보이지 않으면, 주 노드는 끊긴 쪽이 자기라고 보고 쓰기를 받지 않는다. 읽기는 받는다.
	b.stop()
	eventually(t, 30*time.Second, "a refuses writes", func() bool {
		return a.sql(key, id, "INSERT INTO t VALUES (1)").errCode() == "isolated"
	})
	want(t, a.call("GET", "/v1/account", key, nil).status, 200, "read while isolated")
	b.restart()
	eventually(t, 30*time.Second, "b back", func() bool { return b.is(pair.Standby, 1) })
	okSoon(t, "a accepts writes again", func() response { return a.sql(key, id, "INSERT INTO t VALUES (1)") })
	b.waitHealthy()

	// 주 노드가 죽었는데 공유기도 보이지 않으면, 대기 노드는 끊긴 쪽이 자기일 수 있어 이어받지 않는다
	a.stop()
	time.Sleep(4*b.po.FailAfter + 5*time.Second)
	if st := b.status(); st.Role != pair.Standby {
		t.Fatalf("b took over without reaching the witness: %+v", st)
	}
}

func TestPairManualPromote(t *testing.T) {
	a, b := startPair(t, func(o *Options, po *PairOptions) { po.Manual = true })
	key := a.signup("kim")
	b.waitHealthy()
	a.stop()
	time.Sleep(4 * b.po.FailAfter)
	if st := b.status(); st.Role != pair.Standby {
		t.Fatalf("b took over although automatic takeover is off: %+v", st)
	}
	// 비밀 값이 없으면 받지 않는다
	want(t, b.call("POST", "/internal/pair/promote", "", nil).status, 404, "promote without secret")
	want(t, b.call("POST", "/internal/pair/promote", "", nil, pair.HopHeader, clusterSecret).status, 202, "promote")
	eventually(t, 30*time.Second, "b promoted", func() bool { return b.is(pair.Primary, 2) })
	okSoon(t, "account after manual promote", func() response { return b.call("GET", "/v1/account", key, nil) })
}

func TestPairStandbyDoesNotTakeOverRightAfterRestart(t *testing.T) {
	a, b := startPair(t, nil)
	a.signup("kim")
	b.waitHealthy()
	// 대기 노드가 꺼져 있던 사이에 주 노드도 죽는다. 다시 뜬 대기 노드는 자기가 최신인지 알 수 없으므로 스스로 이어받지 않는다.
	b.stop()
	a.stop()
	b.restart()
	time.Sleep(4*b.po.FailAfter + 2*time.Second)
	if st := b.status(); st.Role != pair.Standby {
		t.Fatalf("b took over without having seen the primary: %+v", st)
	}
	// 주 노드가 돌아오면 다시 붙는다
	a.restart()
	eventually(t, 40*time.Second, "pair is back", func() bool { return a.is(pair.Primary, 1) && b.is(pair.Standby, 1) })
}

func TestPairMariaDBFailover(t *testing.T) {
	tuneMaria := managed(t)
	a, b := startPair(t, func(o *Options, po *PairOptions) { tuneMaria(o) })
	key := a.signup("kim")
	// 대기 노드의 MariaDB가 복제본으로 붙을 때까지는 만들 수 없다
	made := okSoon(t, "create mariadb database", func() response {
		return a.call("POST", "/v1/databases", key, M{"name": "shop", "engine": "mariadb"})
	})
	id := made.json["id"].(string)
	want(t, a.sql(key, id, "CREATE TABLE t(x INT)").status, 200, "create table")
	want(t, a.sql(key, id, "INSERT INTO t VALUES (1),(2)").status, 200, "insert")
	b.waitHealthy()

	// 대기 노드가 꺼져도 주 노드는 혼자 쓰기를 받는다
	b.stop()
	okSoon(t, "mariadb write alone", func() response { return a.sql(key, id, "INSERT INTO t VALUES (3)") })
	b.restart()
	eventually(t, 60*time.Second, "b back as standby", func() bool { return b.is(pair.Standby, 1) })
	b.waitHealthy()

	// 주 노드가 죽으면 대기 노드가 이어받고, 혼자 쓴 것까지 모두 있다
	a.stop()
	eventually(t, 60*time.Second, "b takes over", func() bool { return b.is(pair.Primary, 2) })
	r := okSoon(t, "read after takeover", func() response { return b.sql(key, id, "SELECT count(*) FROM t") })
	want(t, r.rows()[0][0], any(float64(3)), "rows after takeover")
	okSoon(t, "write after takeover", func() response { return b.sql(key, id, "INSERT INTO t VALUES (4)") })

	// 옛 주 노드가 돌아와 대기 노드가 되고, 다시 한 번 이어받는다
	a.restart()
	eventually(t, 60*time.Second, "a rejoins as standby", func() bool { return a.is(pair.Standby, 2) })
	a.waitHealthy()
	b.stop()
	eventually(t, 60*time.Second, "a takes over", func() bool { return a.is(pair.Primary, 3) })
	r = okSoon(t, "read after second takeover", func() response { return a.sql(key, id, "SELECT count(*) FROM t") })
	want(t, r.rows()[0][0], any(float64(4)), "rows after second takeover")
}

// soloFirst는 노드 a를 이중화로 띄우기 전에 같은 데이터 폴더로 혼자 띄워 fill을 하고 내린다. 혼자일 때의 합의 저장소 주소는
// 이중화에서 쓸 주소와 다르다 (실제로도 혼자일 때는 127.0.0.1이고, 묶을 때 내부망 주소로 바꾼다).
func soloFirst(t *testing.T, o Options, fill func(s *server)) {
	t.Helper()
	o.ClusterSecret = ""
	o.Cluster.Members, o.Cluster.PeerURL, o.Cluster.APIURL = "", freeURL(t), ""
	app, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(app)
	fill(&server{t: t, url: ts.URL, dataDir: o.DataDir, one: app})
	ts.Close()
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
}

// 혼자 돌던 노드를 이중화로 바꾼다. 있던 데이터가 대기 노드로 가고, 대기 노드가 이어받아도 남아 있어야 한다.
func TestPairFromSoloNode(t *testing.T) {
	var key, id string
	a, b := startPair(t, func(o *Options, _ *PairOptions) {
		if o.Cluster.Name != "a" {
			return
		}
		soloFirst(t, *o, func(s *server) {
			key = s.signup("kim")
			id = s.newDB(key, "shop")
			want(t, s.sql(key, id, "CREATE TABLE t(x)").status, 200, "create table alone")
			want(t, s.sql(key, id, "INSERT INTO t VALUES (1),(2)").status, 200, "insert alone")
		})
	})
	want(t, a.scalar(key, id, "SELECT count(*) FROM t"), 2, "rows on a")
	want(t, b.scalar(key, id, "SELECT count(*) FROM t"), 2, "rows through standby")
	// 다시 떠도 짝이 유지된다 (고친 주소가 저장돼 있다)
	a.stop()
	a.restart()
	eventually(t, 40*time.Second, "pair is back", func() bool { return a.is(pair.Primary, 1) && b.is(pair.Standby, 1) })
	okSoon(t, "write as a pair", func() response { return a.sql(key, id, "INSERT INTO t VALUES (3)") })
	b.waitHealthy()
	a.stop()
	eventually(t, 30*time.Second, "b takes over", func() bool { return b.is(pair.Primary, 2) })
	r := okSoon(t, "read after takeover", func() response { return b.sql(key, id, "SELECT count(*) FROM t") })
	want(t, r.rows()[0][0], any(float64(3)), "rows after takeover")
}

// MariaDB 엔진의 DB와 직접 접속 계정도 함께 간다. 혼자일 때는 복제 기록(binlog) 없이 쓴 것이라 통째로 받아야 한다.
func TestPairFromSoloNodeMariaDB(t *testing.T) {
	tuneMaria := withRelay(t)
	const pw = "long enough pw"
	var key, id string
	a, b := startPair(t, func(o *Options, _ *PairOptions) {
		tuneMaria(o)
		o.MariaPort = freePort(t)
		if o.Cluster.Name != "a" {
			return
		}
		soloFirst(t, *o, func(s *server) {
			key = s.signup("kim")
			made := s.call("POST", "/v1/databases", key, M{"name": "shop", "engine": "mariadb"})
			want(t, made.status, 201, "create mariadb database alone")
			id = made.json["id"].(string)
			want(t, s.sql(key, id, "CREATE TABLE t(x INT)").status, 200, "create table alone")
			want(t, s.sql(key, id, "INSERT INTO t VALUES (1),(2)").status, 200, "insert alone")
			want(t, s.call("PUT", "/v1/databases/"+id+"/connection", key, M{"user": "shop_app", "password": pw}).status, 200, "set login alone")
		})
	})
	okSoon(t, "write as a pair", func() response { return a.sql(key, id, "INSERT INTO t VALUES (3)") })
	b.waitHealthy()
	a.stop()
	eventually(t, 60*time.Second, "b takes over", func() bool { return b.is(pair.Primary, 2) })
	r := okSoon(t, "read after takeover", func() response { return b.sql(key, id, "SELECT count(*) FROM t") })
	want(t, r.rows()[0][0], any(float64(3)), "rows after takeover")
	// 직접 접속 계정이 새 주 노드에서도 같은 비밀번호로 붙는다
	info := b.call("GET", "/v1/databases/"+id+"/connection", key, nil)
	want(t, info.status, 200, "connection info on b")
	info.json["password"] = pw
	db := connect(t, info.json)
	// 이어받은 직후에는 중계가 아직 새 주 노드를 모를 수 있다. 프로그램이 다시 붙듯이 되풀이한다.
	asked := time.Now()
	eventually(t, 5*time.Second, "login works on b", func() bool {
		var n int
		err := db.QueryRow("SELECT count(*) FROM t").Scan(&n)
		if mysqlErr(err) != 0 {
			t.Fatalf("login on b: %v", err) // 계정이나 권한이 빠졌다. 기다려서 풀릴 일이 아니다
		}
		return err == nil && n == 3
	})
	t.Logf("직접 접속이 %s 만에 됐습니다", time.Since(asked).Round(time.Millisecond))
}

func TestPairNeedsPeerURL(t *testing.T) {
	opt := Options{DataDir: t.TempDir(), ClusterSecret: clusterSecret,
		Cluster: cluster.Config{Name: "a", PeerURL: "http://127.0.0.1:1", ClientURL: "http://127.0.0.1:2", Members: "a=http://127.0.0.1:1,b=http://127.0.0.1:3"}}
	if _, err := NewPair(opt, PairOptions{}); err == nil || !strings.Contains(err.Error(), "PAIR_NODE_URL") {
		t.Fatalf("want an error about the peer address, got %v", err)
	}
}
