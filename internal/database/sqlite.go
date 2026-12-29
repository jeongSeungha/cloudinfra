package database

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"

	"github.com/jeongSeungha/cloudinfra/internal/apierr"
	"github.com/jeongSeungha/cloudinfra/internal/control"
	"github.com/jeongSeungha/cloudinfra/internal/redundancy/replica"
	"zombiezen.com/go/sqlite"
	"zombiezen.com/go/sqlite/sqlitex"
)

const pageSize = 4096

// 읽기만 하고 다른 파일에 닿지 않는 PRAGMA만 허용한다.
var pragmaOK = map[string]bool{
	"table_info": true, "table_xinfo": true, "table_list": true, "index_list": true,
	"index_info": true, "index_xinfo": true, "foreign_key_list": true,
}

// authorizer는 사용자 SQL이 자기 DB 파일 밖으로 나가거나 한도를 바꾸는 것을 막는다.
// trusted가 켜진 동안에는 서버가 직접 실행하는 문장(BEGIN, COMMIT)이라 통과시킨다.
type authorizer struct{ trusted atomic.Bool }

func (a *authorizer) Authorize(action sqlite.Action) sqlite.AuthResult {
	if a.trusted.Load() {
		return sqlite.AuthResultOK
	}
	switch action.Type() {
	// ATTACH는 다른 사용자의 파일을 여는 길이다. VACUUM과 VACUUM INTO도 내부에서 ATTACH를 쓴다.
	case sqlite.OpAttach, sqlite.OpDetach:
		return sqlite.AuthResultDeny
	case sqlite.OpPragma:
		if pragmaOK[strings.ToLower(action.Pragma())] {
			return sqlite.AuthResultOK
		}
		return sqlite.AuthResultDeny
	// 임시 테이블은 DB 파일의 용량 한도 밖에 쌓인다.
	case sqlite.OpCreateTempIndex, sqlite.OpCreateTempTable, sqlite.OpCreateTempTrigger, sqlite.OpCreateTempView:
		return sqlite.AuthResultDeny
	// 트랜잭션의 시작과 끝은 서버가 정한다 (묶음 요청이 통째로 되거나 통째로 안 되게).
	case sqlite.OpTransaction:
		return sqlite.AuthResultDeny
	case sqlite.OpFunction:
		if strings.Contains(strings.ToLower(action.String()), "load_extension") {
			return sqlite.AuthResultDeny
		}
	}
	return sqlite.AuthResultOK
}

