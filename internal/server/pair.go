package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/cluster"
	"github.com/jeongSeungha/cloudinfra/internal/redundancy/pair"
)

// 이 파일은 이중화(노드 2대)다. 설계는 docs/design.md 7절 "이중화"에 있다.
//
// Pair는 App 하나를 띄워 두고, 다른 노드를 주기적으로 살피면서 이 노드의 역할을 정한다.
//   - 주 노드: 합의 저장소에서 혼자 투표하고 쓰기를 받는다. 대기 노드가 꺼지면 혼자 계속한다.
//   - 대기 노드: 사본만 받는다. 주 노드가 죽었다고 판단하면 자기 사본으로 이어받아 주 노드가 된다 (승격).
// 역할이 바뀌면 App을 내리고 새 역할로 다시 띄운다. 그래서 App은 자기 역할이 도중에 바뀌는 경우를 다루지 않아도 된다.
//
// 3대 이상(다중화)에서는 Pair를 쓰지 않고 App을 바로 쓴다.

// PairOptions는 이중화의 설정이다.
type PairOptions struct {
	// PeerURL은 다른 노드의 API 주소다 (그 노드의 NODE_URL).
	PeerURL string
	// Hotline은 핫라인의 대역이다 (예: "10.0.0.0/24"). 평소의 길과 다른 길에 잡힌 대역이어야 한다.
	// 두 노드는 그 대역에서의 자기 주소를 서로에게 알려 주고, 평소의 길이 끊겼을 때 그 주소로 상대가 살아 있는지 묻는다.
	// 비우면 핫라인을 쓰지 않는다.
	Hotline string
	// HotlinePort는 핫라인에서 상태를 묻는 포트다. 0이면 7303. 음수면 빈 포트를 고른다 (테스트).
	HotlinePort int
	// Witness는 두 노드가 함께 보는 기기의 주소다 ("ip:port", 보통 공유기). 여기에 닿지 않으면 끊긴 쪽은 이 노드라고 본다.
	// 비우면 확인하지 않는다.
	Witness string
	// FailAfter는 다른 노드가 이만큼 응답하지 않으면 꺼졌다고 보는 시간이다. 0이면 10초.
	FailAfter time.Duration
	// Tick은 다른 노드를 살피는 주기다. 0이면 1초.
	Tick time.Duration
	// Manual이 참이면 주 노드가 죽어도 스스로 승격하지 않는다. 운영자가 `cloudinfra promote`로 승격한다.
	Manual bool
	// StandbyReady는 대기 노드로 뜰 때 주 노드의 합의 저장소에 붙기를 기다리는 시간이다. 0이면 15초.
	StandbyReady time.Duration
}

// Pair는 이중화에서 서버 구실을 한다. http.Handler다.
type Pair struct {
	opt Options
	po  PairOptions

	self, selfPeer     string // 이 노드의 이름과 합의 저장소 주소
	peerName, peerPeer string // 다른 노드의 것
	client             *http.Client

	app atomic.Pointer[App]
	// healthyAt은 대기 노드일 때 쓴다: 주 노드를 온전히 따라가고 있는 것을 마지막으로 확인한 때 (UnixNano). 없으면 0
	healthyAt atomic.Int64

	mu        sync.Mutex
	state     pair.State
	switching bool // 역할을 바꾸는 중이다
	hotAddr   string
	hotLn     net.Listener
	hotOff    bool // 테스트에서 핫라인을 끊는다

	// 아래는 loop만 쓴다
	failSince time.Time // 다른 노드가 응답하지 않기 시작한 때. 응답하고 있으면 0
	lastWhy   string

	manual chan struct{}
	stop   chan struct{}
	done   chan struct{}
	wg     sync.WaitGroup
}

