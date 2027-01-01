package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 운영자 계정은 가입이 아니라 이 기기에서 온 명령으로만 만든다.
func TestOperatorAccountIsMadeOnlyFromThisMachine(t *testing.T) {
	s := start(t, nil)
	s.one.opt.Admins = "OpsAdmin"
	body := M{"name": "OpsAdmin", "password": "operator-1234"}

	// 값이 없거나 틀리면 없는 주소처럼 보인다. 앞단을 거쳐 온 요청은 값이 맞아도 받지 않는다
	want(t, s.call("POST", LocalOperatorPath, "", body).status, 404, "no token")
	want(t, s.call("POST", LocalOperatorPath, "", body, LocalTokenHeader, "wrong").status, 404, "wrong token")
	want(t, s.call("POST", LocalOperatorPath, "", body, LocalTokenHeader, s.one.localToken, "X-Forwarded-For", "203.0.113.7").status, 404, "through the proxy")
	want(t, s.call("GET", LocalOperatorPath, "", nil, LocalTokenHeader, s.one.localToken).status, 404, "GET")
	want(t, s.login("OpsAdmin", "operator-1234").status, 401, "nothing was made")

	// 서버가 DATA_DIR에 적어 둔 값이 그 값이고, 본인만 읽는다
	raw, err := os.ReadFile(filepath.Join(s.dataDir, LocalTokenFile))
	if err != nil || strings.TrimSpace(string(raw)) != s.one.localToken {
		t.Fatalf("token file: %q %v", raw, err)
	}
	if info, _ := os.Stat(filepath.Join(s.dataDir, LocalTokenFile)); info.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode %v", info.Mode().Perm())
	}

	want(t, s.local(M{"name": "Someone", "password": "operator-1234"}).errCode(), "not_operator_name", "a name outside ADMIN_NAMES")
	want(t, s.local(M{"name": "opsadmin", "password": "operator-1234"}).errCode(), "not_operator_name", "the name in another case")
	want(t, s.local(M{"name": "OpsAdmin", "password": "short"}).errCode(), "bad_password", "short password")
	r := s.local(body)
	want(t, r.status, 201, "made")
	want(t, r.json["created"], any(true), "made")
}

// 운영자의 이름은 대소문자를 가린다. 고객의 아이디는 가리지 않는다.
func TestOperatorNameIsCaseSensitive(t *testing.T) {
	s := start(t, nil)
	s.signup("Kim")
	s.operator("OpsAdmin")

	want(t, s.login("OpsAdmin", "operator-1234").status, 201, "the exact name")
	for _, name := range []string{"opsadmin", "OPSADMIN", "Opsadmin"} {
		r := s.login(name, "operator-1234")
		want(t, r.status, 401, "login as "+name)
		want(t, r.errCode(), "bad_credentials", "login as "+name+" looks like any wrong login")
	}
	want(t, s.login("kim", "password-1234").status, 201, "a customer logs in in any case")
}

