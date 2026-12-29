package replica

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// BlobPath는 storage 패키지가 쓰는 경로와 같아야 한다.
func (r *Replicator) BlobPath(account, hash string) string {
	return filepath.Join(r.opt.DataDir, "blobs", account, hash[:2], hash)
}

func blobURL(account, hash string) string { return "/internal/blob/" + account + "/" + hash }

// PushBlob sends a stored blob to the other nodes. 다른 노드 한 곳 이상이 받아야 nil을 돌려준다.
func (r *Replicator) PushBlob(account, hash string) error {
	if !r.Enabled() {
		return nil
	}
	path := r.BlobPath(account, hash)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	ok := r.each(ctx, func(p Peer) error {
		// 이미 가지고 있으면 내용을 보내지 않는다
		if code, _, err := r.call(ctx, p, "HEAD", blobURL(account, hash), nil); err == nil && code == 200 {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return err
		}
		res, err := r.do(ctx, p, "PUT", blobURL(account, hash), f, info.Size())
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return fmt.Errorf("blob to %s: %d", p.Name, res.StatusCode)
		}
		return nil
	})
	if ok < 1 && !r.alone() {
		return ErrNotReplicated
	}
	return nil
}

// StoreBlob saves a blob another node sent. 내용의 해시가 이름과 다르면 받지 않는다.
func (r *Replicator) StoreBlob(account, hash string, body io.Reader) error {
	if !idRe.MatchString(account) || !hashRe.MatchString(hash) {
		return errors.New("replica: bad blob name")
	}
	dest := r.BlobPath(account, hash)
	if _, err := os.Stat(dest); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".recv-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, h), body)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != hash {
		return errors.New("replica: blob content does not match its name")
	}
	return os.Rename(tmp.Name(), dest)
}

// HasBlob reports whether this node holds the blob.
func (r *Replicator) HasBlob(account, hash string) bool {
	if !idRe.MatchString(account) || !hashRe.MatchString(hash) {
		return false
	}
	_, err := os.Stat(r.BlobPath(account, hash))
	return err == nil
}

// FetchBlob는 이 노드에 없는 조각을 다른 노드에서 받아 온다.
func (r *Replicator) FetchBlob(ctx context.Context, account, hash string) error {
	if !r.Enabled() {
		return os.ErrNotExist
	}
	for _, p := range r.alive(ctx) {
		res, err := r.do(ctx, p, "GET", blobURL(account, hash), nil, 0)
		if err != nil {
			continue
		}
		if res.StatusCode == 200 {
			err = r.StoreBlob(account, hash, res.Body)
		} else {
			err = os.ErrNotExist
		}
		res.Body.Close()
		if err == nil {
			return nil
		}
	}
	return os.ErrNotExist
}

// DropBlob는 가리키는 파일이 없어진 조각을 다른 노드에서도 지우게 한다 (못 지운 것은 그 노드가 나중에 치운다).
func (r *Replicator) DropBlob(account, hash string) {
	if !r.Enabled() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r.each(ctx, func(p Peer) error {
		_, _, err := r.call(ctx, p, "DELETE", blobURL(account, hash), nil)
		return err
	})
}

// RemoveBlobIfUnused는 다른 노드가 지우라고 한 조각을, 정말 가리키는 파일이 없을 때만 지운다.
func (r *Replicator) RemoveBlobIfUnused(account, hash string) {
	if !idRe.MatchString(account) || !hashRe.MatchString(hash) {
		return
	}
	if n, err := r.opt.Store.HashRefs(account, hash); err == nil && n == 0 {
		os.Remove(r.BlobPath(account, hash))
	}
}

// Missing returns which of the hashes this node does not hold.
func (r *Replicator) Missing(account string, hashes []string) []string {
	out := []string{}
	for _, h := range hashes {
		if !r.HasBlob(account, h) {
			out = append(out, h)
		}
	}
	return out
}

// BlobStatus is how many of an account's blobs a node lacks.
type BlobStatus struct {
	Node    string `json:"node"`
	Alive   bool   `json:"alive"`
	Missing *int   `json:"missing"` // 답이 없으면 null
}

// BlobsStatus는 hashes 가운데 노드마다 몇 개가 없는지 알려 준다. 이 노드도 포함한다.
func (r *Replicator) BlobsStatus(ctx context.Context, self, account string, hashes []string) []BlobStatus {
	mine := len(r.Missing(account, hashes))
	out := []BlobStatus{{Node: self, Alive: true, Missing: &mine}}
	if !r.Enabled() {
		return out
	}
	peers, _ := r.opt.Peers(ctx)
	rest := make([]BlobStatus, len(peers))
	body, _ := json.Marshal(map[string]any{"account": account, "hashes": hashes})
	var wg sync.WaitGroup
	for i, p := range peers {
		rest[i] = BlobStatus{Node: p.Name, Alive: p.Alive}
		if !p.Alive || p.URL == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, data, err := r.call(ctx, p, "POST", "/internal/blobs/missing", body)
			var got struct{ Missing []string }
			if err == nil && code == 200 && json.Unmarshal(data, &got) == nil {
				n := len(got.Missing)
				rest[i].Missing = &n
			}
		}()
	}
	wg.Wait()
	return append(out, rest...)
}

func (r *Replicator) repairBlobs() {
	refs, err := r.opt.Store.AllHashRefs()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	for key := range refs {
		if r.stopping() {
			return
		}
		account, hash, _ := strings.Cut(key, "/")
		if idRe.MatchString(account) && hashRe.MatchString(hash) && !r.HasBlob(account, hash) {
			if err := r.FetchBlob(ctx, account, hash); err != nil {
				log.Printf("replica: blob %s/%s…: no node has it", account, hash[:12])
			}
		}
	}
	// 가리키는 파일이 없는 조각을 지운다. 방금 올린 조각은 아직 목록에 없을 수 있어 얼마간 둔다.
	files, _ := filepath.Glob(filepath.Join(r.opt.DataDir, "blobs", "*", "*", "*"))
	for _, f := range files {
		hash, account := filepath.Base(f), filepath.Base(filepath.Dir(filepath.Dir(f)))
		if !hashRe.MatchString(hash) || refs[account+"/"+hash] {
			continue
		}
		if info, err := os.Stat(f); err == nil && time.Since(info.ModTime()) > r.opt.BlobGrace {
			if n, err := r.opt.Store.HashRefs(account, hash); err == nil && n == 0 {
				os.Remove(f)
			}
		}
	}
}
