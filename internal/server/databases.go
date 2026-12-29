package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"

	"github.com/jeongSeungha/cloudinfra/internal/apierr"
	"github.com/jeongSeungha/cloudinfra/internal/database"
)

func (a *App) databases(ctx context.Context, q *request, is func(string, int) bool, notFound error) error {
	p, acct := q.parts, q.account.ID
	if is("GET", 4) && p[3] == "connection" {
		// 접속 정보는 합의 저장소의 기록만 보면 되므로 넘기지 않는다. 받은 노드의 주소를 알려 준다.
		return a.connection(q, p[2])
	}
	if len(p) >= 3 {
		// DB는 한 노드에만 있다. 다른 노드에 있으면 그 노드로 넘긴다.
		d, err := a.store.GetDatabase(p[2], acct)
		if err != nil {
			return err
		}
		if d != nil && a.dbs.ManagedMaria(d) {
			// 서비스 전용 MariaDB의 DB는 모두 MariaDB의 주 노드가 받는다. 주 노드가 죽으면 복제본이 스스로 이어받는다.
			primary := a.dbs.MariaPrimary()
			if primary == "" {
				return apierr.New(503, "node_unavailable", "MariaDB의 주 노드가 아직 정해지지 않았습니다. 잠시 후 다시 시도하세요.").WithHeader("Retry-After", "2")
			}
			if primary != a.node.Name() {
				return a.forward(q, primary)
			}
			d = nil // 아래의 SQLite용 넘기기를 건너뛴다
		}
		if d != nil && database.EngineOf(d) == database.SQLite {
			// SQLite 엔진의 DB도 모두 주 노드가 받는다. 주 노드가 죽으면 다른 노드가 스스로 주 노드가 되어 DB를 가져온다.
			primary := a.repl.Primary()
			if primary == "" {
				return apierr.New(503, "node_unavailable", "주 노드가 아직 정해지지 않았습니다. 잠시 후 다시 시도하세요.").WithHeader("Retry-After", "2")
			}
			if primary != a.node.Name() {
				return a.forward(q, primary)
			}
			if d.Node != a.node.Name() {
				// 이 노드가 주 노드인데 DB가 아직 다른 노드에 있다. 가져온 뒤에 처리한다.
				if err := a.repl.TakeOver(ctx, d); err != nil {
					log.Printf("takeover of %s from %s: %v", d.ID, d.Node, err)
					return apierr.New(503, "node_unavailable", "이 데이터베이스를 주 노드로 옮기는 중입니다. 잠시 후 다시 시도하세요.").WithHeader("Retry-After", "2")
				}
			}
			d = nil
		}
		if d != nil && d.Node != a.node.Name() {
			// MARIADB_DSN으로 붙인 MariaDB의 DB는 만든 노드에만 있다
			return a.forward(q, d.Node)
		}
	}
	switch {
	case is("GET", 2):
		list, err := a.databaseList(q)
		if err != nil {
			return err
		}
		writeJSON(q.w, 200, map[string]any{"databases": list, "engines": a.dbs.Engines()})
	case is("POST", 2):
		// User와 Password는 MariaDB 클라이언트로 직접 붙을 계정이다 (선택). 사용자가 정한다.
		var body struct {
			Name     string `json:"name"`
			Engine   string `json:"engine,omitempty"`
			User     string `json:"user,omitempty"`
			Password string `json:"password,omitempty"`
		}
		if err := a.readJSON(q, &body); err != nil {
			return err
		}
		if (body.User != "" || body.Password != "") && a.relay == nil {
			return errNoRelay
		}
		// DB는 주 노드에서 만든다 (서비스 전용 MariaDB의 DB는 MariaDB의 주 노드, SQLite 엔진의 DB는 주 노드)
		engine := body.Engine
		if engine == "" {
			engine = a.dbs.Engines()[0]
		}
		primary := ""
		switch {
		case engine == database.MariaDB && a.dbs.Maria() != nil && a.dbs.Maria().Managed():
			primary = a.dbs.MariaPrimary()
		case engine == database.SQLite:
			if primary = a.repl.Primary(); primary == "" {
				return apierr.New(503, "node_unavailable", "주 노드가 아직 정해지지 않았습니다. 잠시 후 다시 시도하세요.").WithHeader("Retry-After", "2")
			}
		}
		if primary != "" && primary != a.node.Name() {
			raw, _ := json.Marshal(body)
			q.r.Body, q.r.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
			return a.forward(q, primary)
		}
		info, err := a.dbs.Create(acct, body.Name, body.Engine, body.User, body.Password)
		if err != nil {
			return err
		}
		writeJSON(q.w, 201, info)
	case is("DELETE", 3):
		if err := a.dbs.Delete(acct, p[2]); err != nil {
			return err
		}
		q.w.WriteHeader(204)
	case is("POST", 4) && p[3] == "query":
		var st database.Statement
		if err := a.readJSON(q, &st); err != nil {
			return err
		}
		res, err := a.dbs.Query(ctx, acct, p[2], st)
		if err != nil {
			return err
		}
		writeJSON(q.w, 200, res)
	case is("PUT", 4) && p[3] == "connection":
		// 직접 접속 계정의 이름과 비밀번호를 정한다. user를 비우면 지금 이름을 두고 비밀번호만 바꾼다.
		if a.relay == nil {
			return errNoRelay
		}
		var body struct{ User, Password string }
		if err := a.readJSON(q, &body); err != nil {
			return err
		}
		login, err := a.dbs.SetLogin(ctx, acct, p[2], body.User, body.Password)
		if err != nil {
			return err
		}
		writeJSON(q.w, 200, a.connectionInfo(q, login))
	case is("DELETE", 4) && p[3] == "connection":
		if a.relay == nil {
			return errNoRelay
		}
		if err := a.dbs.DropLogin(ctx, acct, p[2]); err != nil {
			return err
		}
		q.w.WriteHeader(204)
	case (is("GET", 4) || is("POST", 4)) && p[3] == "replication":
		// GET은 복제본을 비교만 하고, POST는 다른 복제본을 다시 맞춘 뒤 비교한다
		res, err := a.dbs.Replication(ctx, acct, p[2], q.r.Method == "POST")
		if err != nil {
			return err
		}
		writeJSON(q.w, 200, res)
	case is("POST", 4) && p[3] == "batch":
		var body struct{ Statements []database.Statement }
		if err := a.readJSON(q, &body); err != nil {
			return err
		}
		res, err := a.dbs.Batch(ctx, acct, p[2], body.Statements)
		if err != nil {
			return err
		}
		writeJSON(q.w, 200, map[string]any{"results": res})
	default:
		return notFound
	}
	return nil
}