// 운영자 계정은 서비스를 관리하기만 한다. 고객의 기능은 쓰지 못하고, 고객은 운영자의 기능을 쓰지 못한다.
func TestOperatorOnlyManages(t *testing.T) {
	s := start(t, nil)
	kim := s.signup("kim")
	db := s.newDB(kim, "shop")
	op := s.operator("OpsAdmin")

	want(t, s.call("GET", "/v1/account", op, nil).json["admin"], any(true), "operator")
	for _, c := range [][2]string{{"GET", "/v1/databases"}, {"POST", "/v1/databases"}, {"GET", "/v1/buckets"}, {"GET", "/v1/keys"}, {"GET", "/v1/usage"}, {"GET", "/v1/nodes"},
		{"POST", "/v1/databases/" + db + "/query"}} {
		want(t, s.call(c[0], c[1], op, M{"name": "x", "sql": "SELECT 1"}).errCode(), "operator_only", c[0]+" "+c[1])
	}
	want(t, s.call("POST", "/v1/keys", "", M{"name": "OpsAdmin", "password": "operator-1234"}).errCode(), "operator_only", "an operator has no API keys")
	want(t, s.call("POST", "/v1/keys", op, M{}).errCode(), "operator_only", "an operator has no API keys (session)")

	// 서비스의 상태
	st := s.call("GET", "/v1/admin/status", op, nil)
	want(t, st.status, 200, "status")
	want(t, st.json["service"].(M)["node"], any("n1"), "node")
	want(t, st.json["service"].(M)["signup_open"], any(true), "signup")
	counts := st.json["counts"].(M)
	want(t, counts["accounts"], any(float64(1)), "customers")
	want(t, counts["operators"], any(float64(1)), "operators")
	want(t, counts["databases"], any(float64(1)), "databases")
	want(t, len(st.json["nodes"].([]any)), 1, "nodes")
	if st.json["host"].(M)["disk_total_bytes"].(float64) <= 0 {
		t.Fatal("disk size missing")
	}
	// 모든 고객의 데이터베이스. 누구 것인지 나온다
	all := s.call("GET", "/v1/admin/databases", op, nil)
	want(t, all.status, 200, "all databases")
	list := all.json["databases"].([]any)
	want(t, len(list), 1, "all databases")
	want(t, list[0].(M)["account"], any("kim"), "owner")
	want(t, list[0].(M)["id"], any(db), "id")

	// 고객에게는 이 길이 없는 것처럼 보인다
	want(t, s.call("GET", "/v1/admin/status", kim, nil).status, 404, "customer key")
	want(t, s.call("GET", "/v1/admin/databases", s.login("kim", "password-1234").json["token"].(string), nil).status, 404, "customer session")

	// 운영자 계정에는 한도가 없다
	id := adminAccountID(t, s, op, "OpsAdmin")
	want(t, s.call("PUT", "/v1/admin/accounts/"+id+"/limits", op, M{"databases": 1}).errCode(), "is_admin", "limits for an operator")
}

// 같은 명령을 다시 부르면 비밀번호를 다시 정한다. 고객이 쓰는 아이디는 운영자로 만들 수 없다.
func TestOperatorCommandResetsThePassword(t *testing.T) {
	s := start(t, nil)
	s.signup("kim")
	old := s.operator("OpsAdmin")

	r := s.local(M{"name": "OpsAdmin", "password": "another-5678"})
	want(t, r.status, 200, "again")
	want(t, r.json["created"], any(false), "again")
	want(t, s.call("GET", "/v1/account", old, nil).status, 401, "old session ended")
	want(t, s.login("OpsAdmin", "operator-1234").status, 401, "old password")
	op := s.login("OpsAdmin", "another-5678").json["token"].(string)
	want(t, s.call("GET", "/v1/admin/status", op, nil).status, 200, "new password")

	s.one.opt.Admins = "OpsAdmin, Kim"
	want(t, s.local(M{"name": "Kim", "password": "operator-1234"}).errCode(), "exists", "a customer's name")

	// ADMIN_NAMES에서 빼면 그 운영자 계정은 쓸 수 없다
	s.one.opt.Admins = "Kim"
	want(t, s.call("GET", "/v1/admin/status", op, nil).errCode(), "operator_disabled", "session after removal")
	want(t, s.login("OpsAdmin", "another-5678").status, 401, "login after removal")
}

// 운영자 화면의 복제 상태. 주 노드는 따라가는 쪽이 아니므로 복제본이 따라왔는지로 정한다.
func TestOperatorSeesReplicationState(t *testing.T) {
	tune := managed(t)
	a, b := startPair(t, func(o *Options, _ *PairOptions) { tune(o); o.Admins = "OpsAdmin" })
	b.waitHealthy()
	a.one = a.pair.app.Load()
	want(t, a.local(M{"name": "OpsAdmin", "password": "operator-1234"}).status, 201, "operator")
	op := a.login("OpsAdmin", "operator-1234").json["token"].(string)
	healthy := func(n *pnode) any {
		m, _ := n.call("GET", "/v1/admin/status", op, nil).json["mariadb"].(M)
		return m["healthy"]
	}

	eventually(t, 20*time.Second, "the primary is healthy while the standby follows", func() bool { return healthy(a) == true })
	eventually(t, 20*time.Second, "the standby is healthy", func() bool { return healthy(b) == true })
	b.stop()
	eventually(t, 20*time.Second, "the primary is not healthy without the standby", func() bool { return healthy(a) == false })
	b.restart()
	eventually(t, 60*time.Second, "the primary is healthy again", func() bool { return healthy(a) == true })
}
