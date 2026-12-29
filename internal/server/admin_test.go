package server

import (
	"testing"
)

// adminServer는 고객 alice와 bob이 있는 서버와, 운영자 Root의 세션, 두 고객의 키를 돌려준다.
func adminServer(t *testing.T) (s *server, admin, aliceKey, bobKey string) {
	t.Helper()
	s = start(t, nil)
	aliceKey = s.signup("alice")
	bobKey = s.signup("bob")
	s.one.opt.Admins = "carol"
	admin = s.operator("Root")
	return s, admin, aliceKey, bobKey
}

func adminAccountID(t *testing.T, s *server, admin, name string) string {
	t.Helper()
	for _, a := range s.call("GET", "/v1/admin/accounts", admin, nil).json["accounts"].([]any) {
		if a.(M)["name"] == name {
			return a.(M)["id"].(string)
		}
	}
	t.Fatalf("account %s not listed", name)
	return ""
}

func TestAdminRoutesAreOnlyForAdminsWithASession(t *testing.T) {
	s, admin, aliceKey, bobKey := adminServer(t)
	bob := s.login("bob", "password-1234").json["token"].(string)

	want(t, s.call("GET", "/v1/account", admin, nil).json["admin"], any(true), "Root is the operator")
	want(t, s.call("GET", "/v1/account", bob, nil).json["admin"], any(false), "bob is not")

	r := s.call("GET", "/v1/admin/accounts", admin, nil)
	want(t, r.status, 200, "admin lists accounts")
	want(t, len(r.json["accounts"].([]any)), 3, "accounts")

	// 운영자가 아니면 길이 없는 것처럼 보인다
	want(t, s.call("GET", "/v1/admin/accounts", bob, nil).status, 404, "bob's session")
	want(t, s.call("GET", "/v1/admin/accounts", bobKey, nil).status, 404, "bob's key")
	want(t, s.call("GET", "/v1/admin/accounts", aliceKey, nil).status, 404, "alice's key")
	want(t, s.call("GET", "/v1/admin/accounts", "", nil).status, 401, "no key")
	id := adminAccountID(t, s, admin, "alice")
	want(t, s.call("POST", "/v1/admin/accounts/"+id+"/suspend", bob, M{"suspended": true}).status, 404, "bob suspends alice")

	// 운영자의 이름으로는 가입할 수 없다. 대소문자만 달라도, 그 운영자 계정이 아직 없어도 그렇다
	for _, name := range []string{"Carol", "carol", "root", "Root"} {
		r = s.call("POST", "/v1/accounts", "", M{"name": name, "password": "password-1234", "invite": invite})
		want(t, r.status, 409, "signup with the operator name "+name)
	}
}

func TestSuspendedAccountIsRefusedEverywhere(t *testing.T) {
	s, admin, _, bobKey := adminServer(t)
	bob := s.login("bob", "password-1234").json["token"].(string)
	db := s.newDB(bobKey, "shop")
	id := adminAccountID(t, s, admin, "bob")

	want(t, s.call("POST", "/v1/admin/accounts/"+id+"/suspend", admin, M{"suspended": true}).status, 204, "suspend")
	want(t, s.call("GET", "/v1/account", bobKey, nil).errCode(), "account_suspended", "key")
	want(t, s.sql(bobKey, db, "SELECT 1").status, 403, "query")
	want(t, s.call("GET", "/v1/account", bob, nil).status, 401, "session ended")
	want(t, s.login("bob", "password-1234").errCode(), "account_suspended", "login")
	want(t, s.login("bob", "wrong-password").errCode(), "bad_credentials", "wrong password does not reveal the suspension")

	// 운영자 자신과 없는 계정
	want(t, s.call("POST", "/v1/admin/accounts/"+adminAccountID(t, s, admin, "Root")+"/suspend", admin, M{"suspended": true}).errCode(), "is_admin", "suspend an operator")
	want(t, s.call("POST", "/v1/admin/accounts/nope/suspend", admin, M{"suspended": true}).status, 404, "unknown account")

	// 풀면 데이터가 그대로 있다
	want(t, s.call("POST", "/v1/admin/accounts/"+id+"/suspend", admin, M{"suspended": false}).status, 204, "resume")
	want(t, s.sql(bobKey, db, "SELECT 1").status, 200, "query after resume")
}

