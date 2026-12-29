package server

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"regexp"
	"testing"
)

func keysOf(r response) []string {
	var out []string
	for _, o := range r.json["objects"].([]any) {
		out = append(out, o.(M)["key"].(string))
	}
	return out
}

func TestFileLifecycle(t *testing.T) {
	s := start(t, nil)
	key := s.signup("kim")
	want(t, s.call("PUT", "/v1/buckets/photos", key, nil).status, 201, "create bucket")
	want(t, s.call("PUT", "/v1/buckets/photos", key, nil).status, 200, "create bucket again")

	data := make([]byte, 100_000)
	rand.Read(data)
	sum := sha256.Sum256(data)
	put := s.call("PUT", "/v1/buckets/photos/objects/2026/cat%20one.bin", key, data, "Content-Type", "image/png")
	want(t, put.status, 201, "upload")
	want(t, put.json["key"], any("2026/cat one.bin"), "stored key")
	want(t, put.json["size"], any(float64(100_000)), "stored size")
	want(t, put.json["hash"], any(hex.EncodeToString(sum[:])), "stored hash")

	got := s.call("GET", "/v1/buckets/photos/objects/2026/cat%20one.bin", key, nil)
	want(t, got.status, 200, "download")
	if !bytes.Equal(got.body, data) {
		t.Fatal("downloaded content differs")
	}
	want(t, got.header.Get("Content-Type"), "image/png", "content type")
	want(t, got.header.Get("X-Content-Type-Options"), "nosniff", "nosniff")
	want(t, got.header.Get("Content-Disposition"), "attachment", "disposition")

	s.call("PUT", "/v1/buckets/photos/objects/2025/old.txt", key, "x")
	all := keysOf(s.call("GET", "/v1/buckets/photos/objects", key, nil))
	want(t, len(all), 2, "listing size")
	want(t, all[0], "2025/old.txt", "listing order")
	some := keysOf(s.call("GET", "/v1/buckets/photos/objects?prefix=2026/", key, nil))
	want(t, len(some), 1, "prefix listing size")
	want(t, some[0], "2026/cat one.bin", "prefix listing")
	paged := s.call("GET", "/v1/buckets/photos/objects?limit=1", key, nil)
	want(t, len(keysOf(paged)), 1, "page size")
	want(t, paged.json["next"], any("2025/old.txt"), "next marker")
	rest := keysOf(s.call("GET", "/v1/buckets/photos/objects?limit=1&after=2025/old.txt", key, nil))
	want(t, rest[0], "2026/cat one.bin", "second page")

	want(t, s.call("DELETE", "/v1/buckets/photos", key, nil).status, 409, "delete non-empty bucket")
	want(t, s.call("DELETE", "/v1/buckets/photos/objects/2026/cat%20one.bin", key, nil).status, 204, "delete file")
	want(t, s.call("GET", "/v1/buckets/photos/objects/2026/cat%20one.bin", key, nil).status, 404, "get deleted file")
	s.call("DELETE", "/v1/buckets/photos/objects/2025/old.txt", key, nil)
	if left := files(filepath.Join(s.dataDir, "blobs")); len(left) != 0 {
		t.Fatalf("blobs left behind: %v", left)
	}
	want(t, s.call("DELETE", "/v1/buckets/photos", key, nil).status, 204, "delete empty bucket")
}

