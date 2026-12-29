package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/jeongSeungha/cloudinfra/internal/cluster"
	"github.com/jeongSeungha/cloudinfra/internal/config"
)

// testCA는 테스트용 인증 기관이다. issue가 127.0.0.1의 인증서를 certFile과 keyFile에 쓴다.
type testCA struct {
	t    *testing.T
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newTestCA(t *testing.T) *testCA {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testCA{t: t, cert: cert, key: key, pool: pool}
}

func (ca *testCA) issue(serial int64, certFile, keyFile string) {
	ca.t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:    x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		ca.t.Fatal(err)
	}
	raw, _ := x509.MarshalECPrivateKey(key)
	// 갱신 도구처럼 새 파일을 만들어 바꿔치기한다
	for file, block := range map[string]*pem.Block{certFile: {Type: "CERTIFICATE", Bytes: der}, keyFile: {Type: "EC PRIVATE KEY", Bytes: raw}} {
		if err := os.WriteFile(file+".new", pem.EncodeToMemory(block), 0o600); err != nil {
			ca.t.Fatal(err)
		}
		if err := os.Rename(file+".new", file); err != nil {
			ca.t.Fatal(err)
		}
	}
}

// connectTLS는 접속 정보로 암호화한 연결을 연다. seen에는 서버가 내민 인증서의 일련번호가 들어간다.
func (ca *testCA) connectTLS(info M, seen *int64) *sql.DB {
	ca.t.Helper()
	cfg := mysql.NewConfig()
	cfg.Net, cfg.Addr = "tcp", fmt.Sprintf("%s:%d", info["host"], int(info["port"].(float64)))
	pw, _ := info["password"].(string)
	cfg.User, cfg.Passwd, cfg.DBName = info["user"].(string), pw, info["database"].(string)
	cfg.Timeout, cfg.ReadTimeout = 5*time.Second, 10*time.Second
	cfg.TLS = &tls.Config{RootCAs: ca.pool, ServerName: "127.0.0.1", VerifyConnection: func(cs tls.ConnectionState) error {
		if seen != nil {
			*seen = cs.PeerCertificates[0].SerialNumber.Int64()
		}
		return nil
	}}
	conn, err := mysql.NewConnector(cfg)
	if err != nil {
		ca.t.Fatal(err)
	}
	db := sql.OpenDB(conn)
	ca.t.Cleanup(func() { db.Close() })
	return db
}

