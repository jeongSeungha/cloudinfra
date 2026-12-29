// Package storage is the file storage service.
// 내용은 해시를 이름으로 하는 조각 파일로, 계정별 폴더에 둔다.
package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jeongSeungha/cloudinfra/internal/apierr"
	"github.com/jeongSeungha/cloudinfra/internal/config"
	"github.com/jeongSeungha/cloudinfra/internal/control"
	"github.com/jeongSeungha/cloudinfra/internal/redundancy/replica"
	"github.com/jeongSeungha/cloudinfra/internal/secrets"
)

const listMax = 1000

var bucketRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$`)

type Service struct {
	store  *control.Store
	root   string
	tmp    string
	limits config.Limits
	now    func() time.Time
	repl   *replica.Replicator // nil이면 복제하지 않는다
}

// SetReplicator는 내용 조각을 다른 노드로 보낼 복제기를 정한다.
func (s *Service) SetReplicator(r *replica.Replicator) { s.repl = r }

func New(store *control.Store, dataDir string, limits config.Limits, now func() time.Time) (*Service, error) {
	s := &Service{store: store, root: filepath.Join(dataDir, "blobs"), tmp: filepath.Join(dataDir, "tmp"), limits: limits, now: now}
	// 올리다 만 임시 파일은 다시 쓸 일이 없다
	os.RemoveAll(s.tmp)
	return s, os.MkdirAll(s.tmp, 0o700)
}

// 경로는 계정 id와 해시(16진수)로만 조립한다. 사용자가 준 키는 경로에 들어가지 않는다.
func (s *Service) blobPath(accountID, hash string) string {
	return filepath.Join(s.root, accountID, hash[:2], hash)
}

func checkKey(key string) error {
	if key == "" || len(key) > 512 || !utf8.ValidString(key) {
		return apierr.New(400, "bad_key", "키는 1~512바이트의 UTF-8 문자열이어야 합니다.")
	}
	if strings.ContainsFunc(key, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return apierr.New(400, "bad_key", "키에 제어 문자를 쓸 수 없습니다.")
	}
	return nil
}

func (s *Service) bucket(accountID, name string) (*control.Bucket, error) {
	if !bucketRe.MatchString(name) {
		return nil, apierr.New(404, "not_found", "버킷이 없습니다.")
	}
	b, err := s.store.GetBucket(accountID, name)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, apierr.New(404, "not_found", "버킷이 없습니다.")
	}
	return b, nil
}

func (s *Service) dropBlobIfUnused(accountID, hash string) {
	if n, err := s.store.HashRefs(accountID, hash); err == nil && n == 0 {
		os.Remove(s.blobPath(accountID, hash))
		s.repl.DropBlob(accountID, hash)
	}
}

// CreateBucket returns whether the bucket was newly made. 이미 있으면 그대로 둔다.
func (s *Service) CreateBucket(accountID, name string) (bool, error) {
	if !bucketRe.MatchString(name) {
		return false, apierr.New(400, "bad_name", "버킷 이름은 소문자, 숫자, - 로 3~40자여야 합니다.")
	}
	if b, err := s.store.GetBucket(accountID, name); err != nil {
		return false, err
	} else if b != nil {
		return false, nil
	}
	if n, err := s.store.CountBuckets(accountID); err != nil {
		return false, err
	} else if n >= int64(s.limits.BucketsPerAccount) {
		return false, apierr.New(403, "quota_buckets", "버킷은 계정당 %d개까지 만들 수 있습니다.", s.limits.BucketsPerAccount)
	}
	err := s.store.CreateBucket(control.Bucket{ID: secrets.ID(8), AccountID: accountID, Name: name, Node: s.store.Node(), CreatedAt: s.now().UnixMilli()})
	if errors.Is(err, control.ErrExists) { // 다른 노드에서 같은 이름이 먼저 만들어졌다
		return false, nil
	}
	return err == nil, err
}

func (s *Service) ListBuckets(accountID string) ([]control.Bucket, error) {
	return s.store.ListBuckets(accountID)
}

func (s *Service) DeleteBucket(accountID, name string) error {
	b, err := s.bucket(accountID, name)
	if err != nil {
		return err
	}
	if n, err := s.store.CountObjects(b.ID); err != nil {
		return err
	} else if n > 0 {
		return apierr.New(409, "bucket_not_empty", "비어 있지 않은 버킷은 지울 수 없습니다.")
	}
	return s.store.DeleteBucket(b)
}

// PutResult is what an upload returns.
type PutResult struct {
	Key  string `json:"key"`
	Size int64  `json:"size"`
	Hash string `json:"hash"`
}

// Put stores body under key. declared is the Content-Length, or -1 if unknown.
func (s *Service) Put(accountID, bucketName, key string, body io.Reader, contentType string, declared int64) (*PutResult, error) {
	b, err := s.bucket(accountID, bucketName)
	if err != nil {
		return nil, err
	}
	if err := checkKey(key); err != nil {
		return nil, err
	}
	old, err := s.store.GetObject(b.ID, key)
	if err != nil {
		return nil, err
	}
	used, err := s.store.StorageBytes(accountID)
	if err != nil {
		return nil, err
	}
	own, err := s.store.Overrides(accountID)
	if err != nil {
		return nil, err
	}
	room := s.limits.For(own).StorageBytes - used
	if old != nil {
		room += old.Size // 덮어쓰기는 옛 크기를 빼고 센다
	}
	limit := min(s.limits.ObjectBytes, room)
	tooBig := func() error {
		if room < s.limits.ObjectBytes {
			return apierr.New(413, "quota_storage", "저장 용량 한도를 넘습니다.")
		}
		return apierr.New(413, "object_too_large", "파일 하나는 %d바이트까지 올릴 수 있습니다.", s.limits.ObjectBytes)
	}
	if declared > limit {
		return nil, tooBig()
	}

	tmp, err := os.CreateTemp(s.tmp, "put-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name()) // 옮긴 뒤에는 아무 일도 하지 않는다
	hash := sha256.New()
	// 한도보다 1바이트 더 읽어 보고, 읽히면 넘친 것이다
	size, err := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(body, limit+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	if size > limit {
		return nil, tooBig()
	}

	digest := hex.EncodeToString(hash.Sum(nil))
	dest := s.blobPath(accountID, digest)
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp.Name(), dest); err != nil {
		return nil, err
	}
	// 다른 노드에도 둔 뒤에 "저장됨"으로 기록한다
	if err := s.repl.PushBlob(accountID, digest); err != nil {
		s.dropBlobIfUnused(accountID, digest)
		return nil, apierr.New(503, "not_replicated", "파일을 다른 노드에 복제하지 못했습니다. 잠시 후 다시 올려 주세요.").WithHeader("Retry-After", "5")
	}
	o := control.Object{BucketID: b.ID, Key: key, AccountID: accountID, Hash: digest, Size: size, ContentType: contentType, CreatedAt: s.now().UnixMilli()}
	if err := s.store.PutObject(o); err != nil {
		return nil, err
	}
	if old != nil && old.Hash != digest {
		s.dropBlobIfUnused(accountID, old.Hash)
	}
	return &PutResult{Key: key, Size: size, Hash: digest}, nil
}

// Get returns the object's metadata and an open file. The caller closes the file.
func (s *Service) Get(accountID, bucketName, key string) (*control.Object, *os.File, error) {
	b, err := s.bucket(accountID, bucketName)
	if err != nil {
		return nil, nil, err
	}
	if err := checkKey(key); err != nil {
		return nil, nil, err
	}
	o, err := s.store.GetObject(b.ID, key)
	if err != nil {
		return nil, nil, err
	}
	if o == nil {
		return nil, nil, apierr.New(404, "not_found", "파일이 없습니다.")
	}
	f, err := os.Open(s.blobPath(accountID, o.Hash))
	if os.IsNotExist(err) {
		// 이 노드에 아직 없는 조각이다. 다른 노드에서 받아 온다.
		if s.repl.FetchBlob(context.Background(), accountID, o.Hash) != nil {
			return nil, nil, apierr.New(503, "node_unavailable", "이 파일을 가진 노드가 응답하지 않습니다. 잠시 후 다시 시도하세요.").WithHeader("Retry-After", "10")
		}
		f, err = os.Open(s.blobPath(accountID, o.Hash))
	}
	if err != nil {
		return nil, nil, err
	}
	return o, f, nil
}

func (s *Service) Delete(accountID, bucketName, key string) error {
	b, err := s.bucket(accountID, bucketName)
	if err != nil {
		return err
	}
	if err := checkKey(key); err != nil {
		return err
	}
	o, err := s.store.GetObject(b.ID, key)
	if err != nil {
		return err
	}
	if o == nil {
		return apierr.New(404, "not_found", "파일이 없습니다.")
	}
	if _, err := s.store.DeleteObject(b.ID, key, accountID); err != nil {
		return err
	}
	s.dropBlobIfUnused(accountID, o.Hash)
	return nil
}

// List returns objects in key order and, when more remain, the key to pass as after.
func (s *Service) List(accountID, bucketName, prefix, after string, limit int) ([]control.Object, string, error) {
	b, err := s.bucket(accountID, bucketName)
	if err != nil {
		return nil, "", err
	}
	if limit < 1 || limit > listMax {
		limit = listMax
	}
	rows, err := s.store.ListObjects(b.ID, prefix, after, limit+1)
	if err != nil {
		return nil, "", err
	}
	// 키 순서라서 접두사가 맞지 않는 첫 키부터는 전부 범위 밖이다
	for i, o := range rows {
		if !strings.HasPrefix(o.Key, prefix) {
			rows = rows[:i]
			break
		}
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		next = rows[limit-1].Key
	}
	return rows, next, nil
}

func (s *Service) Bytes(accountID string) (int64, error) { return s.store.StorageBytes(accountID) }

// BucketReplication is how completely each node holds a bucket's files.
type BucketReplication struct {
	Objects int                  `json:"objects"`
	Nodes   []replica.BlobStatus `json:"nodes"`
}

// Replication은 버킷의 파일 내용이 노드마다 빠짐없이 있는지 알려 준다.
func (s *Service) Replication(ctx context.Context, self, accountID, bucketName string) (*BucketReplication, error) {
	b, err := s.bucket(accountID, bucketName)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var hashes []string
	count, after := 0, ""
	for {
		rows, err := s.store.ListObjects(b.ID, "", after, listMax)
		if err != nil {
			return nil, err
		}
		for _, o := range rows {
			count++
			if !seen[o.Hash] {
				seen[o.Hash] = true
				hashes = append(hashes, o.Hash)
			}
		}
		if len(rows) < listMax {
			break
		}
		after = rows[len(rows)-1].Key
	}
	return &BucketReplication{Objects: count, Nodes: s.repl.BlobsStatus(ctx, self, accountID, hashes)}, nil
}