// NewPair는 이중화로 서버를 띄운다. 역할을 정하고 App을 띄우는 일은 뒤에서 이어지므로 바로 돌아온다.
// 그 사이의 요청에는 503으로 답한다.
func NewPair(opt Options, po PairOptions) (*Pair, error) {
	members := strings.Split(opt.Cluster.Members, ",")
	if len(members) != 2 {
		return nil, errors.New("이중화는 CLUSTER에 노드가 정확히 2개여야 합니다")
	}
	p := &Pair{opt: opt, po: po, self: opt.Cluster.Name, manual: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
	for _, m := range members {
		name, url, ok := strings.Cut(strings.TrimSpace(m), "=")
		switch {
		case !ok:
			return nil, fmt.Errorf("CLUSTER를 읽을 수 없습니다: %q", m)
		case name == p.self:
			p.selfPeer = url
		default:
			p.peerName, p.peerPeer = name, url
		}
	}
	if p.selfPeer == "" || p.peerName == "" {
		return nil, fmt.Errorf("CLUSTER에 이 노드(%s)와 다른 노드가 하나씩 있어야 합니다", p.self)
	}
	if opt.ClusterSecret == "" {
		return nil, errors.New("여러 노드로 묶을 때는 CLUSTER_SECRET이 필요합니다")
	}
	if !strings.HasPrefix(po.PeerURL, "http://") && !strings.HasPrefix(po.PeerURL, "https://") {
		return nil, errors.New("이중화에는 다른 노드의 API 주소(PAIR_NODE_URL)가 필요합니다")
	}
	p.po.PeerURL = strings.TrimRight(po.PeerURL, "/")
	if po.Hotline != "" {
		if _, _, err := net.ParseCIDR(po.Hotline); err != nil {
			return nil, fmt.Errorf("핫라인 대역(PAIR_HOTLINE)을 읽을 수 없습니다: %q", po.Hotline)
		}
	}
	if p.po.FailAfter == 0 {
		p.po.FailAfter = 10 * time.Second
	}
	if p.po.Tick == 0 {
		p.po.Tick = time.Second
	}
	if p.po.StandbyReady == 0 {
		p.po.StandbyReady = 15 * time.Second
	}
	if p.po.HotlinePort == 0 {
		p.po.HotlinePort = 7303
	}
	if p.opt.Cluster.Dir == "" {
		p.opt.Cluster.Dir = filepath.Join(opt.DataDir, "consensus")
	}
	st, err := pair.Load(opt.DataDir)
	if err != nil {
		return nil, fmt.Errorf("pair.json을 읽을 수 없습니다: %w", err)
	}
	p.state = st
	p.client = &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	if p.po.Hotline != "" {
		p.wg.Add(1)
		go p.hotline()
	}
	go p.loop()
	return p, nil
}

// Close는 App과 핫라인을 내린다.
func (p *Pair) Close() error {
	close(p.stop)
	<-p.done
	p.wg.Wait()
	if app := p.app.Swap(nil); app != nil {
		return app.Close()
	}
	return nil
}

// Status는 이 노드가 다른 노드에게 알려 주는 상태다.
func (p *Pair) Status() pair.Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	return pair.Status{
		Name: p.self, Role: p.state.Role, Generation: p.state.Generation,
		Serving: p.app.Load() != nil && !p.switching, Hotline: p.hotAddr,
	}
}

func (p *Pair) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/internal/pair/") {
		p.internal(w, r)
		return
	}
	if app := p.app.Load(); app != nil {
		app.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Retry-After", "5")
	writeJSON(w, 503, map[string]any{"error": map[string]any{
		"code": "node_unavailable", "message": "이 노드가 뜨는 중이거나 역할을 바꾸는 중입니다. 잠시 후 다시 시도하세요."}})
}

func (p *Pair) trusted(r *http.Request) bool {
	got := r.Header.Get(pair.HopHeader)
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(p.opt.ClusterSecret)) == 1
}

// internal은 두 노드가 서로에게, 그리고 운영자가 이 노드에게 보내는 요청을 처리한다.
func (p *Pair) internal(w http.ResponseWriter, r *http.Request) {
	if !p.trusted(r) {
		http.NotFound(w, r)
		return
	}
	switch {
	case r.URL.Path == pair.StatusPath && r.Method == "GET":
		writeJSON(w, 200, p.Status())

	// 대기 노드가 합의 저장소에 붙기 전에 보낸다. 주 노드가 그 노드를 사본만 받는 구성원으로 넣는다.
	case r.URL.Path == "/internal/pair/join" && r.Method == "POST":
		var body struct{ Name, Peer string }
		if json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body) != nil || body.Name != p.peerName || body.Peer != p.peerPeer {
			http.Error(w, "설정된 다른 노드가 아닙니다", 400)
			return
		}
		app := p.app.Load()
		if st := p.Status(); st.Role != pair.Primary || !st.Serving || app == nil {
			http.Error(w, "이 노드는 주 노드가 아니거나 아직 뜨지 않았습니다", 409)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		if err := app.node.AddLearner(ctx, body.Name, body.Peer); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})

	// 운영자가 보낸다 (`cloudinfra promote`). 이 노드를 주 노드로 올린다.
	case r.URL.Path == "/internal/pair/promote" && r.Method == "POST":
		select {
		case p.manual <- struct{}{}:
		default:
		}
		writeJSON(w, 202, map[string]any{"ok": true, "role": p.Status().Role})
	default:
		http.NotFound(w, r)
	}
}