// TestDirectAccessTLS는 인증서를 주면 직접 접속이 암호화되고, 직접 접속 계정은 암호화한 접속만 되는지 본다.
// 암호화를 켜기 전에 만든 계정도 켠 뒤에는 암호화해야 하고, 인증서를 갱신하면 다시 띄우지 않아도 새 인증서가 나온다.
func TestDirectAccessTLS(t *testing.T) {
	ca := newTestCA(t)
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	ca.issue(100, certFile, keyFile)

	tune := withRelay(t)
	l := config.DefaultLimits()
	l.RequestsPerMinute, l.SignupsPerHour, l.LoginFailsPer10Min = 1e9, 1e9, 1e9
	opt := Options{DataDir: t.TempDir(), InviteCode: invite, Limits: l}
	opt.Cluster = cluster.Config{Name: "n1", PeerURL: freeURL(t), ClientURL: freeURL(t), TickMs: 20, ElectionMs: 200, Quiet: true}
	tune(&opt)
	relayPort := freePort(t)
	opt.MariaRelayAddr = fmt.Sprintf("127.0.0.1:%d", relayPort)

	// 한쪽만 주거나 읽을 수 없는 인증서는 띄우지 않는다
	bad := opt
	bad.MariaTLSCert = certFile
	if _, err := New(bad); err == nil {
		t.Fatal("a certificate without a key must be refused")
	}
	bad.MariaTLSKey = certFile
	if _, err := New(bad); err == nil {
		t.Fatal("an unreadable key must be refused")
	}

	// 먼저 암호화 없이 띄워 계정을 만든다
	app, err := New(opt)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(app)
	s := &server{t: t, url: ts.URL, dataDir: opt.DataDir, one: app}
	key := s.signup("kim")
	made := s.call("POST", "/v1/databases", key, M{"name": "shop", "user": "shop_old", "password": "before tls pw"})
	want(t, made.status, 201, "create before TLS")
	id := made.json["id"].(string)
	info := s.call("GET", "/v1/databases/"+id+"/connection", key, nil).json
	want(t, info["tls"], any(false), "no TLS yet")
	want(t, s.call("GET", "/v1/tls/ca", "", nil).status, 404, "no CA to download yet")
	info["password"] = "before tls pw"
	mustExec(t, connect(t, info), "CREATE TABLE item (id INT PRIMARY KEY)")
	ts.Close()
	app.Close()

	// 인증서를 주고 다시 띄운다
	opt.MariaTLSCert, opt.MariaTLSKey = certFile, keyFile
	// 인증 기관의 인증서 자리에 개인 키를 주면 띄우지 않는다 (내려 주는 파일이다)
	bad = opt
	bad.MariaTLSCA = keyFile
	if _, err := New(bad); err == nil {
		t.Fatal("a private key must not be accepted as the CA file")
	}
	caFile := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw}), 0o644); err != nil {
		t.Fatal(err)
	}
	opt.MariaTLSCA = caFile
	app, err = New(opt)
	if err != nil {
		t.Fatal(err)
	}
	ts = httptest.NewServer(app)
	t.Cleanup(func() { ts.Close(); app.Close() })
	s = &server{t: t, url: ts.URL, dataDir: opt.DataDir, one: app}

	info = s.call("GET", "/v1/databases/"+id+"/connection", key, nil).json
	want(t, info["tls"], any(true), "TLS is on")
	want(t, info["ca"], any(true), "a CA file is offered")
	// 인증 기관의 인증서는 로그인 없이 받는다. 받은 것으로 서버를 확인할 수 있어야 한다
	got := s.call("GET", "/v1/tls/ca", "", nil)
	want(t, got.status, 200, "CA download")
	if pool := x509.NewCertPool(); !pool.AppendCertsFromPEM(got.body) {
		t.Fatal("the downloaded CA is not a certificate")
	} else {
		ca.pool = pool
	}
	info["password"] = "before tls pw"
	var serial int64
	db := ca.connectTLS(info, &serial)
	mustExec(t, db, "INSERT INTO item VALUES (1)")
	want(t, serial, int64(100), "the server shows the certificate it was given")
	var name, cipher string
	if err := db.QueryRow("SHOW SESSION STATUS LIKE 'Ssl_cipher'").Scan(&name, &cipher); err != nil || cipher == "" {
		t.Fatalf("the session is not encrypted: %q %v", cipher, err)
	}
	// 켜기 전에 만든 계정도 곧 암호화한 접속만 된다
	until(t, "the old login needs TLS", 15*time.Second, func() bool {
		code := mysqlErr(connect(t, info).Ping())
		return code == 1045 || code == 1698
	})
	want(t, scalarOf(t, ca.connectTLS(info, nil), "SELECT COUNT(*) FROM item"), 1, "TLS still works for it")
	// HTTP API는 내부 계정으로 붙으므로 그대로 된다
	want(t, s.scalar(key, id, "SELECT COUNT(*) FROM item"), 1, "HTTP API still works")

	// 새로 만드는 계정은 처음부터 암호화한 접속만 된다
	made = s.call("POST", "/v1/databases", key, M{"name": "blog", "user": "blog_app", "password": "after tls pw"})
	want(t, made.status, 201, "create after TLS")
	info2 := s.call("GET", "/v1/databases/"+made.json["id"].(string)+"/connection", key, nil).json
	info2["password"] = "after tls pw"
	if code := mysqlErr(connect(t, info2).Ping()); code != 1045 && code != 1698 {
		t.Fatalf("a plain connection must be refused: %d", code)
	}
	mustExec(t, ca.connectTLS(info2, nil), "CREATE TABLE post (id INT PRIMARY KEY)")
	// 비밀번호를 바꿔도 암호화 요구는 남는다
	conn := "/v1/databases/" + made.json["id"].(string) + "/connection"
	want(t, s.call("PUT", conn, key, M{"password": "changed tls pw"}).status, 200, "change password")
	info2["password"] = "changed tls pw"
	if code := mysqlErr(connect(t, info2).Ping()); code != 1045 && code != 1698 {
		t.Fatalf("a plain connection must still be refused after a password change: %d", code)
	}
	want(t, scalarOf(t, ca.connectTLS(info2, nil), "SELECT COUNT(*) FROM post"), 0, "TLS works with the new password")

	// 인증서를 갱신하면 다시 띄우지 않아도 새 인증서가 나온다
	time.Sleep(1100 * time.Millisecond) // 파일의 수정 시각이 달라지게
	ca.issue(200, certFile, keyFile)
	until(t, "the renewed certificate is served", 15*time.Second, func() bool {
		var got int64
		return ca.connectTLS(info2, &got).Ping() == nil && got == 200
	})
}