var errNoRelay = apierr.New(400, "direct_unavailable", "이 서비스는 MariaDB 클라이언트의 직접 접속을 받지 않습니다.")

// connection은 DB에 MariaDB 클라이언트로 직접 붙을 때 쓰는 주소와 계정 이름을 돌려준다.
// 비밀번호는 사용자가 정한 것이고 서버는 해시만 갖고 있어서 돌려주지 않는다. 계정을 아직 정하지 않았으면 user가 ""다.
func (a *App) connection(q *request, dbID string) error {
	if a.relay == nil {
		return errNoRelay
	}
	login, err := a.dbs.DirectAccount(q.account.ID, dbID)
	if err != nil {
		return err
	}
	writeJSON(q.w, 200, a.connectionInfo(q, login))
	return nil
}

func (a *App) connectionInfo(q *request, login *database.DirectLogin) map[string]any {
	return map[string]any{
		"host": a.relayHost(q), "port": a.relay.Addr().(*net.TCPAddr).Port,
		"user": login.User, "database": login.Database,
		// tls가 참이면 암호화한 접속만 받는다. 클라이언트에서 TLS(SSL)를 켜야 한다.
		"tls": a.dbs.Maria().TLS(),
		// ca가 참이면 서버의 인증서는 자체 인증 기관이 서명한 것이다. GET /v1/tls/ca로 받아 접속 도구에 넣는다.
		"ca": a.opt.MariaTLSCA != "",
	}
}

// relayHost는 사용자에게 알려 줄 직접 접속의 주소다. 중계는 모든 노드에 있으므로 어느 노드의 주소여도 된다.
func (a *App) relayHost(q *request) string {
	if a.opt.MariaRelayHost != "" {
		return a.opt.MariaRelayHost
	}
	if host, _, err := net.SplitHostPort(a.opt.MariaRelayAddr); err == nil {
		if ip := net.ParseIP(host); host != "" && (ip == nil || !ip.IsUnspecified()) {
			return host
		}
	}
	// 모든 주소에서 듣고 있다. 사용자가 이 요청을 보낸 주소를 쓴다.
	if host, _, err := net.SplitHostPort(q.r.Host); err == nil {
		return host
	}
	return q.r.Host
}