// ── 핫라인 ───────────────────────────────────────────────

// hotline은 핫라인 대역에 이 기기의 주소가 생기면 거기서 상태 요청을 받는다. 주소가 바뀌거나 없어지면 따라간다
// (폰을 블루투스나 핫스팟으로 묶으면 주소가 그때 정해지고, 연결이 끊기면 사라진다).
func (p *Pair) hotline() {
	defer p.wg.Done()
	mux := http.NewServeMux()
	mux.HandleFunc(pair.StatusPath, func(w http.ResponseWriter, r *http.Request) {
		if !p.trusted(r) || r.Method != "GET" {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, 200, p.Status())
	})
	var bound string // 지금 듣고 있는 주소의 IP
	for {
		ip := pair.HotlineIP(p.po.Hotline)
		p.mu.Lock()
		if p.hotOff {
			ip = ""
		}
		if ip != bound || (ip != "" && p.hotLn == nil) {
			if p.hotLn != nil {
				p.hotLn.Close()
				p.hotLn, p.hotAddr = nil, ""
			}
			bound = ""
			if ip != "" {
				port := p.po.HotlinePort
				if port < 0 {
					port = 0
				}
				if ln, err := net.Listen("tcp", net.JoinHostPort(ip, fmt.Sprint(port))); err == nil {
					p.hotLn, p.hotAddr, bound = ln, ln.Addr().String(), ip
					go p.serveHotline(ln, mux)
					log.Printf("이중화: 핫라인에서 듣습니다 (%s)", p.hotAddr)
				}
			}
		}
		p.mu.Unlock()
		select {
		case <-p.stop:
			p.mu.Lock()
			if p.hotLn != nil {
				p.hotLn.Close()
				p.hotLn, p.hotAddr = nil, ""
			}
			p.mu.Unlock()
			return
		case <-time.After(min(3*time.Second, 3*p.po.Tick)):
		}
	}
}

// serveHotline은 ln에서 요청을 받는다. 포트가 끊겨 끝나면 ln을 비워서 hotline이 다시 열게 한다.
func (p *Pair) serveHotline(ln net.Listener, h http.Handler) {
	_ = (&http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}).Serve(ln)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hotLn == ln {
		ln.Close()
		p.hotLn, p.hotAddr = nil, ""
	}
}

// hotlineAlive는 핫라인으로 물었을 때 다른 노드가 답하는지다. 핫라인을 쓰지 않거나 상대의 주소를 모르면 거짓이다.
func (p *Pair) hotlineAlive(ctx context.Context) bool {
	p.mu.Lock()
	addr := p.state.PeerHotline
	p.mu.Unlock()
	if p.po.Hotline == "" || addr == "" {
		return false
	}
	_, err := pair.Ask(ctx, p.client, "http://"+addr, p.opt.ClusterSecret)
	return err == nil
}

// ── 역할 정하기 ──────────────────────────────────────────

func (p *Pair) loop() {
	defer close(p.done)
	t := time.NewTicker(p.po.Tick)
	defer t.Stop()
	for {
		manual := false
		select {
		case <-p.stop:
			return
		case <-p.manual:
			manual = true
		default:
		}
		p.tick(manual)
		select {
		case <-p.stop:
			return
		case <-p.manual:
			select {
			case p.manual <- struct{}{}: // 다음 바퀴에서 처리한다
			default:
			}
		case <-t.C:
		}
	}
}

func (p *Pair) role() (string, uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state.Role, p.state.Generation
}

func (p *Pair) setRole(role string, gen uint64) {
	p.mu.Lock()
	p.state.Role, p.state.Generation = role, gen
	st := p.state
	p.mu.Unlock()
	if err := pair.Save(p.opt.DataDir, st); err != nil {
		log.Printf("이중화: 역할을 저장하지 못했습니다: %v", err)
	}
}

