package ownca

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func verify(t *testing.T, dir, name string) error {
	t.Helper()
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, CertFile), filepath.Join(dir, KeyFile))
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(pair.Certificate[0])
	ca, _ := os.ReadFile(filepath.Join(dir, CAFile))
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		t.Fatal("ca.pem")
	}
	_, err = leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: name, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	return err
}

func TestIssue(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tls")
	now := time.Now()
	if _, err := Issue(dir, nil, now); err == nil {
		t.Fatal("no names must be refused")
	}
	if _, err := Issue(dir, []string{"bad name!"}, now); err == nil {
		t.Fatal("a bad name must be refused")
	}
	made, err := Issue(dir, []string{"203.0.113.7", "db.example.test"}, now)
	if err != nil || !made {
		t.Fatalf("first issue: made=%v err=%v", made, err)
	}
	for _, name := range []string{"203.0.113.7", "db.example.test"} {
		if err := verify(t, dir, name); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if verify(t, dir, "198.51.100.1") == nil {
		t.Fatal("an address that was not asked for must not verify")
	}
	for _, f := range []string{caKey, KeyFile} {
		if st, _ := os.Stat(filepath.Join(dir, f)); st.Mode().Perm() != 0o600 {
			t.Fatalf("%s is readable by others: %v", f, st.Mode())
		}
	}
	// 주소가 바뀌어 다시 만들어도 인증 기관은 그대로다
	ca1, _ := os.ReadFile(filepath.Join(dir, CAFile))
	made, err = Issue(dir, []string{"198.51.100.1"}, now)
	if err != nil || made {
		t.Fatalf("second issue: made=%v err=%v", made, err)
	}
	ca2, _ := os.ReadFile(filepath.Join(dir, CAFile))
	if string(ca1) != string(ca2) {
		t.Fatal("the CA changed")
	}
	if err := verify(t, dir, "198.51.100.1"); err != nil {
		t.Fatal(err)
	}
	if verify(t, dir, "203.0.113.7") == nil {
		t.Fatal("the old address must no longer verify")
	}
	if end, err := Expiry(dir); err != nil || end.Before(now.AddDate(0, 0, certDays-1)) {
		t.Fatalf("expiry %v %v", end, err)
	}
	// 인증 기관이 끝났으면 만들지 않는다
	if _, err := Issue(dir, []string{"198.51.100.1"}, now.AddDate(caYears, 0, 1)); err == nil {
		t.Fatal("an expired CA must be refused")
	}
}
