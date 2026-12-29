package server

import (
	"net/url"
	"strings"

	"github.com/jeongSeungha/cloudinfra/internal/apierr"
	"github.com/jeongSeungha/cloudinfra/internal/control"
	"github.com/jeongSeungha/cloudinfra/internal/version"
)

func (a *App) route(q *request) error {
	// 경로는 인코딩된 채로 나눈 뒤 조각마다 푼다. 그래야 키 안의 %2F가 경로 구분자로 바뀌지 않는다.
	for _, p := range strings.Split(q.r.URL.EscapedPath(), "/") {
		if p == "" {
			continue
		}
		s, err := url.PathUnescape(p)
		if err != nil {
			return apierr.New(400, "bad_path", "경로 인코딩이 잘못됐습니다.")
		}
		q.parts = append(q.parts, s)
	}
	p, m := q.parts, q.r.Method
	notFound := apierr.New(404, "not_found", "없는 주소이거나 허용되지 않는 메서드입니다.")
	if len(p) < 2 || p[0] != "v1" {
		return notFound
	}
	is := func(method string, n int) bool { return m == method && len(p) == n }

	// ── 인증 없이 부르는 것 ──────────────────────────────
	switch {
	case p[1] == "health" && is("GET", 2):
		out := map[string]any{"ok": true, "node": a.node.Name(), "version": version.String()}
		if a.opt.PairRole != "" {
			out["pair"] = a.opt.PairRole
		}
		writeJSON(q.w, 200, out)
		return nil
	case p[1] == "tls" && is("GET", 3) && p[2] == "ca":
		// 직접 접속의 인증서에 서명한 인증 기관의 인증서다 (자체 인증 기관일 때). 비밀이 아니다. 접속 도구에 넣어 서버를 확인한다.
		if a.opt.MariaTLSCA == "" {
			return apierr.New(404, "not_found", "이 서버에는 내려받을 인증 기관의 인증서가 없습니다.")
		}
		raw, err := caPEM(a.opt.MariaTLSCA)
		if err != nil {
			return err
		}
		q.w.Header().Set("Content-Type", "application/x-pem-file")
		q.w.Header().Set("Content-Disposition", `attachment; filename="cloudinfra-ca.pem"`)
		q.w.Header().Set("Cache-Control", "no-store")
		_, _ = q.w.Write(raw)
		return nil
	case p[1] == "accounts" && is("POST", 2):
		return a.signup(q)
	case p[1] == "keys" && is("POST", 2):
		return a.newKey(q)
	case p[1] == "sessions" && is("POST", 2):
		return a.login(q)
	}

	// ── 여기부터 API 키가 필요하다 ────────────────────────
	if err := a.authenticate(q); err != nil {
		return err
	}
	acct := q.account.ID
	ctx := q.r.Context()

	// 운영자 계정은 서비스를 관리하기만 한다. 자기 계정, 로그아웃, 관리 기능만 부를 수 있다.
	if q.account.Operator {
		if !a.isAdmin(q.account) { // 로그인한 뒤에 ADMIN_NAMES에서 빠졌다
			return apierr.New(403, "operator_disabled", "이 운영자 계정은 지금 쓸 수 없습니다.")
		}
		if p[1] != "account" && p[1] != "sessions" && p[1] != "admin" {
			return errOperatorOnly
		}
	}

	switch p[1] {
	case "account":
		if is("GET", 2) {
			writeJSON(q.w, 200, map[string]any{"name": q.account.Name, "created_at": q.account.CreatedAt, "admin": a.isAdmin(q.account)})
			return nil
		}
		if is("POST", 3) && p[2] == "password" {
			return a.changePassword(q)
		}
	case "sessions":
		// 지금 쓰고 있는 세션을 끝낸다 (로그아웃). API 키로 부르면 아무 일도 하지 않는다.
		if is("DELETE", 2) {
			if q.key.Session {
				if err := a.store.DeleteSession(acct, q.key.Hash); err != nil {
					return err
				}
			}
			q.w.WriteHeader(204)
			return nil
		}
	case "keys":
		if is("GET", 2) {
			return a.listKeys(q)
		}
		if is("DELETE", 3) {
			ok, err := a.store.DeleteKey(p[2], acct)
			if err != nil {
				return err
			}
			if !ok {
				return apierr.New(404, "not_found", "키가 없습니다.")
			}
			q.w.WriteHeader(204)
			return nil
		}
	case "admin":
		return a.admin(q, is, notFound)
	case "usage":
		if is("GET", 2) {
			return a.usage(q)
		}
	case "nodes":
		if is("GET", 2) {
			members, err := a.node.Members(ctx)
			if err != nil {
				return control.ErrUnavailable
			}
			writeJSON(q.w, 200, map[string]any{"nodes": members})
			return nil
		}
	case "databases":
		return a.databases(ctx, q, is, notFound)
	case "buckets":
		return a.buckets(q, is, notFound)
	}
	return notFound
}