func (p *Pair) setSwitching(on bool) {
	p.mu.Lock()
	p.switching = on
	p.mu.Unlock()
}

// why는 같은 말을 되풀이하지 않고 한 번만 기록한다.
func (p *Pair) why(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if msg != p.lastWhy {
		p.lastWhy = msg
		if msg != "" {
			log.Print("이중화: " + msg)
		}
	}
}

// reopen은 합의 저장소의 포트가 끊겼으면 App을 내린다. 역할과 데이터는 그대로다. 같은 역할로 다시 띄우는 일은
// asPrimary와 asStandby가 한다 (App이 없으면 띄운다).
func (p *Pair) reopen() {
	app := p.app.Load()
	if app == nil {
		return
	}
	select {
	case <-app.Broken():
	default:
		return
	}
	log.Printf("이중화: 끊긴 포트를 다시 열려고 서버를 내렸다가 띄웁니다")
	p.app.Store(nil)
	if role, _ := p.role(); role == pair.Primary {
		app.Close()
	} else {
		app.shutNow() // 주 노드가 이 노드에 닿지 못해 합의 저장소가 답하지 않을 수 있다
	}
}

func (p *Pair) tick(manual bool) {
	p.reopen()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := pair.Ask(ctx, p.client, p.po.PeerURL, p.opt.ClusterSecret)
	now := time.Now()
	if err != nil {
		st = nil
		if p.failSince.IsZero() {
			p.failSince = now
		}
	} else {
		p.failSince = time.Time{}
		p.mu.Lock()
		changed := st.Hotline != "" && st.Hotline != p.state.PeerHotline
		if changed {
			p.state.PeerHotline = st.Hotline
		}
		saved := p.state
		p.mu.Unlock()
		if changed {
			_ = pair.Save(p.opt.DataDir, saved)
		}
	}
	// down: 다른 노드가 꺼졌다고 볼 만큼 오래 응답하지 않았다
	down := st == nil && now.Sub(p.failSince) >= p.po.FailAfter

	role, _ := p.role()
	if manual {
		if role == pair.Primary {
			log.Print("이중화: 이미 주 노드입니다")
			return
		}
		p.promote("운영자가 승격을 명령했습니다")
		return
	}
	switch role {
	case pair.Primary:
		p.asPrimary(ctx, st, down)
	case pair.Standby:
		p.asStandby(ctx, st, down)
	default:
		p.decide(st)
	}
}

// decide는 아직 역할이 없는 노드가 한다 (처음 띄웠거나 데이터 폴더를 잃었다).
func (p *Pair) decide(st *pair.Status) {
	switch {
	case st != nil && st.Role == pair.Primary:
		p.setRole(pair.Standby, st.Generation) // 다음 바퀴에서 주 노드에 붙는다
	case st != nil && st.Role == pair.Standby:
		// 다른 노드가 데이터를 갖고 있다. 그 노드가 이 노드에 데이터가 없는 것을 보고 이어받는다.
		p.why("다른 노드(%s)가 주 노드가 되기를 기다립니다", p.peerName)
	case p.self < p.peerName:
		// 둘 다 처음이거나 다른 노드가 보이지 않는다. 이름이 앞선 노드가 주 노드로 시작한다.
		log.Printf("이중화: 주 노드로 시작합니다")
		p.setRole(pair.Primary, 1)
		p.start()
	default:
		p.why("다른 노드(%s)가 주 노드로 뜨기를 기다립니다. 그 노드를 띄울 수 없으면 `cloudinfra promote`로 이 노드를 주 노드로 올립니다.", p.peerName)
	}
}

func token(gen uint64) string { return fmt.Sprintf("cloudinfra-pair-%d", gen) }

