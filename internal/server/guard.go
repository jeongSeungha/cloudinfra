package server

import (
	"log"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/apierr"
	"github.com/jeongSeungha/cloudinfra/internal/control"
)

// guard는 밖에서 들어오는 공격을 살핀다: 직접 접속의 로그인 실패를 세어 주소를 막고,
// 막은 주소의 목록을 갖고 있고, 무슨 일이 있었는지 기록해 관리자에게 보여 준다.
//
// 막은 주소의 목록은 합의 저장소에 있어 모든 노드가 같이 본다. 로그인 실패는 주 노드의 MariaDB에만 남고
// 클라이언트는 다른 노드의 중계로 들어올 수 있으므로, 한 노드가 막은 것을 다른 노드도 알아야 한다.
// 기록(events)은 노드마다 따로 갖고, 다시 뜨면 사라진다. 같은 내용이 서버의 로그에도 남는다.
type guard struct {
	store *control.Store
	opt   *Options

	mu     sync.Mutex
	blocks []blockEntry
	fails  map[string][]int64 // 주소 → 로그인에 실패한 때들
	events []secEvent

	stop, done chan struct{}
}

type blockEntry struct {
	net   netip.Prefix
	auto  bool
	until int64
}

// secEvent는 기록 한 줄이다. 같은 주소의 같은 일이 잇달아 일어나면 한 줄로 모으고 횟수를 올린다.
type secEvent struct {
	At     int64  `json:"at"`
	Kind   string `json:"kind"`
	IP     string `json:"ip"`
	Detail string `json:"detail,omitempty"`
	Count  int    `json:"count"`
}

const (
	eventsKept    = 300
	eventsMerge   = 5 * 60 // 이 시간(초) 안의 같은 일은 한 줄로 모은다
	blocksRefresh = 2 * time.Second
)

func newGuard(store *control.Store, opt *Options) *guard {
	g := &guard{store: store, opt: opt, fails: map[string][]int64{}, stop: make(chan struct{}), done: make(chan struct{})}
	g.refresh()
	go func() {
		defer close(g.done)
		t := time.NewTicker(blocksRefresh)
		defer t.Stop()
		for {
			select {
			case <-g.stop:
				return
			case <-t.C:
				g.refresh()
			}
		}
	}()
	return g
}

func (g *guard) close() {
	close(g.stop)
	<-g.done
}

func (g *guard) now() int64 { return g.opt.Now().Unix() }

// parseBlock은 막을 주소를 읽는다: IP 하나 또는 대역.
func parseBlock(addr string) (netip.Prefix, bool) {
	if p, err := netip.ParsePrefix(addr); err == nil {
		return p.Masked(), true
	}
	if ip, err := netip.ParseAddr(addr); err == nil {
		ip = ip.Unmap()
		return netip.PrefixFrom(ip, ip.BitLen()), true
	}
	return netip.Prefix{}, false
}

// refresh는 막은 주소의 목록을 합의 저장소에서 다시 읽는다. 끝난 것은 지운다.
func (g *guard) refresh() {
	list, err := g.store.ListBlocks()
	if err != nil {
		return // 닿지 않으면 알고 있던 목록을 그대로 쓴다
	}
	now := g.now()
	var next []blockEntry
	for _, b := range list {
		if b.Until != 0 && b.Until <= now {
			_, _ = g.store.DeleteBlock(b.Addr)
			continue
		}
		if p, ok := parseBlock(b.Addr); ok {
			next = append(next, blockEntry{net: p, auto: b.Auto, until: b.Until})
		}
	}
	g.mu.Lock()
	g.blocks = next
	g.mu.Unlock()
}

// blocked는 ip가 막혀 있는지다. direct가 참이면 직접 접속으로 온 것이고, 서비스가 스스로 막은 것까지 본다.
// 웹 화면과 API는 관리자가 막은 것만 본다: 비밀번호를 여러 번 틀린 관리자가 화면에서 풀 수 있어야 한다.
func (g *guard) blocked(ip netip.Addr, direct bool) bool {
	if !ip.IsValid() {
		return false
	}
	ip = ip.Unmap()
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, b := range g.blocks {
		if (b.until == 0 || b.until > now) && (direct || !b.auto) && b.net.Contains(ip) {
			return true
		}
	}
	return false
}

// note는 일어난 일을 기록한다. kind는 무슨 일인지, detail은 덧붙일 말(시도한 계정 이름 등)이다.
func (g *guard) note(kind, ip, detail string) {
	if len(detail) > 64 {
		detail = detail[:64]
	}
	detail = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, detail)
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := len(g.events) - 1; i >= 0 && i >= len(g.events)-20; i-- {
		e := &g.events[i]
		if e.Kind == kind && e.IP == ip && e.Detail == detail && now-e.At < eventsMerge {
			e.Count++
			return
		}
	}
	g.events = append(g.events, secEvent{At: now, Kind: kind, IP: ip, Detail: detail, Count: 1})
	if len(g.events) > eventsKept {
		g.events = append([]secEvent(nil), g.events[len(g.events)-eventsKept:]...)
	}
	// 모아서 세는 일은 첫 번째만 로그에 남긴다. 공격을 받을 때 로그가 그것으로 차지 않게 한다
	log.Printf("보안: %s %s %s", kind, ip, detail)
}

