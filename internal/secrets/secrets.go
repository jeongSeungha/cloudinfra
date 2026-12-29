// Package secrets makes ids, password hashes and API keys.
package secrets

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

// Iterations는 비밀번호 해시의 반복 횟수다. 테스트에서만 낮춘다.
var Iterations = 600_000

// ID returns n random bytes as hex.
func ID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// HashPassword returns "iterations:salt:hash".
func HashPassword(password string) string {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		panic(err)
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, Iterations, 32)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%d:%s:%s", Iterations, hex.EncodeToString(salt), hex.EncodeToString(key))
}

func CheckPassword(password, stored string) bool {
	parts := strings.Split(stored, ":")
	if len(parts) != 3 {
		return false
	}
	iter, err1 := strconv.Atoi(parts[0])
	salt, err2 := hex.DecodeString(parts[1])
	want, err3 := hex.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || iter < 1 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iter, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// BurnPassword는 계정이 없을 때도 같은 시간을 쓰게 한다. 응답 시간으로 계정 유무를 알 수 없게 하려는 것이다.
func BurnPassword(password string) {
	_, _ = pbkdf2.Key(sha256.New, password, []byte("no-such-account!"), Iterations, 32)
}

// NewKey returns a fresh API key. 키는 무작위 32바이트라 느린 해시가 필요 없고, 서버에는 해시만 둔다.
func NewKey() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "ci_" + base64.RawURLEncoding.EncodeToString(b)
}

// NewSession returns a fresh login token for the web console.
func NewSession() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "cs_" + base64.RawURLEncoding.EncodeToString(b)
}

func HashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}