// start는 지금 역할로 App을 띄운다.
func (p *Pair) start() bool {
	role, gen := p.role()
	o := p.opt
	o.PairRole = role
	o.Cluster.Token = token(gen)
	if role == pair.Primary {
		o.Cluster.Members, o.Cluster.Existing = p.self+"="+p.selfPeer, false
	} else {
		o.Cluster.Members, o.Cluster.Existing = p.peerName+"="+p.peerPeer+","+p.self+"="+p.selfPeer, true
		o.ClusterReady = p.po.StandbyReady
		if !cluster.HasData(o.Cluster.Dir) {
			_ = os.RemoveAll(o.Cluster.Dir)
			if err := p.join(); err != nil {
				p.why("주 노드에 붙지 못했습니다: %v", err)
				return false
			}
		}
	}
	app, err := New(o)
	if err != nil {
		p.why("서버를 띄우지 못했습니다 (%s): %v", role, err)
		return false
	}
	if role == pair.Primary {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := app.node.SyncPeerURL(ctx)
		cancel()
		if err != nil {
			p.why("합의 저장소에 적힌 이 노드의 주소를 바꾸지 못했습니다: %v", err)
			app.Close()
			return false
		}
	}
	p.app.Store(app)
	p.why("")
	log.Printf("이중화: %s가 %s로 떴습니다 (세대 %d)", p.self, roleName(role), gen)
	return true
}

func roleName(role string) string {
	if role == pair.Primary {
		return "주 노드"
	}
	return "대기 노드"
}

