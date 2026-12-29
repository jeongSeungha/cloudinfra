package server

import (
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/apierr"
	"github.com/jeongSeungha/cloudinfra/internal/config"
	"github.com/jeongSeungha/cloudinfra/internal/control"
	"github.com/jeongSeungha/cloudinfra/internal/secrets"
	"github.com/jeongSeungha/cloudinfra/internal/web"
)

// window는 일정 시간 동안의 횟수를 센다.
type window struct {
	mu   sync.Mutex
	max  int
	span time.Duration
	now  func() time.Time
	hits map[string]*hit
}

type hit struct {
	start time.Time
	n     int
}

func newWindow(max int, span time.Duration, now func() time.Time) *window {
	return &window{max: max, span: span, now: now, hits: map[string]*hit{}}
}

// allow는 이번 요청을 세고, 한도 안이면 true를 돌려준다. 넘었으면 다시 시도할 때까지의 초도 함께 준다.
func (w *window) allow(key string) (bool, int) { return w.allowMax(key, w.max) }

// allowMax는 allow와 같되 한도를 이번 호출에서 정한다 (계정마다 한도가 다를 때).
func (w *window) allowMax(key string, limit int) (bool, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	t := w.now()
	if len(w.hits) > 10_000 { // 오래된 것을 치워 끝없이 자라지 않게 한다
		for k, h := range w.hits {
			if t.Sub(h.start) >= w.span {
				delete(w.hits, k)
			}
		}
	}
	h := w.hits[key]
	if h == nil || t.Sub(h.start) >= w.span {
		w.hits[key] = &hit{start: t, n: 1}
		return true, 0
	}
	h.n++
	return h.n <= limit, max(1, int(h.start.Add(w.span).Sub(t).Seconds()+0.999))
}

// counter는 응답으로 나간 바이트 수를 센다.
type counter struct {
	http.ResponseWriter
	n       int64
	started bool
}

func (c *counter) WriteHeader(code int) { c.started = true; c.ResponseWriter.WriteHeader(code) }
func (c *counter) Write(p []byte) (int, error) {
	c.started = true
	n, err := c.ResponseWriter.Write(p)
	c.n += int64(n)
	return n, err
}

type request struct {
	w       *counter
	r       *http.Request
	parts   []string
	account *control.Account
	key     *control.Key
	bytesIn int64
	hop     bool // 다른 노드가 넘겨준 요청이다. 한도와 사용량은 처음 받은 노드가 센다
}

func (a *App) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	q := &request{w: &counter{ResponseWriter: rw}, r: r, bytesIn: max(0, r.ContentLength), hop: a.isHop(r)}
	if strings.HasPrefix(r.URL.Path, "/internal/") {
		a.internal(q)
		return
	}
	// 관리자가 막은 주소는 웹 화면과 API를 모두 받지 않는다 (노드끼리의 요청은 위에서 갈렸다)
	if ip, err := netip.ParseAddr(a.clientIP(r)); err == nil && a.guard.blocked(ip, false) {
		a.guard.note("http_blocked", ip.Unmap().String(), "")
		http.Error(rw, "forbidden", http.StatusForbidden)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/v1/") {
		web.Serve(rw, r) // 웹 화면
		return
	}
	if a.isolated.Load() && r.Method != "GET" && r.Method != "HEAD" {
		// 이중화에서 이 노드가 다른 노드도 공유기도 보지 못한다. 다른 노드가 이어받았을 수 있으므로 읽기만 받는다.
		a.fail(q, apierr.New(503, "isolated", "이 노드가 다른 노드와 끊겨 쓰기를 받지 않습니다. 잠시 후 다시 시도하세요.").WithHeader("Retry-After", "10"))
		return
	}
	err := a.route(q)
	if err != nil {
		a.fail(q, err)
	}
	if q.account != nil && !q.hop {
		day := a.opt.Now().UTC().Format("2006-01-02")
		if err := a.store.AddUsage(q.account.ID, day, 1, q.bytesIn, q.w.n); err != nil {
			log.Printf("usage: %v", err)
		}
	}
}

