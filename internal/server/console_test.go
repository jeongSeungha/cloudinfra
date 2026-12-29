package server

import (
	"strings"
	"testing"
)

func (s *server) login(name, password string) response {
	s.t.Helper()
	return s.call("POST", "/v1/sessions", "", M{"name": name, "password": password})
}

func TestLoginGivesASessionThatWorksLikeAKey(t *testing.T) {
	s := start(t, nil)
	key := s.signup("alice")

	r := s.login("alice", "password-1234")
	want(t, r.status, 201, "login")
	token, _ := r.json["token"].(string)
	if !strings.HasPrefix(token, "cs_") {
		t.Fatalf("token = %q", token)
	}
	want(t, r.json["name"], any("alice"), "name")
	if exp, _ := r.json["expires_at"].(float64); exp <= 0 {
		t.Fatalf("expires_at = %v", r.json["expires_at"])
	}

	// 세션으로 계정 일을 할 수 있다
	want(t, s.call("GET", "/v1/account", token, nil).status, 200, "account with session")
	id := s.newDB(token, "shop")
	want(t, s.sql(token, id, "CREATE TABLE t (a)").status, 200, "query with session")

	// 세션은 키 목록에 나오지 않고, 키 개수 한도에도 들지 않는다
	keys := s.call("GET", "/v1/keys", key, nil).json["keys"].([]any)
	want(t, len(keys), 1, "keys listed")

	// 세션으로는 비밀번호를 다시 보내지 않고 새 키를 만든다. API 키만으로는 만들 수 없다
	made := s.call("POST", "/v1/keys", token, M{"label": "blog"})
	want(t, made.status, 201, "new key with session")
	want(t, s.call("GET", "/v1/account", made.json["key"].(string), nil).status, 200, "the new key works")
	want(t, s.call("POST", "/v1/keys", key, M{"label": "more"}).status, 401, "new key with only an API key")
	want(t, s.call("POST", "/v1/keys", "", M{"name": "alice", "password": "password-1234"}).status, 201, "new key with password")

	// 틀린 비밀번호, 없는 계정
	want(t, s.login("alice", "wrong-password").status, 401, "wrong password")
	want(t, s.login("nobody", "password-1234").status, 401, "unknown account")
}

func TestLogoutEndsOnlyThatSession(t *testing.T) {
	s := start(t, nil)
	key := s.signup("alice")
	a := s.login("alice", "password-1234").json["token"].(string)
	b := s.login("alice", "password-1234").json["token"].(string)

	want(t, s.call("DELETE", "/v1/sessions", a, nil).status, 204, "logout")
	want(t, s.call("GET", "/v1/account", a, nil).status, 401, "ended session")
	want(t, s.call("GET", "/v1/account", b, nil).status, 200, "other session")

	// API 키로 불러도 키는 없어지지 않는다
	want(t, s.call("DELETE", "/v1/sessions", key, nil).status, 204, "logout with key")
	want(t, s.call("GET", "/v1/account", key, nil).status, 200, "key still works")
}

func TestPasswordChangeEndsSessionsAndKeepsKeys(t *testing.T) {
	s := start(t, nil)
	key := s.signup("alice")
	a := s.login("alice", "password-1234").json["token"].(string)
	b := s.login("alice", "password-1234").json["token"].(string)

	r := s.call("POST", "/v1/account/password", a, M{"password": "wrong-password", "new_password": "new-password-99"})
	want(t, r.status, 401, "wrong current password")
	r = s.call("POST", "/v1/account/password", a, M{"password": "password-1234", "new_password": "short"})
	want(t, r.errCode(), "bad_password", "short new password")
	want(t, s.call("GET", "/v1/account", a, nil).status, 200, "session survives a refused change")

	r = s.call("POST", "/v1/account/password", a, M{"password": "password-1234", "new_password": "new-password-99"})
	want(t, r.status, 204, "change")
	want(t, s.call("GET", "/v1/account", a, nil).status, 401, "session a")
	want(t, s.call("GET", "/v1/account", b, nil).status, 401, "session b")
	want(t, s.call("GET", "/v1/account", key, nil).status, 200, "API key")

	want(t, s.login("alice", "password-1234").status, 401, "old password")
	want(t, s.login("alice", "new-password-99").status, 201, "new password")
}

func TestConsoleIsServedWithoutAKey(t *testing.T) {
	s := start(t, nil)

	r := s.call("GET", "/", "", nil)
	want(t, r.status, 200, "index")
	if !strings.Contains(string(r.body), `src="/assets/app.js"`) {
		t.Fatalf("index does not load the script: %s", r.body)
	}
	csp := r.header.Get("Content-Security-Policy")
	for _, part := range []string{"default-src 'none'", "script-src 'self'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, part) {
			t.Fatalf("CSP %q lacks %q", csp, part)
		}
	}
	if strings.Contains(csp, "unsafe") {
		t.Fatalf("CSP allows unsafe sources: %q", csp)
	}
	want(t, r.header.Get("X-Content-Type-Options"), "nosniff", "nosniff")

	js := s.call("GET", "/assets/app.js", "", nil)
	want(t, js.status, 200, "script")
	if ct := js.header.Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Fatalf("script content type = %q", ct)
	}
	want(t, s.call("GET", "/assets/app.css", "", nil).status, 200, "style")

	// 화면의 주소는 어느 것이나 같은 페이지를 받는다 (고객 화면은 맨 앞에, 운영자 화면은 /admin 아래에)
	for _, path := range []string{"/login", "/databases", "/databases/abc", "/files/my.bucket", "/keys", "/nodes", "/guide", "/account",
		"/admin", "/admin/login", "/admin/status", "/admin/accounts", "/admin/security"} {
		page := s.call("GET", path, "", nil)
		want(t, page.status, 200, path)
		if !strings.Contains(string(page.body), `src="/assets/app.js"`) {
			t.Fatalf("%s is not the console page: %s", path, page.body)
		}
		if page.header.Get("Location") != "" {
			t.Fatalf("%s redirects to %q", path, page.header.Get("Location"))
		}
		want(t, page.header.Get("Content-Security-Policy"), csp, "CSP of "+path)
	}
	want(t, s.call("GET", "/nope", "", nil).status, 404, "not a screen")
	want(t, s.call("GET", "/administrator", "", nil).status, 404, "not the admin screen")
	want(t, s.call("POST", "/admin/login", "", nil).status, 405, "POST to a screen")

	// 없는 것, 폴더, 바깥 길, 쓰기는 받지 않는다
	want(t, s.call("GET", "/assets/", "", nil).status, 404, "folder listing")
	want(t, s.call("GET", "/assets/nope.js", "", nil).status, 404, "missing file")
	want(t, s.call("GET", "/web.go", "", nil).status, 404, "outside static")
	want(t, s.call("GET", "/assets/%2e%2e/index.html", "", nil).status, 404, "dot dot")
	want(t, s.call("POST", "/", "", nil).status, 405, "POST to console")

	// API는 그대로다
	want(t, s.call("GET", "/v1/health", "", nil).status, 200, "health")
	want(t, s.call("GET", "/v1/account", "", nil).status, 401, "API without key")
	want(t, s.call("GET", "/v1/nope", "", nil).status, 401, "unknown API path without key")
}
