package server

import (
	"database/sql"
	"encoding/base64"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/jeongSeungha/cloudinfra/internal/config"
)

// MariaDB 엔진의 테스트는 실제 MariaDB가 있어야 돈다. 관리 계정의 주소를 TEST_MARIADB_DSN으로 준다.
// 예: TEST_MARIADB_DSN='root:<비밀번호>@tcp(127.0.0.1:3399)/' go test ./internal/server -run Maria
// 데이터 폴더가 이 컴퓨터에서 보이면 TEST_MARIADB_DATADIR로 준다 (크기 한도 테스트에 필요하다).
func startMaria(t *testing.T, tune func(*Options)) (*server, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("TEST_MARIADB_DSN")
	if dsn == "" {
		t.Skip("TEST_MARIADB_DSN이 없어 건너뜁니다")
	}
	admin, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	s := start(t, func(o *Options) {
		o.MariaDSN, o.MariaDataDir = dsn, os.Getenv("TEST_MARIADB_DATADIR")
		if tune != nil {
			tune(o)
		}
	})
	return s, admin
}

func count(t *testing.T, admin *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := admin.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// dropLater는 테스트가 끝나면 그 테스트가 만든 DB를 지운다.
func (s *server) dropLater(key string, ids ...string) {
	s.t.Cleanup(func() {
		for _, id := range ids {
			s.call("DELETE", "/v1/databases/"+id, key, nil)
		}
	})
}

func TestMariaLifecycle(t *testing.T) {
	s, admin := startMaria(t, nil)
	key := s.signup("kim")
	made := s.call("POST", "/v1/databases", key, M{"name": "shop"})
	want(t, made.status, 201, "create")
	want(t, made.json["engine"], any("mariadb"), "MariaDB is the default engine once it is configured")
	id := made.json["id"].(string)
	s.dropLater(key, id)

	want(t, s.sql(key, id, "CREATE TABLE item (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(100), price DECIMAL(12,2), w DOUBLE, raw BLOB, made DATETIME, n BIGINT)").status, 200, "create table")
	data := []byte{0, 1, 2, 255}
	ins := s.sql(key, id, "INSERT INTO item (name, price, w, raw, made, n) VALUES (?, ?, ?, ?, ?, ?)",
		"사과", "1200.50", 0.25, M{"$blob": base64.StdEncoding.EncodeToString(data)}, "2026-12-08 10:00:00", 9007199254740993)
	want(t, ins.status, 200, "insert")
	want(t, ins.json["changes"], any(float64(1)), "changes")
	want(t, ins.json["lastInsertRowid"], any(float64(1)), "rowid")
	s.sql(key, id, "INSERT INTO item (name) VALUES (?)", "빈 값")

	sel := s.sql(key, id, "SELECT id, name, price, w, raw, made, CAST(n AS CHAR), n IS NULL FROM item ORDER BY id")
	want(t, sel.status, 200, "select")
	row := sel.rows()[0]
	want(t, row[0], any(float64(1)), "integer comes back as a number")
	want(t, row[1], any("사과"), "text")
	want(t, row[2], any("1200.50"), "decimal keeps its digits as text")
	want(t, row[3], any(0.25), "double")
	back, _ := base64.StdEncoding.DecodeString(row[4].(M)["$blob"].(string))
	want(t, string(back), string(data), "blob")
	want(t, row[5], any("2026-12-08 10:00:00"), "datetime")
	want(t, row[6], any("9007199254740993"), "integer above 2^53 stored exactly")
	want(t, sel.rows()[1][2], any(nil), "null")
	want(t, sel.json["truncated"], any(false), "truncated")

	want(t, s.sql(key, id, "SELECT ?", 1, 2).status, 400, "wrong parameter count")
	want(t, s.sql(key, id, "SELEC 1").errCode(), "sql_error", "syntax error")

	listed := s.call("GET", "/v1/databases", key, nil)
	first := listed.json["databases"].([]any)[0].(M)
	want(t, first["engine"], any("mariadb"), "listed engine")
	want(t, listed.json["engines"].([]any)[0], any("mariadb"), "default engine listed first")
	if strings.Contains(string(listed.body), "Secret") || strings.Contains(string(made.body), "Secret") {
		t.Fatal("the database account's password leaked into a response")
	}
	rep := s.call("GET", "/v1/databases/"+id+"/replication", key, nil)
	want(t, rep.status, 200, "replication status")
	want(t, len(rep.json["copies"].([]any)), 0, "no copies yet")

	want(t, count(t, admin, "SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?", "t_"+id), 1, "schema exists")
	want(t, s.call("DELETE", "/v1/databases/"+id, key, nil).status, 204, "delete")
	want(t, s.sql(key, id, "SELECT 1").status, 404, "query after delete")
	want(t, count(t, admin, "SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?", "t_"+id), 0, "schema dropped")
	want(t, count(t, admin, "SELECT COUNT(*) FROM mysql.user WHERE User = ?", "u_"+id), 0, "account dropped")
}

func TestMariaEnginesSideBySide(t *testing.T) {
	s, _ := startMaria(t, nil)
	key := s.signup("kim")
	lite := s.call("POST", "/v1/databases", key, M{"name": "lite", "engine": "sqlite"})
	want(t, lite.status, 201, "create sqlite")
	want(t, lite.json["engine"], any("sqlite"), "engine")
	maria := s.newDB(key, "maria")
	s.dropLater(key, maria)
	want(t, s.call("POST", "/v1/databases", key, M{"name": "x", "engine": "oracle"}).errCode(), "bad_engine", "unknown engine")
	// 같은 문장이 엔진에 따라 다르게 답한다
	want(t, s.sql(key, lite.json["id"].(string), "SELECT sqlite_version()").status, 200, "sqlite function on sqlite")
	if r := s.sql(key, maria, "SELECT sqlite_version()"); r.status != 400 && r.status != 403 {
		t.Fatalf("sqlite function on mariadb: %d %s", r.status, r.body)
	}
	want(t, s.sql(key, maria, "SELECT VERSION()").status, 200, "mariadb function on mariadb")

	only := start(t, nil)
	k := only.signup("lee")
	made := only.call("POST", "/v1/databases", k, M{"name": "a"})
	want(t, made.json["engine"], any("sqlite"), "without MariaDB the default is SQLite")
	want(t, only.call("POST", "/v1/databases", k, M{"name": "b", "engine": "mariadb"}).errCode(), "bad_engine", "mariadb not configured")
}

func TestMariaTenantsAreIsolated(t *testing.T) {
	s, _ := startMaria(t, nil)
	a, b := s.signup("kim"), s.signup("lee")
	da, db := s.newDB(a, "mine"), s.newDB(b, "theirs")
	s.dropLater(a, da)
	s.dropLater(b, db)
	s.sql(b, db, "CREATE TABLE secret (v TEXT)")
	s.sql(b, db, "INSERT INTO secret VALUES ('x')")

	want(t, s.sql(a, db, "SELECT 1").status, 404, "another account's database id")
	for _, q := range []string{
		"SELECT * FROM `t_" + db + "`.secret",
		"SELECT User FROM mysql.user",
		"CREATE DATABASE other",
		"CREATE USER 'x'@'%'",
		"SET GLOBAL max_connections = 1",
		"SELECT 1 INTO OUTFILE '/tmp/cloudinfra-test-out'",
		"USE mysql",
	} {
		r := s.sql(a, da, q)
		if r.status != 403 && r.status != 400 {
			t.Fatalf("%s: %d %s", q, r.status, r.body)
		}
	}
	want(t, s.sql(a, da, "SELECT LOAD_FILE('/etc/passwd')").rows()[0][0], any(nil), "reading a server file")
	seen := s.sql(a, da, "SELECT SCHEMA_NAME FROM information_schema.SCHEMATA WHERE SCHEMA_NAME LIKE 't\\_%'").rows()
	want(t, len(seen), 1, "only its own schema is visible")
	procs := s.sql(a, da, "SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE USER <> CONCAT('u_', ?)", da)
	want(t, procs.rows()[0][0], any(float64(0)), "other sessions are not visible")
}

func TestMariaBatchIsAtomic(t *testing.T) {
	s, _ := startMaria(t, nil)
	key := s.signup("kim")
	id := s.newDB(key, "bank")
	s.dropLater(key, id)
	s.sql(key, id, "CREATE TABLE acct (id INT PRIMARY KEY, bal INT NOT NULL)")
	s.sql(key, id, "INSERT INTO acct VALUES (1, 100), (2, 0)")
	ok := s.call("POST", "/v1/databases/"+id+"/batch", key, M{"statements": []M{
		{"sql": "UPDATE acct SET bal = bal - 30 WHERE id = 1"},
		{"sql": "UPDATE acct SET bal = bal + 30 WHERE id = 2"},
	}})
	want(t, ok.status, 200, "batch")
	bad := s.call("POST", "/v1/databases/"+id+"/batch", key, M{"statements": []M{
		{"sql": "UPDATE acct SET bal = bal - 30 WHERE id = 1"},
		{"sql": "INSERT INTO acct VALUES (2, NULL)"},
	}})
	want(t, bad.status, 400, "failing batch")
	want(t, bad.json["error"].(M)["statement"], any(float64(1)), "which statement failed")
	want(t, s.scalar(key, id, "SELECT bal FROM acct WHERE id = 1"), 70, "first statement rolled back")
}

func TestMariaLongQueryIsCutOff(t *testing.T) {
	s, admin := startMaria(t, func(o *Options) { o.Limits.QueryTimeout = time.Second })
	key := s.signup("kim")
	id := s.newDB(key, "slow")
	s.dropLater(key, id)
	began := time.Now()
	r := s.sql(key, id, "SELECT SLEEP(20)")
	want(t, r.errCode(), "query_timeout", "long query")
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("took %v", took)
	}
	// 서버 쪽에서도 끊겼는지 본다. 클라이언트만 닫으면 질의는 계속 돈다.
	deadline := time.Now().Add(3 * time.Second)
	for count(t, admin, "SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE USER = ?", "u_"+id) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("the query kept running on the server")
		}
		time.Sleep(100 * time.Millisecond)
	}
	want(t, s.sql(key, id, "SELECT 1").status, 200, "next query")

	rows := s.sql(key, id, "SELECT seq FROM seq_1_to_100000")
	want(t, rows.json["truncated"], any(true), "row limit")
	want(t, len(rows.rows()), config.DefaultLimits().QueryRows, "rows returned")
}

