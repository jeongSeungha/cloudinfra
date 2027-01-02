package server

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// security는 관리자가 보는 보안 화면의 내용이다.
func (s *server) security(session string) M {
	s.t.Helper()
	r := s.call("GET", "/v1/admin/security", session, nil)
	want(s.t, r.status, 200, "security")
	return r.json
}

func hasEvent(sec M, kind, ip, detail string) bool {
	list, _ := sec["events"].([]any)
	for _, e := range list {
		m := e.(map[string]any)
		if m["kind"] == kind && m["ip"] == ip && (detail == "" || m["detail"] == detail) {
			return true
		}
	}
	return false
}

func blockOf(sec M, addr string) map[string]any {
	list, _ := sec["blocks"].([]any)
	for _, b := range list {
		if m := b.(map[string]any); m["addr"] == addr {
			return m
		}
	}
	return nil
}

// TestDirectAccessGuard는 직접 접속의 로그인 실패를 세어 주소를 막는 것, 관리자가 막고 푸는 것,
// 내부 계정이 밖에서 붙지 못하는 것을 본다.
func TestDirectAccessGuard(t *testing.T) {
	tune := withRelay(t)
	s := start(t, func(o *Options) {
		tune(o)
		o.TrustProxy, o.GuardLoopback = true, true
		o.Limits.DirectFails, o.Limits.DirectFailWindow, o.Limits.DirectBan = 3, time.Minute, time.Hour
	})
	key := s.signup("kim")
	session := s.operator("Root")
	lee := s.signup("lee")
	made := s.call("POST", "/v1/databases", key, M{"name": "shop", "user": "shop_app", "password": "right password"})
	want(t, made.status, 201, "create")
	id := made.json["id"].(string)
	info := s.call("GET", "/v1/databases/"+id+"/connection", key, nil).json
	info["password"] = "right password"
	mustExec(t, connect(t, info), "CREATE TABLE item (id INT PRIMARY KEY)")

	// 운영자만 (고객에게는 길이 없는 것처럼 보인다)
	want(t, s.call("GET", "/v1/admin/security", lee, nil).status, 404, "not for others")
	want(t, s.call("GET", "/v1/admin/security", key, nil).status, 404, "not for another customer")
	want(t, len(s.security(session)["blocks"].([]any)), 0, "nothing blocked yet")

	// 내부 계정(u_<id>)은 비밀번호를 알아도 밖에서 붙지 못한다. 이 기기 안에서 소켓으로만 붙는다.
	acct, _ := s.one.store.AccountByName("kim")
	rec, _ := s.one.store.GetDatabase(id, acct.ID)
	inner := M{"host": info["host"], "port": info["port"], "user": "u_" + id, "password": rec.Secret, "database": "t_" + id}
	if code := mysqlErr(connect(t, inner).Ping()); code != 1045 && code != 1698 {
		t.Fatalf("the internal account must not log in over the network: %d", code)
	}
	want(t, s.scalar(key, id, "SELECT COUNT(*) FROM item"), 0, "the HTTP API still uses it")
	// 예전처럼 어디서든 붙을 수 있게 만들어진 내부 계정은 서비스가 좁힌다
	admin := s.one.maria.DB()
	if _, err := admin.Exec("RENAME USER 'u_" + id + "'@'localhost' TO 'u_" + id + "'@'%'"); err != nil {
		t.Fatal(err)
	}
	until(t, "the old-style internal account is narrowed", 10*time.Second, func() bool {
		return count(t, admin, "SELECT COUNT(*) FROM mysql.user WHERE User = ? AND Host = '%'", "u_"+id) == 0 &&
			count(t, admin, "SELECT COUNT(*) FROM mysql.user WHERE User = ? AND Host = 'localhost'", "u_"+id) == 1
	})
	until(t, "the HTTP API works after narrowing", 10*time.Second, func() bool { return s.sql(key, id, "SELECT 1").status == 200 })

	// 틀린 비밀번호로 세 번 실패하면 그 주소가 막힌다
	wrong := M{"host": info["host"], "port": info["port"], "user": "shop_app", "password": "wrong password", "database": info["database"]}
	for i := 0; i < 3; i++ {
		_ = connect(t, wrong).Ping()
	}
	var sec M
	defer func() {
		if t.Failed() {
			raw, _ := os.ReadFile(filepath.Join(s.dataDir, "mariadb", "mariadbd.log"))
			t.Logf("events: %v\nlog tail: %s", s.security(session)["events"], raw[max(0, len(raw)-600):])
		}
	}()
	until(t, "the address is blocked", 10*time.Second, func() bool {
		sec = s.security(session)
		return blockOf(sec, "127.0.0.1") != nil
	})
	b := blockOf(sec, "127.0.0.1")
	want(t, b["by"], any("auto"), "blocked by the service")
	want(t, b["auto"], any(true), "marked automatic")
	if !hasEvent(sec, "direct_denied", "127.0.0.1", "shop_app") || !hasEvent(sec, "auto_block", "127.0.0.1", "") {
		t.Fatalf("the record must name the address and the login tried: %v", sec["events"])
	}
	// 막힌 주소는 맞는 비밀번호로도 붙지 못한다. 중계가 MariaDB에 잇기 전에 닫는다
	if err := connect(t, info).Ping(); err == nil {
		t.Fatal("a blocked address must not connect")
	}
	until(t, "the refusal is recorded", 5*time.Second, func() bool { return hasEvent(s.security(session), "direct_blocked", "127.0.0.1", "") })
	// 스스로 막은 것은 직접 접속만 막는다. 웹 화면과 API는 그대로다 (관리자가 들어와 풀 수 있어야 한다)
	want(t, s.call("GET", "/v1/databases", key, nil, "X-Forwarded-For", "127.0.0.1").status, 200, "HTTP is not blocked by an automatic block")

	// 관리자가 푼다
	want(t, s.call("DELETE", "/v1/admin/blocks?addr=127.0.0.1", session, nil).status, 204, "unblock")
	want(t, s.call("DELETE", "/v1/admin/blocks?addr=127.0.0.1", session, nil).status, 404, "unblock twice")
	until(t, "the address can connect again", 10*time.Second, func() bool { return connect(t, info).Ping() == nil })

	// 관리자가 막는다. 잘못된 주소, 이 기기, 너무 넓은 대역, 지금 접속한 주소는 받지 않는다
	for _, bad := range []string{"", "not an address", "127.0.0.1", "0.0.0.0/0", "10.0.0.0/7", "::1"} {
		want(t, s.call("POST", "/v1/admin/blocks", session, M{"addr": bad}).errCode(), "bad_address", "block "+bad)
	}
	want(t, s.call("POST", "/v1/admin/blocks", session, M{"addr": "198.51.100.7"}, "X-Forwarded-For", "198.51.100.7").errCode(), "bad_address", "own address")
	want(t, s.call("POST", "/v1/admin/blocks", lee, M{"addr": "203.0.113.7"}).status, 404, "not for others")
	r := s.call("POST", "/v1/admin/blocks", session, M{"addr": "203.0.113.77/24", "hours": 2, "reason": "scanner"})
	want(t, r.status, 201, "block a range")
	want(t, r.json["addr"], any("203.0.113.0/24"), "the range is normalised")
	sec = s.security(session)
	if b := blockOf(sec, "203.0.113.0/24"); b == nil || b["by"] != any("Root") || b["reason"] != any("scanner") || b["until"] == nil {
		t.Fatalf("the block is listed with who and why: %v", sec["blocks"])
	}
	// 관리자가 막은 주소는 웹 화면과 API도 받지 않는다. 직접 접속도 막는다
	want(t, s.call("GET", "/v1/health", "", nil, "X-Forwarded-For", "203.0.113.9").status, 403, "API is blocked")
	want(t, s.call("GET", "/", "", nil, "X-Forwarded-For", "203.0.113.9").status, 403, "console is blocked")
	want(t, s.call("GET", "/v1/health", "", nil, "X-Forwarded-For", "203.0.114.9").status, 200, "other addresses are not")
	want(t, s.one.guard.blocked(netip.MustParseAddr("203.0.113.9"), true), true, "direct access is blocked too")
	want(t, s.one.guard.blocked(netip.MustParseAddr("::ffff:203.0.113.9"), true), true, "the IPv4-mapped form too")
	want(t, s.call("DELETE", "/v1/admin/blocks?addr=203.0.113.0/24", session, nil).status, 204, "unblock the range")
	want(t, s.call("GET", "/v1/health", "", nil, "X-Forwarded-For", "203.0.113.9").status, 200, "unblocked")

	// 웹 로그인 실패도 기록에 남는다
	s.login("kim", "not my password")
	if !hasEvent(s.security(session), "login_failed", "127.0.0.1", "kim") {
		t.Fatal("a failed console login must be recorded")
	}
}