func (a *App) fail(q *request, err error) {
	var ae *apierr.Error
	if errors.Is(err, control.ErrUnavailable) {
		// 과반수의 노드가 꺼져 있으면 운영 정보를 읽고 쓸 수 없다
		log.Printf("%s %s: %v", q.r.Method, q.r.URL.Path, err)
		err = apierr.New(503, "cluster_unavailable", "클러스터가 응답하지 않습니다. 잠시 후 다시 시도하세요.").WithHeader("Retry-After", "5")
	}
	if !errors.As(err, &ae) {
		log.Printf("%s %s: %v", q.r.Method, q.r.URL.Path, err)
		ae = apierr.New(500, "internal", "서버 오류가 발생했습니다.")
	}
	if q.w.started {
		return // 이미 응답을 보내기 시작했으면 고칠 수 없다
	}
	for k, v := range ae.Headers {
		q.w.Header().Set(k, v)
	}
	body := map[string]any{"code": ae.Code, "message": ae.Message}
	if ae.Statement >= 0 {
		body["statement"] = ae.Statement
	}
	writeJSON(q.w, ae.Status, map[string]any{"error": body})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (a *App) readJSON(q *request, v any) error {
	body := http.MaxBytesReader(q.w, q.r.Body, a.opt.Limits.JSONBodyBytes)
	dec := json.NewDecoder(body)
	dec.UseNumber() // 큰 정수가 실수로 바뀌어 값이 달라지지 않게 한다
	if err := dec.Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return apierr.New(413, "body_too_large", "요청 본문이 너무 큽니다.")
		}
		return apierr.New(400, "bad_json", "본문은 JSON 객체여야 합니다.")
	}
	return nil
}

func (a *App) clientIP(r *http.Request) string {
	if a.opt.TrustProxy {
		if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
			return strings.TrimSpace(strings.Split(fwd, ",")[0])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func suspended() error {
	return apierr.New(403, "account_suspended", "정지된 계정입니다. 운영자에게 문의하세요.")
}

// limitsFor는 이 계정에 적용되는 한도다 (기본값에 계정만의 값을 덮어쓴 것).
func (a *App) limitsFor(account *control.Account) config.Limits {
	if account.Limits == nil {
		return a.opt.Limits
	}
	return a.opt.Limits.For(*account.Limits)
}

// isAdmin은 이 계정이 운영자인지 본다. 둘 다 맞아야 한다: 운영자로 만든 계정이고(`cloudinfra operator`),
// 그 이름이 ADMIN_NAMES에 글자 그대로 있다 (대소문자를 가린다). ADMIN_NAMES에서 이름을 빼면 그 운영자 계정은 쓸 수 없게 된다.
func (a *App) isAdmin(account *control.Account) bool {
	return account.Operator && a.operatorName(account.Name, true)
}

// operatorName은 name이 ADMIN_NAMES에 있는지 본다. exact가 거짓이면 대소문자를 가리지 않는다
// (가입에서 운영자 이름과 헷갈리는 아이디를 막을 때 쓴다).
func (a *App) operatorName(name string, exact bool) bool {
	for _, admin := range strings.Split(a.opt.Admins, ",") {
		if admin = strings.TrimSpace(admin); admin != "" && (admin == name || (!exact && strings.EqualFold(admin, name))) {
			return true
		}
	}
	return false
}

func (a *App) authenticate(q *request) error {
	unauthorized := func() error {
		return apierr.New(401, "unauthorized", "API 키가 없거나 맞지 않습니다.").WithHeader("WWW-Authenticate", "Bearer")
	}
	token, ok := strings.CutPrefix(q.r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return unauthorized()
	}
	key, err := a.store.KeyByHash(secrets.HashKey(strings.TrimSpace(token)))
	if err != nil {
		return err
	}
	if key == nil {
		return unauthorized()
	}
	account, err := a.store.AccountByID(key.AccountID)
	if err != nil {
		return err
	}
	if account == nil {
		return unauthorized()
	}
	if account.Suspended {
		return suspended()
	}
	if q.hop {
		q.account, q.key = account, key
		return nil
	}
	perMinute := a.limitsFor(account).RequestsPerMinute
	if ok, retry := a.requests.allowMax(account.ID, perMinute); !ok {
		return apierr.New(429, "rate_limited", "요청은 분당 %d회까지입니다.", perMinute).WithHeader("Retry-After", strconv.Itoa(retry))
	}
	q.account, q.key = account, key
	a.store.TouchKey(key, a.opt.Now().UnixMilli())
	return nil
}

func (a *App) issueKey(account *control.Account, label string) (map[string]any, error) {
	if n, err := a.store.CountKeys(account.ID); err != nil {
		return nil, err
	} else if n >= int64(a.opt.Limits.KeysPerAccount) {
		return nil, apierr.New(403, "quota_keys", "API 키는 계정당 %d개까지입니다.", a.opt.Limits.KeysPerAccount)
	}
	if label == "" {
		label = "default"
	}
	if r := []rune(label); len(r) > 40 {
		label = string(r[:40])
	}
	key, id := secrets.NewKey(), secrets.ID(6)
	err := a.store.CreateKey(control.Key{ID: id, AccountID: account.ID, Label: label, CreatedAt: a.opt.Now().UnixMilli()}, secrets.HashKey(key))
	return map[string]any{"id": id, "key": key}, err
}