func TestMariaSizeLimit(t *testing.T) {
	if os.Getenv("TEST_MARIADB_DATADIR") == "" {
		t.Skip("TEST_MARIADB_DATADIR이 없어 건너뜁니다")
	}
	s, _ := startMaria(t, func(o *Options) { o.Limits.DatabaseBytes = 4 * config.MB })
	key := s.signup("kim")
	id := s.newDB(key, "big")
	s.dropLater(key, id)
	s.sql(key, id, "CREATE TABLE junk (id INT AUTO_INCREMENT PRIMARY KEY, body MEDIUMBLOB)")
	full := false
	for range 40 {
		r := s.sql(key, id, "INSERT INTO junk (body) VALUES (REPEAT('x', 1024 * 512))")
		if r.status == 413 {
			want(t, r.errCode(), "database_full", "over the limit")
			full = true
			break
		}
		want(t, r.status, 200, "insert")
	}
	if !full {
		t.Fatal("writes were never refused")
	}
	want(t, s.sql(key, id, "CREATE TABLE more (x INT)").errCode(), "database_full", "create while full")
	want(t, s.sql(key, id, "SELECT COUNT(*) FROM junk").status, 200, "reads still work")
	want(t, s.sql(key, id, "DELETE FROM junk").status, 200, "delete while full")
	want(t, s.sql(key, id, "INSERT INTO junk (body) VALUES ('small')").status, 200, "writes come back after freeing space")
}
