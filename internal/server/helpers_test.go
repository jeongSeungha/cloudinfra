package server

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/jeongSeungha/cloudinfra/internal/cluster"
	"github.com/jeongSeungha/cloudinfra/internal/config"
	"github.com/jeongSeungha/cloudinfra/internal/secrets"
)

const invite = "test-invite"

func init() { secrets.Iterations = 1000 } // 테스트에서는 비밀번호 해시를 빠르게

type server struct {
	t       *testing.T
	url     string
	dataDir string
	one     *App // start로 띄운 한 대짜리 서버
}

// start는 임시 폴더에 서버를 띄운다. tune으로 한도를 바꾼다.
func start(t *testing.T, tune func(*Options)) *server {
	t.Helper()
	l := config.DefaultLimits()
	l.RequestsPerMinute, l.SignupsPerHour, l.LoginFailsPer10Min = 1e9, 1e9, 1e9
	opt := Options{DataDir: t.TempDir(), InviteCode: invite, Limits: l}
	opt.Cluster = cluster.Config{Name: "n1", PeerURL: freeURL(t), ClientURL: freeURL(t), TickMs: 20, ElectionMs: 200, Quiet: true}
	if tune != nil {
		tune(&opt)
	}
	app, err := New(opt)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(app)
	t.Cleanup(func() { ts.Close(); app.Close() })
	return &server{t: t, url: ts.URL, dataDir: opt.DataDir, one: app}
}

// freeURL은 지금 비어 있는 포트의 주소를 돌려준다.
func freeURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return "http://" + l.Addr().String()
}

type response struct {
	status int
	header http.Header
	body   []byte
	json   map[string]any
}

// call은 요청을 보낸다. body가 []byte나 string이면 그대로, 그 밖에는 JSON으로 보낸다.
func (s *server) call(method, path, key string, body any, headers ...string) response {
	s.t.Helper()
	var rd io.Reader
	isJSON := false
	switch v := body.(type) {
	case nil:
	case []byte:
		rd = bytes.NewReader(v)
	case string:
		rd = bytes.NewReader([]byte(v))
	default:
		b, _ := json.Marshal(v)
		rd, isJSON = bytes.NewReader(b), true
	}
	req, err := http.NewRequest(method, s.url+path, rd)
	if err != nil {
		s.t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if isJSON {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	r := response{status: res.StatusCode, header: res.Header, body: data}
	_ = json.Unmarshal(data, &r.json)
	return r
}

func (r response) errCode() string {
	e, _ := r.json["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

type M = map[string]any

func (s *server) signup(name string) string {
	s.t.Helper()
	r := s.call("POST", "/v1/accounts", "", M{"name": name, "password": "password-1234", "invite": invite})
	if r.status != 201 {
		s.t.Fatalf("signup %s: %d %s", name, r.status, r.body)
	}
	return r.json["key"].(string)
}

// operator는 운영자 계정을 만들고(이 기기에서 온 명령으로) 그 계정의 로그인 세션을 돌려준다.
// 이름을 ADMIN_NAMES에 더한다. 실제로는 ADMIN_NAMES를 주고 띄운 뒤 `cloudinfra operator`를 부른다.
func (s *server) operator(name string) string {
	s.t.Helper()
	if s.one.opt.Admins != "" {
		s.one.opt.Admins += ", "
	}
	s.one.opt.Admins += name
	r := s.local(M{"name": name, "password": "operator-1234"})
	if r.status != 201 {
		s.t.Fatalf("operator %s: %d %s", name, r.status, r.body)
	}
	return s.login(name, "operator-1234").json["token"].(string)
}

// local은 서버가 DATA_DIR에 적어 둔 값으로 운영자 명령의 주소를 부른다.
func (s *server) local(body any) response {
	s.t.Helper()
	return s.call("POST", LocalOperatorPath, "", body, LocalTokenHeader, s.one.localToken)
}

func (s *server) newDB(key, name string) string {
	s.t.Helper()
	r := s.call("POST", "/v1/databases", key, M{"name": name})
	if r.status != 201 {
		s.t.Fatalf("create db: %d %s", r.status, r.body)
	}
	return r.json["id"].(string)
}

func (s *server) sql(key, id, text string, params ...any) response {
	s.t.Helper()
	body := M{"sql": text}
	if len(params) > 0 {
		body["params"] = params
	}
	return s.call("POST", "/v1/databases/"+id+"/query", key, body)
}

// rows는 질의 결과의 행들을 돌려준다.
func (r response) rows() [][]any {
	raw, _ := r.json["rows"].([]any)
	out := make([][]any, len(raw))
	for i, v := range raw {
		out[i], _ = v.([]any)
	}
	return out
}

// scalar는 첫 행 첫 열의 숫자를 돌려준다.
func (s *server) scalar(key, id, text string) float64 {
	s.t.Helper()
	r := s.sql(key, id, text)
	rows := r.rows()
	if r.status != 200 || len(rows) == 0 {
		s.t.Fatalf("%s: %d %s", text, r.status, r.body)
	}
	return rows[0][0].(float64)
}

// files는 dir 아래의 모든 파일 이름을 돌려준다.
func files(dir string) []string {
	var out []string
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, d.Name())
		}
		return nil
	})
	return out
}

func want[T comparable](t *testing.T, got, expected T, what string) {
	t.Helper()
	if got != expected {
		t.Fatalf("%s: got %v, want %v", what, got, expected)
	}
}
