package server

import (
	"strings"
	"testing"
)

func TestSignupNeedsInviteAndReturnsWorkingKey(t *testing.T) {
	s := start(t, nil)
	bad := s.call("POST", "/v1/accounts", "", M{"name": "kim", "password": "password-1234", "invite": "wrong"})
	want(t, bad.status, 403, "wrong invite")
	want(t, bad.errCode(), "invite_required", "wrong invite code")

	ok := s.call("POST", "/v1/accounts", "", M{"name": "kim", "password": "password-1234", "invite": invite})
	want(t, ok.status, 201, "signup")
	key := ok.json["key"].(string)
	if !strings.HasPrefix(key, "ci_") {
		t.Fatalf("key %q", key)
	}
	me := s.call("GET", "/v1/account", key, nil)
	want(t, me.json["name"], any("kim"), "account name")

	dup := s.call("POST", "/v1/accounts", "", M{"name": "KIM", "password": "password-1234", "invite": invite})
	want(t, dup.status, 409, "duplicate name in another case")
	short := s.call("POST", "/v1/accounts", "", M{"name": "lee", "password": "short", "invite": invite})
	want(t, short.errCode(), "bad_password", "short password")
}

func TestNoInviteCodeMeansNoSignups(t *testing.T) {
	s := start(t, func(o *Options) { o.InviteCode = "" })
	r := s.call("POST", "/v1/accounts", "", M{"name": "kim", "password": "password-1234", "invite": ""})
	want(t, r.status, 403, "signup without server invite code")
}

func TestRequestsWithoutValidKeyAreRefused(t *testing.T) {
	s := start(t, nil)
	want(t, s.call("GET", "/v1/databases", "", nil).status, 401, "no key")
	want(t, s.call("GET", "/v1/databases", "ci_nope", nil).status, 401, "wrong key")
	want(t, s.call("GET", "/v1/health", "", nil).status, 200, "health")
}

func TestKeysIssuedListedAndRevoked(t *testing.T) {
	s := start(t, nil)
	key := s.signup("kim")
	wrong := s.call("POST", "/v1/keys", "", M{"name": "kim", "password": "nope-nope-nope"})
	want(t, wrong.status, 401, "wrong password")
	nobody := s.call("POST", "/v1/keys", "", M{"name": "ghost", "password": "nope-nope-nope"})
	want(t, nobody.status, 401, "unknown account")
	want(t, nobody.errCode(), "bad_credentials", "unknown account gets the same answer")

	made := s.call("POST", "/v1/keys", "", M{"name": "kim", "password": "password-1234", "label": "laptop"})
	want(t, made.status, 201, "issue key")
	newKey, newID := made.json["key"].(string), made.json["id"].(string)
	list := s.call("GET", "/v1/keys", newKey, nil)
	keys := list.json["keys"].([]any)
	want(t, len(keys), 2, "key count")
	want(t, keys[0].(M)["label"], any("default"), "first label")
	want(t, keys[1].(M)["label"], any("laptop"), "second label")
	if strings.Contains(string(list.body), newKey) {
		t.Fatal("the listing must not show key material")
	}

	want(t, s.call("DELETE", "/v1/keys/"+newID, key, nil).status, 204, "revoke")
	want(t, s.call("GET", "/v1/account", newKey, nil).status, 401, "revoked key")
}

func TestCannotRevokeAnotherAccountsKey(t *testing.T) {
	s := start(t, nil)
	a, b := s.signup("kim"), s.signup("lee")
	bKeys := s.call("GET", "/v1/keys", b, nil).json["keys"].([]any)
	r := s.call("DELETE", "/v1/keys/"+bKeys[0].(M)["id"].(string), a, nil)
	want(t, r.status, 404, "revoke someone else's key")
	want(t, s.call("GET", "/v1/account", b, nil).status, 200, "victim key still works")
}

func TestRateLimitIsPerAccount(t *testing.T) {
	s := start(t, func(o *Options) { o.Limits.RequestsPerMinute = 3 })
	a, b := s.signup("kim"), s.signup("lee")
	for range 3 {
		want(t, s.call("GET", "/v1/account", a, nil).status, 200, "within limit")
	}
	over := s.call("GET", "/v1/account", a, nil)
	want(t, over.status, 429, "over limit")
	if over.header.Get("Retry-After") == "" {
		t.Fatal("missing Retry-After")
	}
	want(t, s.call("GET", "/v1/account", b, nil).status, 200, "other account unaffected")
}

func TestUsageRecordsRequests(t *testing.T) {
	s := start(t, nil)
	key := s.signup("kim")
	s.call("GET", "/v1/account", key, nil)
	s.call("GET", "/v1/account", key, nil)
	u := s.call("GET", "/v1/usage", key, nil)
	want(t, u.status, 200, "usage")
	daily := u.json["daily"].([]any)
	if daily[0].(M)["requests"].(float64) < 2 {
		t.Fatalf("requests not counted: %s", u.body)
	}
	want(t, u.json["databases"].(M)["count"], any(float64(0)), "database count")
}
