package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/cluster"
	"github.com/jeongSeungha/cloudinfra/internal/config"
	"github.com/jeongSeungha/cloudinfra/internal/control"
	"github.com/jeongSeungha/cloudinfra/internal/secrets"
	"github.com/jeongSeungha/cloudinfra/internal/version"
)

const clusterSecret = "test-cluster-secret"

type node struct {
	*server
	app     *App
	opt     Options
	handler atomic.Pointer[App]
}

// stop은 이 노드를 내린다. 여러 번 불러도 된다.
func (n *node) stop() {
	if n.app != nil {
		n.handler.Store(nil)
		n.app.Close()
		n.app = nil
	}
}

// unreachable은 노드는 살려 둔 채 다른 노드와 사용자의 요청만 받지 못하게 한다.
func (n *node) unreachable() { n.handler.Store(nil) }

// restart는 내렸던 노드를 같은 데이터로 다시 띄운다.
func (n *node) restart() {
	n.t.Helper()
	app, err := New(n.opt)
	if err != nil {
		n.t.Fatalf("restart %s: %v", n.opt.Cluster.Name, err)
	}
	n.app = app
	n.handler.Store(app)
}

// startCluster는 한 프로세스 안에 노드 세 개를 띄워 묶는다.
func startCluster(t *testing.T) []*node { return startClusterWith(t, nil) }

// startClusterWith는 노드마다 tune으로 설정을 바꿔서 띄운다.
func startClusterWith(t *testing.T, tune func(*Options)) []*node {
	t.Helper()
	names := []string{"n1", "n2", "n3"}
	peers := make([]string, 3)
	members := make([]string, 3)
	for i, name := range names {
		peers[i] = freeURL(t)
		members[i] = name + "=" + peers[i]
	}
	l := config.DefaultLimits()
	l.RequestsPerMinute, l.SignupsPerHour, l.LoginFailsPer10Min = 1e9, 1e9, 1e9

	nodes := make([]*node, 3)
	errs := make([]error, 3)
	var wg sync.WaitGroup
	for i, name := range names {
		// 다른 노드가 알아야 하는 API 주소를 먼저 정해야 해서, 서버를 먼저 열고 App은 나중에 꽂는다.
		n := &node{}
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if app := n.handler.Load(); app != nil {
				app.ServeHTTP(w, r)
				return
			}
			http.Error(w, "starting", 503)
		}))
		t.Cleanup(ts.Close)
		dir := t.TempDir()
		n.server = &server{t: t, url: ts.URL, dataDir: dir}
		n.opt = Options{
			DataDir: dir, InviteCode: invite, Limits: l, ClusterSecret: clusterSecret, ClusterReady: 30 * time.Second,
			RepairEvery: 300 * time.Millisecond, BlobGrace: time.Second, PrimaryTick: 50 * time.Millisecond,
			Cluster: cluster.Config{Name: name, PeerURL: peers[i], ClientURL: freeURL(t), Members: strings.Join(members, ","),
				APIURL: ts.URL, TickMs: 20, ElectionMs: 200, Quiet: true},
		}
		if tune != nil {
			tune(&n.opt)
		}
		nodes[i] = n
		wg.Add(1)
		go func() {
			defer wg.Done()
			app, err := New(n.opt)
			if err == nil {
				n.handler.Store(app)
				n.app = app
			}
			errs[i] = err
		}()
	}
	wg.Wait()
	t.Cleanup(func() {
		for _, n := range nodes {
			n.stop()
		}
	})
	for i, err := range errs {
		if err != nil {
			t.Fatalf("start %s: %v", names[i], err)
		}
	}
	// 세 노드가 모두 살아 있다고 등록될 때까지 기다린다
	eventually(t, 10*time.Second, "all nodes alive", func() bool {
		return aliveCount(nodes[0].app) == 3
	})
	// 테스트가 주 노드를 알 수 있게 n1을 주 노드로 맞춘다 (먼저 적는 노드가 주 노드가 되므로 그대로 두면 매번 다르다).
	// 서비스 전용 MariaDB를 쓰면 MariaDB의 주 노드를 따르므로 건드리지 않는다.
	if nodes[0].opt.MariaPort == 0 {
		eventually(t, 10*time.Second, "n1 is the primary", func() bool {
			rec, rev, err := nodes[0].app.store.GetPrimary()
			if err != nil || rec == nil {
				return false
			}
			if rec.Node != "n1" {
				_, _ = nodes[0].app.store.SetPrimary(rev, control.Primary{Node: "n1", Epoch: rec.Epoch + 1})
				return false
			}
			return true
		})
	}
	return nodes
}