func TestAdminSetsLimitsForOneAccount(t *testing.T) {
	s, admin, aliceKey, bobKey := adminServer(t)
	id := adminAccountID(t, s, admin, "bob")

	r := s.call("PUT", "/v1/admin/accounts/"+id+"/limits", admin, M{"databases": 1, "storage_bytes": 100, "requests_per_minute": 1000})
	want(t, r.status, 204, "set limits")
	u := s.call("GET", "/v1/usage", bobKey, nil).json
	want(t, u["databases"].(M)["limit_count"], any(float64(1)), "bob sees his own limit")
	want(t, u["storage"].(M)["limit_bytes"], any(float64(100)), "bob's storage limit")
	want(t, u["databases"].(M)["limit_bytes_each"], any(float64(100<<20)), "untouched limit stays default")

	s.newDB(bobKey, "one")
	want(t, s.call("POST", "/v1/databases", bobKey, M{"name": "two"}).errCode(), "quota_databases", "bob's second database")
	want(t, s.call("PUT", "/v1/buckets/files", bobKey, nil).status, 201, "bucket")
	want(t, s.call("PUT", "/v1/buckets/files/objects/big", bobKey, make([]byte, 200)).errCode(), "quota_storage", "over bob's storage limit")
	want(t, s.call("PUT", "/v1/buckets/files/objects/small", bobKey, make([]byte, 50)).status, 201, "within it")

	// 다른 계정은 기본값 그대로다
	s.newDB(aliceKey, "one")
	s.newDB(aliceKey, "two")

	// 목록에 쓰는 양과 한도가 나온다
	for _, a := range s.call("GET", "/v1/admin/accounts", admin, nil).json["accounts"].([]any) {
		if a := a.(M); a["name"] == "bob" {
			want(t, a["databases"], any(float64(1)), "listed databases")
			want(t, a["storage_bytes"], any(float64(50)), "listed storage")
			want(t, a["own_limits"].(M)["databases"], any(float64(1)), "listed own limit")
			want(t, a["limits"].(M)["requests_per_minute"], any(float64(1000)), "listed effective limit")
		}
	}

	// 0으로 되돌리면 기본값이 된다. 음수는 받지 않는다
	want(t, s.call("PUT", "/v1/admin/accounts/"+id+"/limits", admin, M{"databases": -1}).errCode(), "bad_limits", "negative")
	want(t, s.call("PUT", "/v1/admin/accounts/"+id+"/limits", admin, M{}).status, 204, "back to defaults")
	want(t, s.call("POST", "/v1/databases", bobKey, M{"name": "two"}).status, 201, "second database after reset")
}

func TestAdminResetsAPassword(t *testing.T) {
	s, admin, _, bobKey := adminServer(t)
	bob := s.login("bob", "password-1234").json["token"].(string)
	id := adminAccountID(t, s, admin, "bob")

	want(t, s.call("POST", "/v1/admin/accounts/"+id+"/password", admin, M{"new_password": "short"}).errCode(), "bad_password", "short")
	want(t, s.call("POST", "/v1/admin/accounts/"+id+"/password", admin, M{"new_password": "temporary-9999"}).status, 204, "reset")
	want(t, s.call("GET", "/v1/account", bob, nil).status, 401, "old session")
	want(t, s.login("bob", "password-1234").status, 401, "old password")
	want(t, s.login("bob", "temporary-9999").status, 201, "new password")
	want(t, s.call("GET", "/v1/account", bobKey, nil).status, 200, "API key stays")
}