// TestBlockExpires는 정해 둔 시간이 지나면 막은 것이 풀리는지 본다.
func TestBlockExpires(t *testing.T) {
	now := time.Now()
	s := start(t, func(o *Options) {
		o.TrustProxy = true
		o.Now = func() time.Time { return now }
	})
	s.signup("kim")
	session := s.operator("Root")
	want(t, s.call("POST", "/v1/admin/blocks", session, M{"addr": "203.0.113.9", "hours": 1}).status, 201, "block")
	want(t, s.call("GET", "/v1/health", "", nil, "X-Forwarded-For", "203.0.113.9").status, 403, "blocked")
	now = now.Add(61 * time.Minute)
	want(t, s.call("GET", "/v1/health", "", nil, "X-Forwarded-For", "203.0.113.9").status, 200, "the block ran out")
	until(t, "the expired block is removed", 10*time.Second, func() bool {
		list, err := s.one.store.ListBlocks()
		return err == nil && len(list) == 0
	})
}

// TestRelayLimitsPerAddress는 한 주소가 열 수 있는 연결의 수와 빈도를 중계가 지키는지 본다.
func TestRelayLimitsPerAddress(t *testing.T) {
	tune := withRelay(t)
	s := start(t, func(o *Options) {
		tune(o)
		o.Limits.DirectConnsPerIP, o.Limits.DirectConnsPerMinute = 2, 5
	})
	key := s.signup("kim")
	session := s.operator("Root")
	// 밖에서 붙을 수 있는 계정이 하나도 없으면 MariaDB가 인사 직후에 접속을 끊어 동시 연결이 쌓이지 않는다
	want(t, s.call("POST", "/v1/databases", key, M{"name": "shop", "user": "shop_app", "password": "right password"}).status, 201, "create")
	addr := s.one.relay.Addr().String()
	// greeted는 중계가 MariaDB의 첫 인사를 넘겨 줬는지다. 받지 않은 접속은 아무것도 받지 못하고 닫힌다.
	open := func() (net.Conn, bool) {
		t.Helper()
		var d net.Dialer
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 16)
		n, err := io.ReadAtLeast(c, buf, 5)
		return c, err == nil && n >= 5
	}
	until(t, "the relay has a target", 20*time.Second, func() bool {
		c, ok := open()
		c.Close()
		return ok
	})
	time.Sleep(300 * time.Millisecond) // 닫은 것이 세어질 때까지
	// 위에서 몇 번 열었는지 모르므로 다음 분이 될 때까지 기다리지 않고, 남은 횟수 안에서 본다
	a, okA := open()
	b, okB := open()
	if !okA || !okB {
		t.Skip("이번 분에 열 수 있는 횟수를 이미 다 썼습니다") // 뜨는 데 오래 걸린 경우
	}
	c, okC := open()
	want(t, okC, false, "a third connection at once is refused")
	c.Close()
	a.Close()
	b.Close()
	time.Sleep(300 * time.Millisecond)
	refused := false
	for i := 0; i < 6; i++ {
		c, ok := open()
		c.Close()
		time.Sleep(50 * time.Millisecond)
		if !ok {
			refused = true
			break
		}
	}
	want(t, refused, true, "too many new connections in a minute are refused")
	sec := s.security(session)
	if !hasEvent(sec, "direct_too_many", "127.0.0.1", "") || !hasEvent(sec, "direct_too_fast", "127.0.0.1", "") {
		t.Fatalf("both refusals must be recorded: %v", fmt.Sprint(sec["events"]))
	}
}