// join은 주 노드에게 이 노드를 사본만 받는 구성원으로 넣어 달라고 한다.
func (p *Pair) join() error {
	body, _ := json.Marshal(map[string]string{"name": p.self, "peer": p.selfPeer})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", p.po.PeerURL+"/internal/pair/join", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set(pair.HopHeader, p.opt.ClusterSecret)
	res, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return fmt.Errorf("%s: %s", res.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (p *Pair) asPrimary(ctx context.Context, st *pair.Status, down bool) {
	_, gen := p.role()
	if st != nil && st.Role == pair.Primary && (st.Generation > gen || (st.Generation == gen && st.Name < p.self)) {
		// 둘 다 주 노드다 (스플릿 브레인이었거나, 이 노드가 꺼진 사이에 다른 노드가 이어받았다). 세대가 낮은 쪽이 물러난다.
		p.stepDown(st.Generation)
		return
	}
	app := p.app.Load()
	if app == nil {
		p.start()
		return
	}
	app.setSolo(down)
	// 다른 노드도 공유기도 보이지 않으면 끊긴 쪽은 이 노드다. 다른 노드가 이어받았을 수 있으므로 쓰기를 받지 않는다.
	isolated := down && p.po.Witness != "" && !p.hotlineAlive(ctx) && !pair.Reachable(ctx, p.po.Witness, 2*time.Second)
	if app.isolated.Swap(isolated) != isolated {
		if isolated {
			log.Printf("이중화: 다른 노드도 %s도 보이지 않습니다. 이 노드가 끊긴 것으로 보고 쓰기를 받지 않습니다.", p.po.Witness)
		} else {
			log.Printf("이중화: 다시 쓰기를 받습니다")
		}
	}
}

func (p *Pair) asStandby(ctx context.Context, st *pair.Status, down bool) {
	_, gen := p.role()
	app := p.app.Load()
	hasData := cluster.HasData(p.opt.Cluster.Dir)
	if st != nil {
		switch {
		case st.Role == pair.Primary && st.Generation == gen:
			if app == nil {
				p.healthyAt.Store(0)
				if st.Serving {
					p.start()
				}
				return
			}
			if app.standbyHealthy(ctx) {
				p.healthyAt.Store(time.Now().UnixNano())
			}
		case st.Role == pair.Primary && st.Generation > gen:
			// 이 노드의 사본은 옛 주 노드의 것이다. 버리고 새 주 노드에 다시 붙는다.
			p.leave(st.Generation, "다른 노드가 더 새로운 세대의 주 노드입니다")
		case st.Role == pair.Primary:
			if hasData {
				p.promote("다른 노드의 세대가 이 노드보다 낮습니다 (데이터를 잃고 새로 시작한 것으로 보입니다)")
			}
		case st.Role == "":
			if hasData {
				p.promote("다른 노드에 데이터가 없습니다")
			}
		default: // 둘 다 대기 노드다
			if hasData && (st.Generation < gen || (st.Generation == gen && p.self < st.Name)) {
				p.promote("주 노드가 없습니다")
			}
		}
		return
	}
	if !down || p.po.Manual {
		return
	}
	switch {
	case !p.wasHealthy():
		p.why("주 노드가 응답하지 않습니다. 이 노드가 직전까지 온전히 따라가고 있었는지 알 수 없어 스스로 이어받지 않습니다. `cloudinfra promote`로 직접 승격할 수 있습니다.")
	case p.hotlineAlive(ctx):
		p.why("주 노드가 평소의 길로는 보이지 않지만 핫라인으로는 살아 있습니다. 이어받지 않습니다.")
	case p.po.Witness != "" && !pair.Reachable(ctx, p.po.Witness, 2*time.Second):
		p.why("주 노드도 %s도 보이지 않습니다. 끊긴 쪽이 이 노드일 수 있어 이어받지 않습니다.", p.po.Witness)
	default:
		p.promote(fmt.Sprintf("주 노드가 %s 넘게 응답하지 않습니다", p.po.FailAfter))
	}
}

// wasHealthy는 주 노드가 응답을 멈추기 직전까지 이 노드가 온전히 따라가고 있었는지다.
// 주 노드는 한꺼번에 죽지 않을 수 있으므로 (상태에는 답하는데 합의 저장소는 이미 내려갔다) 조금의 틈을 봐준다.
func (p *Pair) wasHealthy() bool {
	at := p.healthyAt.Load()
	return at != 0 && !p.failSince.IsZero() && p.failSince.Sub(time.Unix(0, at)) <= max(5*p.po.Tick, 3*time.Second)
}

// leftPair는 이중화에서 대기 노드였던 노드를 혼자 띄울 때(설정에서 이중화를 뺐을 때) 받아 둔 합의 저장소의 사본을
// 이 노드 혼자 투표하는 저장소로 바꾼다. 사본은 투표하지 않는 구성원의 것이라 그대로는 뜨지 못한다.
// 내용(계정, 키, 목록)은 그대로 남는다. 그 뒤로 이 노드는 가지고 있던 데이터로 혼자 돈다.
func leftPair(opt Options) error {
	if opt.PairRole != "" || opt.others() > 0 {
		return nil
	}
	st, err := pair.Load(opt.DataDir)
	if err != nil || st.Role != pair.Standby || !cluster.HasData(opt.Cluster.Dir) {
		return nil
	}
	keep := filepath.Join(opt.DataDir, "stale", "consensus-"+time.Now().Format("20060102-150405.000"))
	tok := opt.Cluster.Token
	if tok == "" {
		tok = "cloudinfra"
	}
	if err := cluster.Restore(opt.Cluster.Dir, opt.Cluster.Name, opt.Cluster.PeerURL, tok, keep); err != nil {
		return fmt.Errorf("이중화에서 받아 둔 사본으로 혼자 뜨지 못했습니다: %w", err)
	}
	_ = os.RemoveAll(keep) // 바꾸기 전의 사본. 같은 내용이 새 저장소에 있다
	if err := pair.Save(opt.DataDir, pair.State{Role: pair.Primary, Generation: st.Generation}); err != nil {
		return err
	}
	log.Printf("이중화에서 대기 노드였던 노드입니다. 받아 둔 데이터를 가지고 혼자 돕니다.")
	return nil
}

func (p *Pair) stalePath(name string) string {
	return filepath.Join(p.opt.DataDir, "stale", name+"-"+time.Now().Format("20060102-150405.000"))
}

// promote는 이 노드를 주 노드로 올린다: 받아 둔 사본을 혼자 투표하는 합의 저장소로 바꾸고, 세대를 올려 주 노드로 다시 뜬다.
// MariaDB와 SQLite 엔진, 파일 저장소는 다시 뜬 App이 이어받는다 (합의 저장소의 구성원이 이 노드뿐이므로 기다리지 않는다).
func (p *Pair) promote(reason string) {
	_, gen := p.role()
	log.Printf("이중화: 이 노드가 이어받습니다. %s", reason)
	p.setSwitching(true)
	defer p.setSwitching(false)
	if app := p.app.Swap(nil); app != nil {
		// 받아 둔 MariaDB의 복제 기록을 끝까지 적용한 뒤에 내린다. 성공으로 답한 쓰기가 거기에 있을 수 있다.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		if m := app.dbs.Maria(); m != nil {
			m.Drain(ctx)
		}
		cancel()
		app.shutNow()
	}
	dir := p.opt.Cluster.Dir
	if cluster.HasData(dir) {
		if err := cluster.Restore(dir, p.self, p.selfPeer, token(gen+1), p.stalePath("consensus")); err != nil {
			log.Printf("이중화: 이어받지 못했습니다: %v", err)
			return
		}
	} else {
		_ = os.RemoveAll(dir) // 받은 것이 없다. 빈 채로 주 노드가 된다 (운영자가 명령했을 때만 여기로 온다)
	}
	p.healthyAt.Store(0)
	p.setRole(pair.Primary, gen+1)
	if p.start() {
		// 다른 노드는 꺼져 있다고 보고 시작한다. 살아 있으면 다음 바퀴에서 바로잡는다.
		p.app.Load().setSolo(true)
	}
}

// stepDown은 주 노드에서 물러난다: 쓰기를 멈추고, 합의 저장소의 내용을 치워 두고, 대기 노드가 된다.
// 다음 바퀴에서 새 주 노드에 붙어 내용을 다시 받는다. 이 노드에만 있던 쓰기는 버려지지만 파일로 남는다
// (합의 저장소는 여기서, MariaDB는 다시 받기 직전에, SQLite 파일은 복제기가 stale 폴더로 옮긴다).
func (p *Pair) stepDown(gen uint64) {
	log.Printf("이중화: 다른 노드(%s)가 세대 %d의 주 노드입니다. 이 노드는 물러나 대기 노드가 됩니다.", p.peerName, gen)
	p.leave(gen, "")
}

// leave는 지금의 합의 저장소 내용을 치워 두고 세대 gen의 대기 노드가 된다.
func (p *Pair) leave(gen uint64, reason string) {
	if reason != "" {
		log.Printf("이중화: %s. 받아 둔 내용을 치우고 다시 붙습니다.", reason)
	}
	p.setSwitching(true)
	defer p.setSwitching(false)
	if app := p.app.Swap(nil); app != nil {
		app.isolated.Store(true)
		app.shutNow()
	}
	dir := p.opt.Cluster.Dir
	if _, err := os.Stat(dir); err == nil {
		keep := p.stalePath("consensus")
		if err := os.MkdirAll(filepath.Dir(keep), 0o700); err == nil {
			_ = os.Rename(dir, keep)
		}
		if _, err := os.Stat(dir); err == nil {
			log.Printf("이중화: 옛 합의 저장소를 치우지 못했습니다. 다시 시도합니다.")
			return
		}
	}
	p.healthyAt.Store(0)
	p.setRole(pair.Standby, gen)
}

// ── App이 Pair에게 해 주는 것 ────────────────────────────

// shutNow는 합의 저장소부터 내리고 App을 닫는다. 역할을 바꿀 때 쓴다: 이때는 합의 저장소가 답하지 않는 일이 많고
// (주 노드가 죽었다), 그대로 닫으면 답을 기다리던 작업들이 하나씩 시간 한도를 채울 때까지 끝나지 않는다.
// 어차피 이 합의 저장소는 버리거나 새로 꾸릴 것이므로 마지막 기록을 남기려고 기다릴 까닭이 없다.
func (a *App) shutNow() {
	a.node.Halt()
	a.Close()
}

// setSolo는 다른 노드가 꺼졌는지를 알려 준다. 참이면 복제하지 못해도 쓰기를 받는다.
func (a *App) setSolo(on bool) {
	if a.solo.Swap(on) != on {
		if on {
			log.Printf("이중화: 다른 노드가 응답하지 않아 혼자 쓰기를 받습니다")
		} else {
			log.Printf("이중화: 다른 노드가 돌아왔습니다")
		}
	}
	if m := a.dbs.Maria(); m != nil {
		m.SetSolo(on)
	}
}

// standbyHealthy는 대기 노드인 이 App이 주 노드를 온전히 따라가고 있는지다. 이럴 때만 스스로 이어받는다.
func (a *App) standbyHealthy(ctx context.Context) bool {
	// 뜬 직후에는 꺼져 있던 동안 빠진 것을 아직 받지 못했을 수 있다. 주기 작업이 두 바퀴 돌 때까지 기다린다.
	every := a.opt.RepairEvery
	if every == 0 {
		every = 15 * time.Second
	}
	if time.Since(a.started) < 2*every {
		return false
	}
	c, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := a.node.Members(c); err != nil {
		return false // 합의 저장소가 주 노드에 닿지 않는다
	}
	if m := a.dbs.Maria(); m != nil && m.Managed() && !m.Healthy(c) {
		return false
	}
	return true
}