func TestAccountsCannotSeeEachOthersFiles(t *testing.T) {
	s := start(t, nil)
	a, b := s.signup("kim"), s.signup("lee")
	s.call("PUT", "/v1/buckets/docs", a, nil)
	s.call("PUT", "/v1/buckets/docs/objects/plan.txt", a, "kim only")

	want(t, s.call("GET", "/v1/buckets/docs/objects/plan.txt", b, nil).status, 404, "read someone else's file")
	want(t, s.call("GET", "/v1/buckets/docs/objects", b, nil).status, 404, "list someone else's bucket")
	want(t, s.call("DELETE", "/v1/buckets/docs/objects/plan.txt", b, nil).status, 404, "delete someone else's file")
	want(t, len(s.call("GET", "/v1/buckets", b, nil).json["buckets"].([]any)), 0, "bucket listing")

	// 같은 이름의 버킷과 같은 내용을 올려도 서로 섞이지 않는다
	s.call("PUT", "/v1/buckets/docs", b, nil)
	s.call("PUT", "/v1/buckets/docs/objects/plan.txt", b, "kim only")
	s.call("DELETE", "/v1/buckets/docs/objects/plan.txt", b, nil)
	want(t, string(s.call("GET", "/v1/buckets/docs/objects/plan.txt", a, nil).body), "kim only", "owner's file survives")
}

func TestObjectKeysNeverBecomeFilePaths(t *testing.T) {
	s := start(t, nil)
	key := s.signup("kim")
	s.call("PUT", "/v1/buckets/docs", key, nil)
	const evil = "..%2F..%2F..%2Fcontrol.db"
	want(t, s.call("PUT", "/v1/buckets/docs/objects/"+evil, key, "junk").status, 201, "upload with a traversal key")
	want(t, string(s.call("GET", "/v1/buckets/docs/objects/"+evil, key, nil).body), "junk", "read it back")
	want(t, s.call("GET", "/v1/account", key, nil).status, 200, "control store intact")
	hexName := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for _, name := range files(filepath.Join(s.dataDir, "blobs")) {
		if !hexName.MatchString(name) {
			t.Fatalf("unexpected blob name %q", name)
		}
	}
	want(t, s.call("PUT", "/v1/buckets/..%2Fx", key, nil).status, 400, "traversal bucket name")
}

func TestOverwriteReplacesContentAndFreesTheOld(t *testing.T) {
	s := start(t, nil)
	key := s.signup("kim")
	s.call("PUT", "/v1/buckets/docs", key, nil)
	s.call("PUT", "/v1/buckets/docs/objects/a.txt", key, "one")
	s.call("PUT", "/v1/buckets/docs/objects/a.txt", key, "two!")
	want(t, string(s.call("GET", "/v1/buckets/docs/objects/a.txt", key, nil).body), "two!", "new content")
	want(t, len(files(filepath.Join(s.dataDir, "blobs"))), 1, "blob count")
	want(t, s.call("GET", "/v1/usage", key, nil).json["storage"].(M)["bytes"], any(float64(4)), "stored bytes")
}

func TestSizeLimitsPerFileAndPerAccount(t *testing.T) {
	s := start(t, func(o *Options) { o.Limits.ObjectBytes = 1000; o.Limits.StorageBytes = 1500 })
	a, b := s.signup("kim"), s.signup("lee")
	fill := func(n int, v byte) []byte { return bytes.Repeat([]byte{v}, n) }
	s.call("PUT", "/v1/buckets/docs", a, nil)
	big := s.call("PUT", "/v1/buckets/docs/objects/big", a, fill(1001, 0))
	want(t, big.status, 413, "file over the per-file limit")
	want(t, big.errCode(), "object_too_large", "per-file limit code")
	want(t, s.call("PUT", "/v1/buckets/docs/objects/one", a, fill(900, 1)).status, 201, "first file")
	over := s.call("PUT", "/v1/buckets/docs/objects/two", a, fill(900, 2))
	want(t, over.status, 413, "file over the account limit")
	want(t, over.errCode(), "quota_storage", "account limit code")
	want(t, s.call("PUT", "/v1/buckets/docs/objects/one", a, fill(950, 3)).status, 201, "overwrite counts the old size out")
	want(t, len(files(filepath.Join(s.dataDir, "blobs"))), 1, "rejected uploads leave no blob")
	want(t, len(files(filepath.Join(s.dataDir, "tmp"))), 0, "no temp files left")

	s.call("PUT", "/v1/buckets/docs", b, nil)
	want(t, s.call("PUT", "/v1/buckets/docs/objects/one", b, fill(900, 9)).status, 201, "other account unaffected")
}