func aliveCount(a *App) int {
	members, err := a.node.Members(context.Background())
	if err != nil {
		return -1
	}
	n := 0
	for _, m := range members {
		if m.Alive {
			n++
		}
	}
	return n
}

func eventually(t *testing.T, limit time.Duration, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("%s: not true after %v", what, limit)
}

func TestClusterSharesAccountsAndKeys(t *testing.T) {
	n := startCluster(t)
	key := n[0].signup("kim")

	// 한 노드에서 가입하면 다른 노드에서도 그 키가 통한다
	for i, s := range n {
		want(t, s.call("GET", "/v1/usage", key, nil).status, 200, fmt.Sprintf("usage on n%d", i+1))
	}
	// 같은 이름으로는 다른 노드에서도 가입할 수 없다
	dup := n[1].call("POST", "/v1/accounts", "", M{"name": "KIM", "password": "password-1234", "invite": invite})
	want(t, dup.status, 409, "duplicate signup on another node")

	// 다른 노드에서 만든 키도, 지운 키도 모든 노드가 같이 안다
	made := n[1].call("POST", "/v1/keys", "", M{"name": "kim", "password": "password-1234", "label": "second"})
	want(t, made.status, 201, "new key on n2")
	second := made.json["key"].(string)
	want(t, n[2].call("GET", "/v1/databases", second, nil).status, 200, "second key on n3")
	want(t, n[2].call("DELETE", "/v1/keys/"+made.json["id"].(string), key, nil).status, 204, "revoke on n3")
	want(t, n[0].call("GET", "/v1/databases", second, nil).status, 401, "revoked key on n1")

	nodes := n[2].call("GET", "/v1/nodes", key, nil)
	want(t, nodes.status, 200, "node list")
	list := nodes.json["nodes"].([]any)
	want(t, len(list), 3, "node count")
	leaders, selves := 0, ""
	for _, v := range list {
		m := v.(M)
		want(t, m["alive"], any(true), "alive "+m["name"].(string))
		want(t, m["version"], any(version.String()), "version of "+m["name"].(string))
		if m["leader"] == true {
			leaders++
		}
		if m["self"] == true {
			selves += m["name"].(string)
		}
	}
	want(t, leaders, 1, "leader count")
	want(t, selves, "n3", "self")
	want(t, n[0].call("GET", "/v1/nodes", "", nil).status, 401, "node list without key")
	want(t, n[1].call("GET", "/v1/health", "", nil).json["node"], any("n2"), "health names the node")
	want(t, n[1].call("GET", "/v1/health", "", nil).json["version"], any(version.String()), "health tells the version")
}

