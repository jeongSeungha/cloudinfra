package server

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

const endless = "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c) "

func TestDatabaseLifecycle(t *testing.T) {
	s := start(t, nil)
	key := s.signup("kim")
	id := s.newDB(key, "notes")
	want(t, s.sql(key, id, "CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)").status, 200, "create table")
	ins := s.sql(key, id, "INSERT INTO notes (body) VALUES (?)", "첫 메모")
	want(t, ins.json["changes"], any(float64(1)), "changes")
	want(t, ins.json["lastInsertRowid"], any(float64(1)), "rowid")
	sel := s.sql(key, id, "SELECT id, body FROM notes WHERE id = ?", 1)
	cols := sel.json["columns"].([]any)
	want(t, cols[0], any("id"), "column 0")
	want(t, cols[1], any("body"), "column 1")
	want(t, sel.rows()[0][1], any("첫 메모"), "row value")

	list := s.call("GET", "/v1/databases", key, nil).json["databases"].([]any)
	want(t, list[0].(M)["name"], any("notes"), "listed name")
	if list[0].(M)["bytes"].(float64) <= 0 {
		t.Fatal("size not reported")
	}

	want(t, s.call("DELETE", "/v1/databases/"+id, key, nil).status, 204, "delete")
	want(t, s.sql(key, id, "SELECT 1").status, 404, "query after delete")
	if left := files(filepath.Join(s.dataDir, "dbs")); len(left) != 0 {
		t.Fatalf("files left behind: %v", left)
	}
}

func TestBlobsAndBigIntegersRoundTrip(t *testing.T) {
	s := start(t, nil)
	key := s.signup("kim")
	id := s.newDB(key, "main")
	s.sql(key, id, "CREATE TABLE f (b BLOB, n INTEGER)")
	data := []byte{0, 1, 2, 255}
	r := s.sql(key, id, "INSERT INTO f VALUES (?, ?)", M{"$blob": base64.StdEncoding.EncodeToString(data)}, 9007199254740993)
	want(t, r.status, 200, "insert blob")
	got := s.sql(key, id, "SELECT b, CAST(n AS TEXT) FROM f").rows()[0]
	back, _ := base64.StdEncoding.DecodeString(got[0].(M)["$blob"].(string))
	if !bytes.Equal(back, data) {
		t.Fatalf("blob changed: %v", back)
	}
	want(t, got[1], any("9007199254740993"), "integer above 2^53 stored exactly")
	want(t, s.sql(key, id, "SELECT ?", 1, 2).status, 400, "wrong parameter count")
}

func TestAnotherAccountsDatabaseLooksAbsent(t *testing.T) {
	s := start(t, nil)
	a, b := s.signup("kim"), s.signup("lee")
	id := s.newDB(a, "main")
	s.sql(a, id, "CREATE TABLE secret (v TEXT)")
	s.sql(a, id, "INSERT INTO secret VALUES ('kim only')")
	want(t, s.sql(b, id, "SELECT * FROM secret").status, 404, "query someone else's db")
	want(t, s.call("DELETE", "/v1/databases/"+id, b, nil).status, 404, "delete someone else's db")
	want(t, len(s.call("GET", "/v1/databases", b, nil).json["databases"].([]any)), 0, "listing")
	want(t, s.sql(a, id, "SELECT * FROM secret").rows()[0][0], any("kim only"), "owner still reads")
}

func TestSQLCannotReachOtherFilesOrChangeLimits(t *testing.T) {
	s := start(t, nil)
	a, b := s.signup("kim"), s.signup("lee")
	victim := s.newDB(a, "main")
	s.sql(a, victim, "CREATE TABLE secret (v TEXT)")
	mine := s.newDB(b, "main")

	// 피해자의 실제 파일 경로를 알아도 열 수 없어야 한다
	matches, _ := filepath.Glob(filepath.Join(s.dataDir, "dbs", "*", victim+".db"))
	if len(matches) != 1 {
		t.Fatalf("victim file: %v", matches)
	}
	stolen := filepath.Join(s.dataDir, "stolen.db")
	attempts := []string{
		"ATTACH DATABASE '" + matches[0] + "' AS v",
		"ATTACH DATABASE '" + filepath.Join(s.dataDir, "consensus", "member", "snap", "db") + "' AS c",
		"VACUUM INTO '" + stolen + "'",
		"VACUUM",
		"PRAGMA max_page_count = 1000000",
		"PRAGMA writable_schema = 1",
		"PRAGMA journal_mode = DELETE",
		"PRAGMA temp_store = FILE",
		"SELECT * FROM pragma_database_list",
		"SELECT load_extension('x')",
		"CREATE TEMP TABLE t (a)",
		"BEGIN",
		"COMMIT",
	}
	for _, text := range attempts {
		r := s.sql(b, mine, text)
		if r.status != 403 || r.errCode() != "sql_not_allowed" {
			t.Errorf("%s → %d %s", text, r.status, r.body)
		}
	}
	if _, err := os.Stat(stolen); err == nil {
		t.Fatal("VACUUM INTO wrote a file")
	}
	// 허용하는 읽기 전용 PRAGMA는 된다
	s.sql(b, mine, "CREATE TABLE t (a, b)")
	info := s.sql(b, mine, "PRAGMA table_info(t)").rows()
	want(t, len(info), 2, "table_info rows")
	want(t, info[1][1], any("b"), "table_info column name")
}