func (s *Service) run(ctx context.Context, d *control.Database, sts []Statement, batch bool) ([]Result, error) {
	accountID, dbID := d.AccountID, d.ID
	file := s.file(accountID, dbID)
	own, err := s.store.Overrides(accountID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, s.limits.QueryTimeout)
	defer cancel()
	timeout := func() error {
		return apierr.New(408, "query_timeout", "질의가 %dms 안에 끝나지 않아 중단했습니다.", s.limits.QueryTimeout.Milliseconds())
	}

	// 기다리는 시간도 제한 시간에 포함된다.
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return nil, timeout()
	}
	defer s.lock(dbID)()
	if ctx.Err() != nil {
		return nil, timeout()
	}

	if EngineOf(d) == MariaDB {
		if s.maria == nil {
			return nil, apierr.New(503, "engine_unavailable", "이 노드에는 MariaDB 엔진이 켜져 있지 않습니다.")
		}
		return s.maria.run(ctx, d, sts, batch, s.limits.For(own), timeout)
	}

	s.repl.Adopt(accountID, dbID) // 이어받다 만 파일이 있으면 마저 옮긴다
	conn, err := sqlite.OpenConn(file, sqlite.OpenReadWrite)
	if err != nil {
		return nil, err
	}
	closed := false
	closeConn := func() {
		if !closed {
			closed = true
			conn.SetInterrupt(nil)
			conn.Close()
		}
	}
	defer closeConn()
	// replicate는 이 요청이 바꾼 내용을 다른 노드로 보낸다. 쓰기가 없었으면 아무 일도 하지 않는다.
	// 바뀐 페이지는 연결을 닫기 전에만 읽을 수 있고, 파일은 닫은 뒤에야 온전하다.
	replicate := func() error {
		if !s.repl.Enabled() {
			return nil
		}
		tx, err := replica.ReadWAL(file + "-wal")
		closeConn()
		if err != nil {
			return err
		}
		switch err := s.repl.Ship(d, tx); {
		case errors.Is(err, replica.ErrMoved):
			return apierr.New(503, "not_replicated", "이 데이터베이스를 다른 노드가 이어받았습니다. 이 쓰기는 반영되지 않았습니다. 다시 시도하세요.").WithHeader("Retry-After", "1")
		case err != nil:
			return apierr.New(503, "not_replicated", "이 노드에는 기록했지만 다른 노드에 복제하지 못했습니다. 다른 노드가 돌아오면 복제됩니다.").WithHeader("Retry-After", "5")
		}
		return nil
	}
	// 한도는 권한 검사를 걸기 전에 정한다. 그 뒤로는 사용자가 PRAGMA로 바꿀 수 없다.
	maxPages := max(1, s.limits.For(own).DatabaseBytes/pageSize)
	setup := "PRAGMA max_page_count = " + itoa(maxPages) + "; PRAGMA temp_store = MEMORY; PRAGMA foreign_keys = ON;"
	if err := sqlitex.ExecScript(conn, setup); err != nil {
		return nil, err
	}
	conn.Limit(sqlite.LimitLength, int32(s.limits.ValueBytes))
	conn.Limit(sqlite.LimitAttached, 0)
	auth := &authorizer{}
	if err := conn.SetAuthorizer(auth); err != nil {
		return nil, err
	}
	conn.SetInterrupt(ctx.Done())

	server := func(sql string) error {
		auth.trusted.Store(true)
		defer auth.trusted.Store(false)
		return sqlitex.ExecuteTransient(conn, sql, nil)
	}
	budget := &budget{rows: s.limits.QueryRows, bytes: s.limits.QueryResultBytes}
	results := make([]Result, 0, len(sts))

	if !batch {
		r, err := runOne(conn, sts[0], budget)
		if err != nil {
			return nil, classify(err, ctx, timeout)
		}
		if err := replicate(); err != nil {
			return nil, err
		}
		return append(results, *r), nil
	}

	if err := server("BEGIN IMMEDIATE"); err != nil {
		return nil, classify(err, ctx, timeout)
	}
	for i, st := range sts {
		r, err := runOne(conn, st, budget)
		if err != nil {
			conn.SetInterrupt(nil) // 중단 신호가 걸린 채로는 되돌리기도 실패한다
			_ = server("ROLLBACK")
			e := classify(err, ctx, timeout)
			var ae *apierr.Error
			if errors.As(e, &ae) {
				ae.Statement = i
			}
			return nil, e
		}
		results = append(results, *r)
	}
	if err := server("COMMIT"); err != nil {
		conn.SetInterrupt(nil)
		_ = server("ROLLBACK")
		return nil, classify(err, ctx, timeout)
	}
	if err := replicate(); err != nil {
		return nil, err
	}
	return results, nil
}

// budget은 한 요청이 돌려줄 수 있는 행 수와 대략의 바이트 수다.
type budget struct {
	rows  int
	bytes int64
}

