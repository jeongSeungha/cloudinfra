// Package ownca makes a private certificate authority and the server certificate it signs.
// 도메인이 없어 공인 인증서를 받을 수 없을 때 쓴다. 접속하는 쪽은 인증 기관의 인증서(ca.pem)를 믿도록 넣어야 한다.
package ownca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

const (
	CAFile   = "ca.pem"     // 인증 기관의 인증서. 접속하는 쪽에 나눠 준다
	caKey    = "ca-key.pem" // 인증 기관의 개인 키. 이 기기 밖으로 내보내지 않는다
	CertFile = "cert.pem"   // 서버의 인증서
	KeyFile  = "key.pem"    // 서버의 개인 키

	caYears  = 10
	certDays = 730
)

var nameRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

// Issue는 dir에 서버 인증서를 만든다. names는 사용자가 접속할 때 쓰는 주소들이다 (IP나 이름).
// 인증 기관이 없으면 먼저 만들고(madeCA), 있으면 그것으로 서명한다. 그래서 주소가 바뀌어 다시 만들어도
// 접속하는 쪽에 넣어 둔 ca.pem은 그대로 쓸 수 있다.
func Issue(dir string, names []string, now time.Time) (madeCA bool, err error) {
	if len(names) == 0 {
		return false, errors.New("접속할 때 쓰는 주소를 하나 이상 주세요 (IP나 이름)")
	}
	var ips []net.IP
	var dns []string
	for _, n := range names {
		if ip := net.ParseIP(n); ip != nil {
			ips = append(ips, ip)
		} else if nameRe.MatchString(n) {
			dns = append(dns, n)
		} else {
			return false, errors.New("주소로 읽을 수 없습니다: " + n)
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	ca, caPriv, err := loadCA(dir)
	if errors.Is(err, os.ErrNotExist) {
		if ca, caPriv, err = newCA(dir, now); err != nil {
			return false, err
		}
		madeCA = true
	} else if err != nil {
		return false, err
	}
	if now.After(ca.NotAfter) {
		return false, errors.New("인증 기관의 인증서가 끝났습니다. " + dir + "를 비우고 다시 만든 뒤 ca.pem을 다시 나눠 주세요")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return false, err
	}
	until := now.AddDate(0, 0, certDays)
	if until.After(ca.NotAfter) {
		until = ca.NotAfter
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: names[0]},
		NotBefore: now.Add(-time.Hour), NotAfter: until,
		IPAddresses: ips, DNSNames: dns,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caPriv)
	if err != nil {
		return false, err
	}
	raw, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return false, err
	}
	// 키를 먼저 바꾼다. 서버는 인증서 파일이 바뀐 것을 보고 둘을 다시 읽는다.
	if err := write(dir, KeyFile, "EC PRIVATE KEY", raw, 0o600); err != nil {
		return false, err
	}
	return madeCA, write(dir, CertFile, "CERTIFICATE", der, 0o644)
}

// Expiry는 dir에 있는 서버 인증서가 끝나는 때다.
func Expiry(dir string) (time.Time, error) {
	c, err := readCert(filepath.Join(dir, CertFile))
	if err != nil {
		return time.Time{}, err
	}
	return c.NotAfter, nil
}

func newCA(dir string, now time.Time) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: "cloudinfra private CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(caYears, 0, 0),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	raw, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	if err := write(dir, caKey, "EC PRIVATE KEY", raw, 0o600); err != nil {
		return nil, nil, err
	}
	if err := write(dir, CAFile, "CERTIFICATE", der, 0o644); err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	return cert, key, err
}

func loadCA(dir string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	cert, err := readCert(filepath.Join(dir, CAFile))
	if err != nil {
		return nil, nil, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, caKey))
	if err != nil {
		return nil, nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, nil, errors.New(caKey + "를 읽을 수 없습니다")
	}
	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return nil, nil, errors.New(caKey + "를 읽을 수 없습니다: " + err.Error())
	}
	return cert, key, nil
}

func readCert(file string) (*x509.Certificate, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New(filepath.Base(file) + "를 인증서로 읽을 수 없습니다")
	}
	return x509.ParseCertificate(block.Bytes)
}

// write는 새 파일을 만들어 바꿔치기한다. 읽는 쪽이 반쯤 쓰인 파일을 보지 않는다.
func write(dir, name, kind string, der []byte, mode os.FileMode) error {
	tmp := filepath.Join(dir, name+".new")
	if err := os.WriteFile(tmp, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), mode); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, name))
}

func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		panic(err)
	}
	return n.Add(n, big.NewInt(1))
}