func TestOnlyFirstStatementRunsAndErrorsAreReported(t *testing.T) {
	s := start(t, nil)
	key := s.signup("kim")
	id := s.newDB(key, "main")
	s.sql(key, id, "CREATE TABLE t (a)")
	s.sql(key, id, "INSERT INTO t VALUES (1); DROP TABLE t")
	want(t, s.scalar(key, id, "SELECT count(*) FROM t"), 1, "table survives a trailing DROP")
	bad := s.sql(key, id, "SELEC 1")
	want(t, bad.status, 400, "syntax error status")
	want(t, bad.errCode(), "sql_error", "syntax error code")
	want(t, s.call("POST", "/v1/databases/"+id+"/query", key, M{"sql": ""}).status, 400, "empty sql")
}

func TestBatchIsAllOrNothing(t *testing.T) {
	s := start(t, nil)
	key := s.signup("kim")
	id := s.newDB(key, "main")
	s.sql(key, id, "CREATE TABLE t (a INTEGER UNIQUE)")
	ok := s.call("POST", "/v1/databases/"+id+"/batch", key, M{"statements": []M{
		{"sql": "INSERT INTO t VALUES (?)", "params": []any{1}},
		{"sql": "INSERT INTO t VALUES (?)", "params": []any{2}},
		{"sql": "SELECT count(*) FROM t"},
	}})
	want(t, ok.status, 200, "batch")
	third := ok.json["results"].([]any)[2].(M)["rows"].([]any)[0].([]any)[0]
	want(t, third, any(float64(2)), "count inside the batch")

	bad := s.call("POST", "/v1/databases/"+id+"/batch", key, M{"statements": []M{
		{"sql": "INSERT INTO t VALUES (3)"}, {"sql": "INSERT INTO t VALUES (1)"},
	}})
	want(t, bad.status, 400, "failing batch")
	want(t, bad.json["error"].(M)["statement"], any(float64(1)), "index of the failing statement")
	want(t, s.scalar(key, id, "SELECT count(*) FROM t"), 2, "earlier statement rolled back")
}

func TestRunawayQueryIsStopped(t *testing.T) {
	s := start(t, func(o *Options) { o.Limits.QueryTimeout = 300 * time.Millisecond })
	key := s.signup("kim")
	id := s.newDB(key, "main")
	s.sql(key, id, "CREATE TABLE t (a)")
	t0 := time.Now()
	r := s.sql(key, id, endless+"SELECT count(*) FROM c")
	want(t, r.status, 408, "endless read")
	want(t, r.errCode(), "query_timeout", "endless read code")
	if d := time.Since(t0); d > 3*time.Second {
		t.Fatalf("took %v to stop", d)
	}
	// 쓰는 도중에 끊긴 질의는 되돌려진다
	want(t, s.sql(key, id, endless+"INSERT INTO t SELECT x FROM c").status, 408, "endless write")
	want(t, s.scalar(key, id, "SELECT count(*) FROM t"), 0, "interrupted write rolled back")

	bad := s.call("POST", "/v1/databases/"+id+"/batch", key, M{"statements": []M{
		{"sql": "INSERT INTO t VALUES (1)"}, {"sql": endless + "INSERT INTO t SELECT x FROM c"},
	}})
	want(t, bad.status, 408, "endless statement in a batch")
	want(t, s.scalar(key, id, "SELECT count(*) FROM t"), 0, "interrupted batch rolled back")
}

func TestDatabaseCannotGrowPastItsLimit(t *testing.T) {
	const limit = 200 * 1024
	s := start(t, func(o *Options) { o.Limits.DatabaseBytes = limit })
	key := s.signup("kim")
	id := s.newDB(key, "main")
	s.sql(key, id, "CREATE TABLE t (a)")
	r := s.sql(key, id, "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c LIMIT 5000) INSERT INTO t SELECT hex(randomblob(500)) FROM c")
	want(t, r.status, 413, "oversized insert")
	want(t, r.errCode(), "database_full", "oversized insert code")
	want(t, s.scalar(key, id, "SELECT count(*) FROM t"), 0, "nothing kept from the failed insert")
	want(t, s.sql(key, id, "INSERT INTO t VALUES (1)").status, 200, "small write still works")
	size := s.call("GET", "/v1/databases", key, nil).json["databases"].([]any)[0].(M)["bytes"].(float64)
	if size > limit+4096 {
		t.Fatalf("file grew to %v bytes", size)
	}
}

func TestResultsAreCappedAndDatabaseCountIsLimited(t *testing.T) {
	s := start(t, func(o *Options) { o.Limits.QueryRows = 10; o.Limits.DatabasesPerAccount = 2 })
	key := s.signup("kim")
	id := s.newDB(key, "one")
	r := s.sql(key, id, "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c LIMIT 50) SELECT x FROM c")
	want(t, len(r.rows()), 10, "capped rows")
	want(t, r.json["truncated"], any(true), "truncated flag")
	s.newDB(key, "two")
	third := s.call("POST", "/v1/databases", key, M{"name": "three"})
	want(t, third.status, 403, "third database")
	want(t, third.errCode(), "quota_databases", "third database code")
	want(t, s.call("POST", "/v1/databases", key, M{"name": "../x"}).status, 400, "bad name")
	want(t, s.call("POST", "/v1/databases", key, M{"name": "one"}).status, 409, "duplicate name")
}

func TestConcurrentWritesAllLand(t *testing.T) {
	s := start(t, nil)
	key := s.signup("kim")
	id := s.newDB(key, "main")
	s.sql(key, id, "CREATE TABLE t (a)")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r := s.sql(key, id, "INSERT INTO t VALUES (?)", i); r.status != 200 {
				t.Errorf("insert %d: %d %s", i, r.status, r.body)
			}
		}()
	}
	wg.Wait()
	want(t, s.scalar(key, id, "SELECT count(*) FROM t"), 20, "rows written")
}
