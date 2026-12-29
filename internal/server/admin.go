package server

import (
	"github.com/jeongSeungha/cloudinfra/internal/apierr"
	"github.com/jeongSeungha/cloudinfra/internal/config"
	"github.com/jeongSeungha/cloudinfra/internal/control"
	"github.com/jeongSeungha/cloudinfra/internal/secrets"
)

// admin은 운영자만 부르는 길이다: 서비스의 상태, 모든 데이터베이스, 계정 목록, 정지, 한도, 비밀번호 재설정, 막은 주소.
//
// 운영자는 `cloudinfra operator`로 만든 계정이고 그 이름이 ADMIN_NAMES에 있어야 한다 (operator.go).
// 로그인 세션으로만 부른다. 운영자 계정에는 API 키가 없다.
func (a *App) admin(q *request, is func(string, int) bool, notFound error) error {
	if !a.isAdmin(q.account) {
		return notFound // 관리자가 아닌 쪽에는 이 길이 있다는 것도 알리지 않는다
	}
	if !q.key.Session {
		return apierr.New(403, "session_required", "관리자 기능은 웹 화면에 로그인해서만 쓸 수 있습니다.")
	}
	p := q.parts
	switch {
	case len(p) == 3 && p[2] == "status" && is("GET", 3):
		return a.adminStatus(q)
	case len(p) == 3 && p[2] == "databases" && is("GET", 3):
		return a.adminDatabases(q)
	case len(p) == 3 && p[2] == "security" && is("GET", 3):
		return a.adminSecurity(q)
	case len(p) == 3 && p[2] == "blocks" && is("POST", 3):
		return a.adminBlock(q)
	case len(p) == 3 && p[2] == "blocks" && is("DELETE", 3):
		return a.adminUnblock(q)
	}
	if len(p) < 3 || p[2] != "accounts" {
		return notFound
	}
	if is("GET", 3) {
		return a.adminAccounts(q)
	}
	if len(p) != 5 {
		return notFound
	}
	target, err := a.store.AccountByID(p[3])
	if err != nil {
		return err
	}
	if target == nil {
		return apierr.New(404, "not_found", "계정이 없습니다.")
	}
	switch {
	case is("POST", 5) && p[4] == "suspend":
		var body struct{ Suspended bool }
		if err := a.readJSON(q, &body); err != nil {
			return err
		}
		if body.Suspended && target.Operator {
			return apierr.New(400, "is_admin", "운영자 계정은 정지할 수 없습니다. 쓰지 못하게 하려면 ADMIN_NAMES에서 이름을 뺍니다.")
		}
		if _, err := a.store.ChangeAccount(target.ID, func(t *control.Account) { t.Suspended = body.Suspended }); err != nil {
			return err
		}
		if body.Suspended {
			// 정지는 다음 요청부터 모든 노드에서 적용된다. 로그인 세션도 함께 끝낸다. API 키와 데이터는 그대로 둔다.
			if err := a.store.DeleteSessions(target.ID); err != nil {
				return err
			}
		}
	case is("PUT", 5) && p[4] == "limits" && target.Operator:
		return apierr.New(400, "is_admin", "운영자 계정에는 한도가 없습니다.")
	case is("PUT", 5) && p[4] == "limits":
		var body struct {
			Databases         int   `json:"databases"`
			DatabaseBytes     int64 `json:"database_bytes"`
			StorageBytes      int64 `json:"storage_bytes"`
			RequestsPerMinute int   `json:"requests_per_minute"`
		}
		if err := a.readJSON(q, &body); err != nil {
			return err
		}
		o := config.Overrides{Databases: body.Databases, DatabaseBytes: body.DatabaseBytes, StorageBytes: body.StorageBytes, RequestsPerMinute: body.RequestsPerMinute}
		const maxDatabases, maxBytes, maxPerMinute = 1000, int64(1) << 40, 100_000
		if o.Databases < 0 || o.Databases > maxDatabases || o.DatabaseBytes < 0 || o.DatabaseBytes > maxBytes ||
			o.StorageBytes < 0 || o.StorageBytes > maxBytes || o.RequestsPerMinute < 0 || o.RequestsPerMinute > maxPerMinute {
			return apierr.New(400, "bad_limits", "한도는 0(기본값) 이상이어야 하고 너무 크면 안 됩니다.")
		}
		if _, err := a.store.ChangeAccount(target.ID, func(t *control.Account) {
			if o == (config.Overrides{}) {
				t.Limits = nil
			} else {
				t.Limits = &o
			}
		}); err != nil {
			return err
		}
	case is("POST", 5) && p[4] == "password":
		var body struct {
			NewPassword string `json:"new_password"`
		}
		if err := a.readJSON(q, &body); err != nil {
			return err
		}
		if len(body.NewPassword) < 8 || len(body.NewPassword) > 200 {
			return apierr.New(400, "bad_password", "비밀번호는 8자 이상이어야 합니다.")
		}
		if err := a.store.SetPassword(target.ID, secrets.HashPassword(body.NewPassword)); err != nil {
			return err
		}
		if err := a.store.DeleteSessions(target.ID); err != nil {
			return err
		}
	default:
		return notFound
	}
	q.w.WriteHeader(204)
	return nil
}

// adminAccounts는 모든 계정과 각 계정이 쓰는 양을 돌려준다.
// DB의 크기는 여러 노드에 물어야 해서 넣지 않았다. 개수만 준다.
func (a *App) adminAccounts(q *request) error {
	accounts, err := a.store.ListAccounts()
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(accounts))
	for _, t := range accounts {
		dbs, err := a.store.CountDatabases(t.ID)
		if err != nil {
			return err
		}
		keys, err := a.store.CountKeys(t.ID)
		if err != nil {
			return err
		}
		stored, err := a.store.StorageBytes(t.ID)
		if err != nil {
			return err
		}
		days, err := a.store.ListUsage(t.ID, 30)
		if err != nil {
			return err
		}
		var requests, lastDay = int64(0), ""
		for _, d := range days {
			requests += d.Requests
			if d.Requests > 0 && d.Day > lastDay {
				lastDay = d.Day
			}
		}
		l := a.limitsFor(&t)
		own := config.Overrides{}
		if t.Limits != nil {
			own = *t.Limits
		}
		out = append(out, map[string]any{
			"id": t.ID, "name": t.Name, "created_at": t.CreatedAt, "suspended": t.Suspended, "admin": t.Operator, "admin_active": a.isAdmin(&t),
			"databases": dbs, "keys": keys, "storage_bytes": stored, "requests_30d": requests, "last_active_day": lastDay,
			"limits":     map[string]any{"databases": l.DatabasesPerAccount, "database_bytes": l.DatabaseBytes, "storage_bytes": l.StorageBytes, "requests_per_minute": l.RequestsPerMinute},
			"own_limits": map[string]any{"databases": own.Databases, "database_bytes": own.DatabaseBytes, "storage_bytes": own.StorageBytes, "requests_per_minute": own.RequestsPerMinute},
		})
	}
	writeJSON(q.w, 200, map[string]any{"accounts": out})
	return nil
}