func TestClusterDatabaseLivesOnOneNode(t *testing.T) {
	n := startCluster(t)
	key, other := n[0].signup("kim"), n[1].signup("lee")

	created := n[1].call("POST", "/v1/databases", key, M{"name": "shop"})
	want(t, created.status, 201, "create on n2")
	want(t, created.json["node"], any("n1"), "home node is the primary, whichever node took the request")
	id := created.json["id"].(string)

	// 파일은 주 노드에만 있다
	for i, s := range n {
		has := len(files(s.dataDir+"/dbs")) > 0
		want(t, has, i == 0, fmt.Sprintf("database file on n%d", i+1))
	}

	// 어느 노드로 보내도 같은 DB에 닿는다
	want(t, n[1].sql(key, id, "CREATE TABLE item (id INTEGER PRIMARY KEY, name TEXT)").status, 200, "create table via n2")
	ins := n[2].sql(key, id, "INSERT INTO item (name) VALUES (?), (?)", "pen", "cup")
	want(t, ins.status, 200, "insert via n3")
	want(t, ins.header.Get("X-Cloudinfra-Node"), "n1", "answered by")
	for i, s := range n {
		want(t, s.scalar(key, id, "SELECT count(*) FROM item"), 2, fmt.Sprintf("rows seen via n%d", i+1))
	}
	// 넘겨받은 노드에서 난 오류도 그대로 돌아온다
	bad := n[1].sql(key, id, "SELECT * FROM nothing")
	want(t, bad.status, 400, "sql error via n2")

	// 같은 이름은 다른 노드에서도 못 만든다
	want(t, n[2].call("POST", "/v1/databases", key, M{"name": "shop"}).status, 409, "same name on n3")
	// 다른 계정은 어느 노드로도 못 본다
	want(t, n[1].sql(other, id, "SELECT 1").status, 404, "someone else's database via n2")
	want(t, n[0].sql(other, id, "SELECT 1").status, 404, "someone else's database on its home")

	// 목록은 어느 노드에서나 같고, 크기는 DB가 있는 노드에서 가져온다
	second := n[2].newDB(key, "logs")
	for i, s := range n {
		l := s.call("GET", "/v1/databases", key, nil)
		rows := l.json["databases"].([]any)
		want(t, len(rows), 2, fmt.Sprintf("list size on n%d", i+1))
		for _, v := range rows {
			d := v.(M)
			if got := d["id"].(string); got != id && got != second {
				t.Fatalf("unknown database in the list: %s", l.body)
			}
			want(t, d["node"], any("n1"), "node of "+d["name"].(string))
			if size, _ := d["bytes"].(float64); size <= 0 {
				t.Fatalf("n%d reports no size for %v: %s", i+1, d["name"], l.body)
			}
		}
	}

	// 지우기도 넘어간다
	want(t, n[1].call("DELETE", "/v1/databases/"+id, key, nil).status, 204, "delete via n2")
	want(t, n[1].call("DELETE", "/v1/databases/"+second, key, nil).status, 204, "delete the second via n2")
	want(t, len(files(n[0].dataDir+"/dbs")), 0, "files left on n1")
	want(t, n[2].sql(key, id, "SELECT 1").status, 404, "query after delete")
}

func TestClusterFilesAreOnEveryNode(t *testing.T) {
	n := startCluster(t)
	key := n[0].signup("kim")
	made := n[2].call("PUT", "/v1/buckets/photos", key, nil)
	want(t, made.status, 201, "create bucket on n3")
	want(t, n[0].call("PUT", "/v1/buckets/photos", key, nil).status, 200, "create again via n1")

	data := make([]byte, 300_000)
	rand.Read(data)
	put := n[0].call("PUT", "/v1/buckets/photos/objects/a/cat.bin", key, data, "Content-Type", "image/png")
	want(t, put.status, 201, "upload via n1")
	for i, s := range n {
		want(t, len(files(s.dataDir+"/blobs")), 1, fmt.Sprintf("blobs on n%d", i+1))
		got := s.call("GET", "/v1/buckets/photos/objects/a/cat.bin", key, nil)
		want(t, got.status, 200, fmt.Sprintf("download via n%d", i+1))
		if !bytes.Equal(got.body, data) {
			t.Fatalf("content differs via n%d", i+1)
		}
		want(t, got.header.Get("Content-Type"), "image/png", "content type")
		want(t, len(keysOf(s.call("GET", "/v1/buckets/photos/objects", key, nil))), 1, "listing")
		u := s.call("GET", "/v1/usage", key, nil)
		want(t, u.json["storage"].(M)["bytes"], any(float64(300_000)), fmt.Sprintf("stored bytes on n%d", i+1))
	}
	want(t, n[1].call("DELETE", "/v1/buckets/photos/objects/a/cat.bin", key, nil).status, 204, "delete via n2")
	for i, s := range n {
		want(t, len(files(s.dataDir+"/blobs")), 0, fmt.Sprintf("blobs left on n%d", i+1))
	}
	want(t, n[0].call("DELETE", "/v1/buckets/photos", key, nil).status, 204, "delete bucket via n1")
}

func TestClusterCountsUsageOnce(t *testing.T) {
	n := startCluster(t)
	key := n[0].signup("kim")
	id := n[1].newDB(key, "shop") // n2에 1건
	for range 5 {
		n[0].sql(key, id, "SELECT 1") // n1이 받아 n2로 넘긴다: 5건으로만 세야 한다
	}
	n[2].sql(key, id, "SELECT 1") // n3에 1건
	// 노드마다 2초에 한 번 적으므로 잠깐 기다린다
	acct := accountID(t, n[1], key)
	var seen []int64
	eventually(t, 8*time.Second, "every node sees 7 requests", func() bool {
		seen = seen[:0]
		for _, s := range n {
			days, err := s.app.store.ListUsage(acct, 30)
			if err != nil || len(days) != 1 {
				return false
			}
			seen = append(seen, days[0].Requests)
		}
		return seen[0] == 7 && seen[1] == 7 && seen[2] == 7
	})
}

