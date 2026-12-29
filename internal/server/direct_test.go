package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// withRelay는 서비스 전용 MariaDB에 직접 접속의 중계를 켠다. 제한은 테스트가 빨리 끝나게 짧게 둔다.
func withRelay(t *testing.T) func(*Options) {
	base := managed(t)
	return func(o *Options) {
		base(o)
		o.MariaRelayAddr, o.MariaGuardEvery = "127.0.0.1:0", 200*time.Millisecond
		o.Limits.DirectStatementTime, o.Limits.DirectAckWait = time.Second, time.Second
	}
}

// connect는 접속 정보로 MariaDB 드라이버의 연결을 연다.
func connect(t *testing.T, info M) *sql.DB {
	t.Helper()
	cfg := mysql.NewConfig()
	cfg.Net = "tcp"
	cfg.Addr = fmt.Sprintf("%s:%d", info["host"], int(info["port"].(float64)))
	// 비밀번호는 접속 정보에 없다. 사용자가 정한 것을 테스트가 넣어 둔다.
	pw, _ := info["password"].(string)
	cfg.User, cfg.Passwd, cfg.DBName = info["user"].(string), pw, info["database"].(string)
	cfg.Timeout, cfg.ReadTimeout = 5*time.Second, 10*time.Second
	conn, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(conn)
	t.Cleanup(func() { db.Close() })
	return db
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func scalarOf(t *testing.T, db *sql.DB, q string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var n int
	if err := db.QueryRowContext(ctx, q).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func mysqlErr(err error) uint16 {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return me.Number
	}
	return 0
}

func TestDirectAccess(t *testing.T) {
	tune := withRelay(t)
	s := start(t, func(o *Options) {
		tune(o)
		o.Limits.DatabaseBytes = 2 << 20
	})
	key := s.signup("kim")
	made := s.call("POST", "/v1/databases", key, M{"name": "shop"})
	want(t, made.status, 201, "create")
	id := made.json["id"].(string)

	r := s.call("GET", "/v1/databases/"+id+"/connection", key, nil)
	want(t, r.status, 200, "connection info")
	want(t, r.json["host"], any("127.0.0.1"), "host is the relay's address")
	want(t, r.json["user"], any(""), "no login until the user sets one")
	want(t, r.json["database"], any("t_"+id), "database")
	want(t, int(r.json["port"].(float64)), s.one.relay.Addr().(*net.TCPAddr).Port, "port is the relay's port")
	if _, shown := r.json["password"]; shown {
		t.Fatal("connection info must not carry a password")
	}

	// 계정 이름과 비밀번호는 사용자가 정한다. 규칙에 맞지 않으면 거절한다.
	conn := "/v1/databases/" + id + "/connection"
	for _, bad := range []M{
		{"user": "Shop", "password": "long enough pw"}, {"user": "ab", "password": "long enough pw"},
		{"user": "root", "password": "long enough pw"}, {"user": "u_" + id, "password": "long enough pw"},
		{"user": "cluster_repl", "password": "long enough pw"}, {"user": "shop'--", "password": "long enough pw"},
	} {
		want(t, s.call("PUT", conn, key, bad).errCode(), "bad_login", fmt.Sprint("login ", bad["user"]))
	}
	want(t, s.call("PUT", conn, key, M{"user": "shop_app", "password": "short"}).errCode(), "bad_password", "short password")
	want(t, s.call("PUT", conn, key, M{"password": "long enough pw"}).errCode(), "bad_login", "no name yet")
	// 따옴표와 역슬래시가 든 비밀번호도 그대로 된다 (해시로 넘기므로 SQL에 들어가지 않는다)
	const pw1 = `p'w"1\ with 한글 ; DROP`
	set := s.call("PUT", conn, key, M{"user": "shop_app", "password": pw1})
	want(t, set.status, 200, "set login")
	want(t, set.json["user"], any("shop_app"), "login name")
	if _, shown := set.json["password"]; shown {
		t.Fatal("the answer must not echo the password")
	}
	info := s.call("GET", conn, key, nil).json
	want(t, info["user"], any("shop_app"), "connection info shows the login")
	info["password"] = pw1
	var listed any
	for _, x := range s.call("GET", "/v1/databases", key, nil).json["databases"].([]any) {
		if x.(map[string]any)["id"] == id {
			listed = x.(map[string]any)["login"]
		}
	}
	want(t, listed, any("shop_app"), "list shows the login")
	// 서버에는 비밀번호의 원문이 없다
	owner, _ := s.one.store.AccountByName("kim")
	d, _ := s.one.store.GetDatabase(id, owner.ID)
	if d == nil || d.Login != "shop_app" || strings.Contains(fmt.Sprintf("%+v", *d), pw1) {
		t.Fatalf("record: %+v", d)
	}
	wrong := M{"host": info["host"], "port": info["port"], "user": "shop_app", "database": info["database"], "password": "not the password"}
	_, err := connect(t, wrong).Exec("SELECT 1")
	want(t, mysqlErr(err), uint16(1045), "wrong password is refused")

	other := s.signup("lee")
	want(t, s.call("GET", "/v1/databases/"+id+"/connection", other, nil).status, 404, "someone else's database")
	want(t, s.call("PUT", conn, other, M{"user": "thief", "password": "long enough pw"}).status, 404, "someone else's database")
	// 계정 이름은 서버 전체에서 하나다. 남이 쓰는 이름은 거절하고, 만들 때 함께 정하다 거절되면 DB도 남지 않는다.
	taken := s.call("POST", "/v1/databases", other, M{"name": "mine", "user": "shop_app", "password": "long enough pw"})
	want(t, taken.errCode(), "login_taken", "name used by another database")
	want(t, len(s.call("GET", "/v1/databases", other, nil).json["databases"].([]any)), 0, "no database left behind")
	// 만들 때 함께 정할 수 있다
	withLogin := s.call("POST", "/v1/databases", other, M{"name": "mine", "user": "lee_app", "password": "lee's password"})
	want(t, withLogin.status, 201, "create with login")
	want(t, withLogin.json["login"], any("lee_app"), "login in the answer")
	otherID := withLogin.json["id"].(string)
	leeInfo := s.call("GET", "/v1/databases/"+otherID+"/connection", other, nil).json
	leeInfo["password"] = "lee's password"
	lee := connect(t, leeInfo)
	mustExec(t, lee, "CREATE TABLE note (id INT PRIMARY KEY)")
	// 다른 사용자의 스키마는 보이지도 않고 쓸 수도 없다
	_, err = lee.Exec("SELECT * FROM `t_" + id + "`.item")
	want(t, mysqlErr(err), uint16(1142), "another tenant's schema is denied")
	want(t, s.call("POST", "/v1/databases", key, M{"name": "lite2", "engine": "sqlite", "user": "lite_app", "password": "long enough pw"}).errCode(), "direct_unavailable", "login on SQLite")
	lite := s.call("POST", "/v1/databases", key, M{"name": "lite", "engine": "sqlite"})
	want(t, s.call("GET", "/v1/databases/"+lite.json["id"].(string)+"/connection", key, nil).errCode(), "direct_unavailable", "SQLite database")

	// 드라이버로 붙어 쓰고, HTTP API에서 같은 내용이 보인다
	db := connect(t, info)
	mustExec(t, db, "CREATE TABLE item (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(50), body LONGBLOB)")
	mustExec(t, db, "INSERT INTO item (name) VALUES (?)", "사과")
	want(t, s.scalar(key, id, "SELECT COUNT(*) FROM item"), 1, "row written directly is visible through HTTP")
	want(t, scalarOf(t, db, "SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME NOT IN ('information_schema', 't_"+id+"')"), 0, "other schemas stay hidden")

	// 한 문장의 실행 시간 상한
	began := time.Now()
	var slept int
	err = db.QueryRow("SELECT SLEEP(5)").Scan(&slept)
	if took := time.Since(began); took > 3*time.Second || (err == nil && slept != 1) {
		t.Fatalf("statement time limit: took %v, err %v, result %d", took, err, slept)
	}

	// 크기 한도: 직접 쓴 것도 주기적으로 재서 넘으면 쓰기 권한을 거둔다
	// 넘는 순간 서비스가 연결을 끊으므로 넣다가 실패하는 것이 정상이다
	for i := 0; i < 20; i++ {
		if _, err := db.Exec("INSERT INTO item (name, body) VALUES ('big', REPEAT('x', 1000000))"); err != nil {
			break
		}
	}
	until(t, "writes are refused once over the size limit", 10*time.Second, func() bool {
		_, err := db.Exec("INSERT INTO item (name) VALUES ('more')")
		return mysqlErr(err) == 1142 // INSERT command denied
	})
	want(t, scalarOf(t, db, "SELECT COUNT(*) FROM item WHERE name = 'big'") >= 1, true, "reads still work over the limit")
	mustExec(t, db, "DELETE FROM item WHERE name = 'big'")

	// 비밀번호를 바꾸면 (이름은 그대로) 옛 비밀번호로는 붙지 못하고, 열려 있던 연결은 끊긴다. HTTP API는 계속 된다.
	want(t, s.call("PUT", conn, key, M{"password": "second password"}).status, 200, "change password")
	until(t, "the open connection is cut", 5*time.Second, func() bool { return db.Ping() != nil })
	_, err = connect(t, info).Exec("SELECT 1")
	want(t, mysqlErr(err), uint16(1045), "old password is refused")
	info["password"] = "second password"
	want(t, scalarOf(t, connect(t, info), "SELECT COUNT(*) FROM item WHERE name = '사과'"), 1, "new password works")
	want(t, s.sql(key, id, "SELECT 1").status, 200, "HTTP still works")

	// 이름을 바꾸면 옛 이름으로는 붙지 못한다
	want(t, s.call("PUT", conn, key, M{"user": "shop_v2", "password": "third password"}).status, 200, "rename")
	_, err = connect(t, info).Exec("SELECT 1")
	want(t, mysqlErr(err) == 1045 || mysqlErr(err) == 1698, true, "old name is refused")
	info["user"], info["password"] = "shop_v2", "third password"
	want(t, scalarOf(t, connect(t, info), "SELECT COUNT(*) FROM item WHERE name = '사과'"), 1, "new name works")
	// 옛 이름은 다시 쓸 수 있게 풀린다
	want(t, s.call("PUT", "/v1/databases/"+otherID+"/connection", other, M{"user": "shop_app", "password": "long enough pw"}).status, 200, "freed name")

	// 계정을 지우면 직접 붙지 못하고 HTTP API는 그대로 된다
	want(t, s.call("DELETE", conn, key, nil).status, 204, "drop login")
	_, err = connect(t, info).Exec("SELECT 1")
	want(t, mysqlErr(err) == 1045 || mysqlErr(err) == 1698, true, "dropped login is refused")
	want(t, s.call("GET", conn, key, nil).json["user"], any(""), "no login after drop")
	want(t, s.scalar(key, id, "SELECT COUNT(*) FROM item WHERE name = '사과'"), 1, "HTTP still works after drop")

	// DB를 지우면 그 직접 접속 계정도 없어진다
	want(t, s.call("DELETE", "/v1/databases/"+otherID, other, nil).status, 204, "delete database")
	left := -1
	_ = s.one.maria.DB().QueryRow("SELECT COUNT(*) FROM mysql.user WHERE User IN ('shop_app', 'lee_app', 'shop_v2')").Scan(&left)
	want(t, left, 0, "logins are gone")
}

func TestDirectAccessNeedsManagedMaria(t *testing.T) {
	_, err := New(Options{DataDir: t.TempDir(), MariaRelayAddr: "127.0.0.1:0"})
	if err == nil || !strings.Contains(err.Error(), "MARIADB_PORT") {
		t.Fatalf("relay without MARIADB_PORT: %v", err)
	}
}

func TestDirectAccessFollowsPrimary(t *testing.T) {
	// 끝에서 복제본의 MariaDB를 죽여 "복제본이 없을 때"를 본다. 그래서 다시 띄우지 않게 한다.
	tune := withRelay(t)
	nodes := startClusterWith(t, func(o *Options) { tune(o); o.MariaNoRestart = true })
	key := nodes[0].signup("kim")
	until(t, "a primary is chosen", 20*time.Second, func() bool { return nodes[0].app.dbs.MariaPrimary() != "" })
	primary := mariaPrimary(nodes, nodes[0])
	until(t, "replicas attach", 30*time.Second, func() bool {
		return primary.direct("SELECT VARIABLE_VALUE FROM information_schema.GLOBAL_STATUS WHERE VARIABLE_NAME = 'Rpl_semi_sync_master_clients'") == 2
	})
	made := primary.call("POST", "/v1/databases", key, M{"name": "shop"})
	want(t, made.status, 201, "create")
	id := made.json["id"].(string)

	// 주 노드가 아닌 노드의 중계로 붙어도 주 노드에 쓴다
	var via *node
	for _, n := range nodes {
		if n != primary {
			via = n
			break
		}
	}
	// 주 노드가 아닌 노드로 보낸 계정 설정도 주 노드로 넘어가고, 복제본에도 같은 계정이 생긴다
	want(t, via.call("PUT", "/v1/databases/"+id+"/connection", key, M{"user": "shop_app", "password": "shop password"}).status, 200, "set login through another node")
	info := via.call("GET", "/v1/databases/"+id+"/connection", key, nil).json
	info["password"] = "shop password"
	until(t, "the login reaches the replica", 10*time.Second, func() bool {
		return via.direct("SELECT COUNT(*) FROM mysql.user WHERE User = 'shop_app'") == 1
	})
	want(t, int(info["port"].(float64)), via.app.relay.Addr().(*net.TCPAddr).Port, "the node that answered gives its own relay")
	db := connect(t, info)
	db.SetMaxOpenConns(1)
	mustExec(t, db, "CREATE TABLE item (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(50))")
	mustExec(t, db, "INSERT INTO item (name) VALUES ('before')")
	want(t, primary.direct("SELECT COUNT(*) FROM `t_"+id+"`.item"), 1, "the write landed on the primary")

	// 주 노드가 죽으면 중계는 옛 연결을 끊고, 다시 붙으면 새 주 노드로 잇는다
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	primary.crash()
	until(t, "a new primary takes over", 30*time.Second, func() bool {
		p := via.app.dbs.MariaPrimary()
		return p != "" && p != primary.opt.Cluster.Name
	})
	until(t, "the old connection is closed", 5*time.Second, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return conn.PingContext(ctx) != nil
	})
	conn.Close()
	until(t, "writes work through the same relay", 30*time.Second, func() bool {
		_, err := db.Exec("INSERT INTO item (name) VALUES ('after')")
		return err == nil
	})
	want(t, scalarOf(t, db, "SELECT COUNT(*) FROM item WHERE name = 'before'"), 1, "the row written before failover is there")

	// 복제본이 모두 없으면 직접 접속의 쓰기는 끝없이 기다리지 않고 끊긴다
	newPrimary := byName(nodes, via.app.dbs.MariaPrimary())
	for _, n := range nodes {
		if n.app != nil && n != newPrimary {
			n.app.maria.Kill()
		}
	}
	until(t, "the primary notices", 10*time.Second, func() bool {
		return newPrimary.direct("SELECT VARIABLE_VALUE FROM information_schema.GLOBAL_STATUS WHERE VARIABLE_NAME = 'Rpl_semi_sync_master_clients'") == 0
	})
	began := time.Now()
	_, err = db.Exec("INSERT INTO item (name) VALUES ('no replica')")
	if err == nil {
		t.Fatal("a write without replicas succeeded")
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("a write without replicas was cut after %v", took)
	}
}