// denied는 직접 접속의 로그인이 거절될 때마다 불린다. 정해진 시간 안에 정해진 횟수를 넘으면 그 주소를 막는다.
func (g *guard) denied(ip, user string) {
	g.note("direct_denied", ip, user)
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return
	}
	addr = addr.Unmap()
	if addr.IsLoopback() && !g.opt.GuardLoopback {
		return // 이 기기 안에서 온 것은 막지 않는다
	}
	limit, window := g.opt.Limits.DirectFails, int64(g.opt.Limits.DirectFailWindow/time.Second)
	if limit <= 0 {
		return
	}
	now := g.now()
	g.mu.Lock()
	recent := g.fails[ip][:0]
	for _, at := range g.fails[ip] {
		if now-at < window {
			recent = append(recent, at)
		}
	}
	recent = append(recent, now)
	over := len(recent) >= limit
	if over {
		delete(g.fails, ip)
	} else {
		g.fails[ip] = recent
	}
	if len(g.fails) > 10000 { // 주소를 바꿔 가며 오는 공격에 기억이 끝없이 늘지 않게 한다
		g.fails = map[string][]int64{}
	}
	g.mu.Unlock()
	if !over {
		return
	}
	until := now + int64(g.opt.Limits.DirectBan/time.Second)
	b := control.Block{Addr: addr.String(), Reason: "직접 접속의 로그인 실패 " + itoa(limit) + "번", By: "auto", Auto: true, Created: now, Until: until}
	if old, err := g.store.GetBlock(b.Addr); err == nil && old != nil && !old.Auto {
		return // 관리자가 이미 막아 둔 주소다. 그 기록을 덮어쓰지 않는다
	}
	if err := g.store.PutBlock(b); err != nil {
		log.Printf("보안: %s를 막지 못했습니다: %v", ip, err)
		return
	}
	g.mu.Lock()
	g.blocks = append(g.blocks, blockEntry{net: netip.PrefixFrom(addr, addr.BitLen()), auto: true, until: until})
	g.mu.Unlock()
	g.note("auto_block", ip, b.Reason)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

// ── 관리자 ──────────────────────────────────────────────

// adminSecurity는 막은 주소와 이 노드의 최근 기록을 보여 준다.
func (a *App) adminSecurity(q *request) error {
	list, err := a.store.ListBlocks()
	if err != nil {
		return err
	}
	now := a.guard.now()
	blocks := []control.Block{}
	for _, b := range list {
		if b.Until == 0 || b.Until > now {
			blocks = append(blocks, b)
		}
	}
	a.guard.mu.Lock()
	events := make([]secEvent, len(a.guard.events))
	for i, e := range a.guard.events { // 최근 것부터
		events[len(events)-1-i] = e
	}
	a.guard.mu.Unlock()
	l := a.opt.Limits
	writeJSON(q.w, 200, map[string]any{
		"blocks": blocks, "events": events, "node": a.node.Name(), "your_ip": a.clientIP(q.r),
		"direct": map[string]any{
			"fails": l.DirectFails, "fail_window_seconds": int(l.DirectFailWindow / time.Second), "ban_seconds": int(l.DirectBan / time.Second),
			"conns_per_ip": l.DirectConnsPerIP, "conns_per_minute": l.DirectConnsPerMinute,
		},
	})
	return nil
}

// adminBlock은 주소를 막는다. 웹 화면과 API, 직접 접속을 모두 막는다.
func (a *App) adminBlock(q *request) error {
	var body struct {
		Addr   string `json:"addr"`
		Hours  int    `json:"hours"` // 0이면 풀 때까지
		Reason string `json:"reason"`
	}
	if err := a.readJSON(q, &body); err != nil {
		return err
	}
	p, ok := parseBlock(strings.TrimSpace(body.Addr))
	bad := func(msg string) error { return apierr.New(400, "bad_address", "%s", msg) }
	switch {
	case !ok:
		return bad("주소를 읽을 수 없습니다. IP 하나(예: 203.0.113.7)나 대역(예: 203.0.113.0/24)을 넣으세요.")
	case p.Addr().IsLoopback() || p.Addr().IsUnspecified():
		return bad("이 기기 자신의 주소는 막을 수 없습니다.")
	case (p.Addr().Is4() && p.Bits() < 8) || (p.Addr().Is6() && p.Bits() < 16):
		return bad("대역이 너무 넓습니다.")
	case body.Hours < 0 || body.Hours > 24*365*10 || len(body.Reason) > 200:
		return bad("시간이나 까닭이 범위를 벗어났습니다.")
	}
	if me, err := netip.ParseAddr(a.clientIP(q.r)); err == nil && p.Contains(me.Unmap()) {
		return bad("지금 접속하고 있는 주소가 들어 있습니다. 막으면 이 화면에 다시 들어올 수 없습니다.")
	}
	now := a.guard.now()
	b := control.Block{Addr: p.String(), Reason: strings.TrimSpace(body.Reason), By: q.account.Name, Created: now}
	if p.IsSingleIP() {
		b.Addr = p.Addr().String()
	}
	if body.Hours > 0 {
		b.Until = now + int64(body.Hours)*3600
	}
	if err := a.store.PutBlock(b); err != nil {
		return err
	}
	a.guard.refresh()
	a.guard.note("admin_block", b.Addr, q.account.Name)
	writeJSON(q.w, 201, b)
	return nil
}

// adminUnblock은 막은 것을 푼다 (서비스가 스스로 막은 것도).
func (a *App) adminUnblock(q *request) error {
	addr := strings.TrimSpace(q.r.URL.Query().Get("addr"))
	if _, ok := parseBlock(addr); !ok {
		return apierr.New(400, "bad_address", "주소를 읽을 수 없습니다.")
	}
	found, err := a.store.DeleteBlock(addr)
	if err != nil {
		return err
	}
	if !found {
		return apierr.New(404, "not_found", "막혀 있지 않은 주소입니다.")
	}
	a.guard.refresh()
	a.guard.note("admin_unblock", addr, q.account.Name)
	q.w.WriteHeader(204)
	return nil
}