func runOne(conn *sqlite.Conn, st Statement, b *budget) (*Result, error) {
	stmt, _, err := conn.PrepareTransient(st.SQL)
	if err != nil {
		return nil, err
	}
	defer stmt.Finalize()

	if got, want := len(st.Params), stmt.BindParamCount(); got != want {
		return nil, apierr.New(400, "sql_error", "매개변수 개수가 맞지 않습니다: SQL에는 %d개, params에는 %d개.", want, got)
	}
	for i, p := range st.Params {
		if err := bind(stmt, i+1, p); err != nil {
			return nil, err
		}
	}

	cols := stmt.ColumnCount()
	res := &Result{Columns: make([]string, cols), Rows: [][]any{}}
	for i := range cols {
		res.Columns[i] = stmt.ColumnName(i)
	}
	truncated := false
	for {
		more, err := stmt.Step()
		if err != nil {
			return nil, err
		}
		if !more {
			break
		}
		if len(res.Rows) >= b.rows || b.bytes < 0 {
			truncated = true
			break
		}
		row := make([]any, cols)
		for i := range cols {
			switch stmt.ColumnType(i) {
			case sqlite.TypeInteger:
				row[i] = stmt.ColumnInt64(i)
				b.bytes -= 8
			case sqlite.TypeFloat:
				row[i] = stmt.ColumnFloat(i)
				b.bytes -= 8
			case sqlite.TypeText:
				v := stmt.ColumnText(i)
				row[i] = v
				b.bytes -= int64(len(v))
			case sqlite.TypeBlob:
				buf := make([]byte, stmt.ColumnLen(i))
				stmt.ColumnBytes(i, buf)
				row[i] = map[string]string{"$blob": base64.StdEncoding.EncodeToString(buf)}
				b.bytes -= int64(len(buf)) * 4 / 3
			default:
				row[i] = nil
			}
		}
		res.Rows = append(res.Rows, row)
	}
	if cols > 0 {
		res.Truncated = &truncated
	} else {
		changes, rowid := conn.Changes(), conn.LastInsertRowID()
		res.Changes, res.LastInsertRowID = &changes, &rowid
	}
	return res, nil
}

func bind(stmt *sqlite.Stmt, i int, p any) error {
	switch v := p.(type) {
	case nil:
		stmt.BindNull(i)
	case bool:
		stmt.BindBool(i, v)
	case string:
		stmt.BindText(i, v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			stmt.BindInt64(i, n)
		} else if f, err := v.Float64(); err == nil {
			stmt.BindFloat(i, f)
		} else {
			return apierr.New(400, "bad_request", "params[%d]의 숫자를 읽을 수 없습니다.", i-1)
		}
	case float64:
		stmt.BindFloat(i, v)
	case map[string]any:
		s, ok := v["$blob"].(string)
		if !ok || len(v) != 1 {
			return apierr.New(400, "bad_request", "params[%d]는 값이거나 {\"$blob\": \"<base64>\"}여야 합니다.", i-1)
		}
		data, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return apierr.New(400, "bad_request", "params[%d]의 base64를 읽을 수 없습니다.", i-1)
		}
		stmt.BindBytes(i, data)
	default:
		return apierr.New(400, "bad_request", "params[%d]는 지원하지 않는 형식입니다.", i-1)
	}
	return nil
}

func classify(err error, ctx context.Context, timeout func() error) error {
	var ae *apierr.Error
	if errors.As(err, &ae) {
		return ae
	}
	code := sqlite.ErrCode(err).ToPrimary()
	switch {
	case code == sqlite.ResultInterrupt || ctx.Err() != nil:
		return timeout()
	case code == sqlite.ResultFull:
		return apierr.New(413, "database_full", "데이터베이스 용량 한도에 도달했습니다.")
	// 확장 불러오기는 SQLite가 꺼 둔 채로 실행 단계에서 "not authorized"(일반 오류 코드)로 거절한다.
	case code == sqlite.ResultAuth || strings.Contains(err.Error(), "not authorized"):
		return apierr.New(403, "sql_not_allowed", "허용되지 않는 SQL입니다: %v", err)
	case code == sqlite.ResultNoMem || code == sqlite.ResultTooBig:
		return apierr.New(413, "query_memory", "질의가 메모리나 값 크기 한도를 넘었습니다.")
	}
	return apierr.New(400, "sql_error", "%v", err)
}