func accountID(t *testing.T, s *node, key string) string {
	t.Helper()
	k, err := s.app.store.KeyByHash(secrets.HashKey(key))
	if err != nil || k == nil {
		t.Fatalf("find key: %v", err)
	}
	return k.AccountID
}

func TestClusterWhenAHomeNodeIsDown(t *testing.T) {
	n := startCluster(t)
	key := n[0].signup("kim")
	onN1 := n[0].newDB(key, "here")
	onN3 := n[2].newDB(key, "there")
	n[2].call("PUT", "/v1/buckets/far", key, nil)
	n[2].call("PUT", "/v1/buckets/far/objects/x", key, "x")

	n[2].stop()

	// 내려간 노드의 DB는 복제본을 가진 노드가 이어받아 계속 된다
	want(t, n[0].sql(key, onN3, "SELECT 1").status, 200, "database of the stopped node")
	// 파일은 모든 노드에 있어서, 올린 노드가 꺼져도 받을 수 있다
	want(t, string(n[1].call("GET", "/v1/buckets/far/objects/x", key, nil).body), "x", "file uploaded through the stopped node")
	want(t, n[1].scalar(key, onN1, "SELECT 41 + 1"), 42, "database on a live node")

	// 둘이 남아 과반이므로 가입과 새 DB 만들기는 계속 된다
	other := n[1].signup("lee")
	n[0].newDB(other, "fresh")

	// 목록에는 이어받은 노드가 나온다
	l := n[0].call("GET", "/v1/databases", key, nil)
	want(t, l.status, 200, "list with a node down")
	for _, v := range l.json["databases"].([]any) {
		d := v.(M)
		want(t, d["node"] != "n3" && d["bytes"] != nil, true, "node and size of "+d["name"].(string))
	}
	eventually(t, 10*time.Second, "n3 shown as not alive", func() bool {
		for _, v := range n[0].call("GET", "/v1/nodes", key, nil).json["nodes"].([]any) {
			if m := v.(M); m["name"] == "n3" {
				return m["alive"] == false
			}
		}
		return false
	})

	// 하나만 남으면 과반이 안 돼 계정 정보를 읽지 못한다
	n[1].stop()
	alone := n[0].call("GET", "/v1/databases", key, nil)
	want(t, alone.status, 503, "request with no majority")
	want(t, alone.errCode(), "cluster_unavailable", "error code with no majority")
}

func TestClusterHopHeaderNeedsTheSecret(t *testing.T) {
	n := startCluster(t)
	key := n[0].signup("kim")
	id := n[1].newDB(key, "shop")

	// 비밀 값이 틀린 헤더는 없는 것으로 친다: 평소처럼 주 노드(n1)로 넘어가 답이 온다
	fake := n[1].call("POST", "/v1/databases/"+id+"/query", key, M{"sql": "SELECT 7"}, hopHeader, "guess")
	want(t, fake.status, 200, "wrong hop value")
	want(t, fake.header.Get("X-Cloudinfra-Node"), "n1", "still forwarded")

	// 맞는 헤더가 붙은 요청은 다시 넘기지 않는다
	real := n[1].call("POST", "/v1/databases/"+id+"/query", key, M{"sql": "SELECT 7"}, hopHeader, clusterSecret)
	want(t, real.status, 503, "hop request for data elsewhere")
	// 맞는 헤더가 있어도 API 키는 있어야 한다
	want(t, n[1].call("GET", "/v1/databases", "", nil, hopHeader, clusterSecret).status, 401, "hop without key")
}

func TestClusterNeedsASecret(t *testing.T) {
	_, err := New(Options{DataDir: t.TempDir(), Cluster: cluster.Config{Name: "n1", PeerURL: freeURL(t), ClientURL: freeURL(t),
		Members: "n1=http://127.0.0.1:1,n2=http://127.0.0.1:2", Quiet: true}})
	if err == nil {
		t.Fatal("started a multi-node cluster without a secret")
	}
}
