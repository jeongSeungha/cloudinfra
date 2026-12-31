// Package cluster runs the consensus store (etcd) inside this process and keeps the node registered.
//
// 합의 저장소는 3대가 과반수로 동의한 내용만 저장한다. 계정, 키, "무엇이 어느 노드에 있는지"처럼
// 작고 틀리면 안 되는 정보만 여기에 둔다 (docs/design.md 3절).
package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/etcdutl/v3/snapshot"
	"go.etcd.io/etcd/server/v3/embed"
	"go.etcd.io/etcd/server/v3/etcdserver/api/v3client"
	"go.uber.org/zap"

	"github.com/jeongSeungha/cloudinfra/internal/listen"
	"github.com/jeongSeungha/cloudinfra/internal/version"
)

const (
	nodesPrefix = "/nodes/"
	// 이 시간 동안 갱신이 없으면 그 노드는 죽은 것으로 본다.
	aliveTTL = 5
)

// Config describes this node and the cluster it belongs to.
type Config struct {
	Name      string // 노드 이름. 클러스터 안에서 겹치지 않아야 한다
	Dir       string // 합의 저장소의 데이터 폴더
	PeerURL   string // 다른 노드가 이 노드의 합의 저장소에 접속하는 주소
	ClientURL string // 합의 저장소의 클라이언트 주소. 이 프로세스만 쓰므로 127.0.0.1로 둔다
	Members   string // "n1=http://…,n2=http://…" 형식의 전체 구성. 비우면 혼자 도는 클러스터다
	APIURL    string // 다른 노드가 요청을 넘길 때 쓰는 이 노드의 API 주소

	// 아래 둘은 이중화(노드 2대)에서만 쓴다. 3대 이상에서는 비워 둔다.
	// Existing이 참이면 이미 있는 클러스터에 붙는다 (대기 노드). 주 노드가 먼저 AddLearner로 이 노드를 넣어 두어야 한다.
	Existing bool
	// Token은 클러스터를 구분하는 값이다. 비우면 "cloudinfra"다. 이어받아 새로 만든 클러스터는 다른 값을 써서 옛 클러스터와 섞이지 않게 한다.
	Token string

	// 0이면 기본값(100ms, 1000ms)을 쓴다. 테스트에서 줄인다.
	TickMs, ElectionMs uint
	Quiet              bool // 합의 저장소의 로그를 버린다
}

// Member is one node as the cluster sees it.
type Member struct {
	Name    string `json:"name"`
	Alive   bool   `json:"alive"`
	Leader  bool   `json:"leader"`
	Self    bool   `json:"self"`
	Version string `json:"version,omitempty"` // 살아 있는 노드가 등록한 프로그램 버전. 버전을 등록하지 않는 옛 노드는 비어 있다
	APIURL  string `json:"-"`
}

type Node struct {
	cfg    Config
	etcd   *embed.Etcd
	Client *clientv3.Client
	stop   context.CancelFunc
	done   chan struct{}
	halt   sync.Once
	broken chan struct{} // 포트가 끊겨 다시 띄워야 하면 닫힌다
}

type registration struct {
	API     string `json:"api"`
	Started int64  `json:"started"`
	Version string `json:"version,omitempty"`
}

// Start runs the consensus store and blocks until the cluster has a leader.
// 3대 구성에서는 2대 이상이 떠야 돌아온다.
func Start(cfg Config, ready time.Duration) (*Node, error) {
	if cfg.Name == "" || strings.ContainsAny(cfg.Name, "/=, ") {
		return nil, fmt.Errorf("cluster: bad node name %q", cfg.Name)
	}
	peer, err := url.Parse(cfg.PeerURL)
	if err != nil || peer.Host == "" {
		return nil, fmt.Errorf("cluster: bad peer url %q", cfg.PeerURL)
	}
	client, err := url.Parse(cfg.ClientURL)
	if err != nil || client.Host == "" {
		return nil, fmt.Errorf("cluster: bad client url %q", cfg.ClientURL)
	}
	if cfg.Members == "" {
		cfg.Members = cfg.Name + "=" + cfg.PeerURL
	}

	ec := embed.NewConfig()
	ec.Name = cfg.Name
	ec.Dir = filepath.Join(cfg.Dir)
	ec.ListenPeerUrls, ec.AdvertisePeerUrls = []url.URL{*peer}, []url.URL{*peer}
	ec.ListenClientUrls, ec.AdvertiseClientUrls = []url.URL{*client}, []url.URL{*client}
	ec.InitialCluster = cfg.Members
	ec.InitialClusterToken = "cloudinfra"
	if cfg.Token != "" {
		ec.InitialClusterToken = cfg.Token
	}
	if cfg.Existing {
		ec.ClusterState = embed.ClusterStateFlagExisting
	}
	ec.LogLevel = "error"
	if cfg.Quiet {
		ec.LogOutputs = []string{"/dev/null"}
	}
	if cfg.TickMs > 0 {
		ec.TickMs = cfg.TickMs
	}
	if cfg.ElectionMs > 0 {
		ec.ElectionMs = cfg.ElectionMs
	}

	e, err := embed.StartEtcd(ec)
	if err != nil {
		return nil, fmt.Errorf("cluster: %w", err)
	}
	select {
	case <-e.Server.ReadyNotify():
	case err := <-e.Err():
		e.Close()
		return nil, fmt.Errorf("cluster: %w", err)
	case <-time.After(ready):
		e.Close()
		return nil, fmt.Errorf("cluster: 다른 노드와 %s 안에 묶이지 못했습니다 (과반수가 떠 있어야 합니다. 이중화의 대기 노드라면 주 노드가 떠 있어야 합니다)", ready)
	}

	ctx, stop := context.WithCancel(context.Background())
	n := &Node{cfg: cfg, etcd: e, Client: v3client.New(e.Server), stop: stop, done: make(chan struct{}), broken: make(chan struct{})}
	go n.keepRegistered(ctx)
	go n.watchPorts(ctx, peer.Hostname())
	return n, nil
}

func (n *Node) Name() string { return n.cfg.Name }

// Broken은 합의 저장소의 포트가 끊겨 이 노드를 다시 띄워야 할 때 닫힌다. etcd는 끊긴 포트를 스스로 다시 열지 않는다.
func (n *Node) Broken() <-chan struct{} { return n.broken }

// watchPorts는 etcd가 포트에서 접속을 받지 못하게 됐다고 알리는지 지켜본다. 그 포트의 주소가 기기에 없는 동안에는
// 다시 띄워도 뜨지 못하므로, 주소가 돌아온 뒤에 알린다.
func (n *Node) watchPorts(ctx context.Context, host string) {
	select {
	case <-ctx.Done():
		return
	case err, ok := <-n.etcd.Err():
		if !ok || ctx.Err() != nil {
			return
		}
		log.Printf("합의 저장소의 포트가 끊겼습니다: %v", err)
	}
	for !listen.Here(host) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
	close(n.broken)
}

// keepRegistered는 "살아 있음" 키를 유지한다. 키에는 수명이 있어서, 이 프로세스가 죽거나
// 과반수와 끊기면 저절로 사라진다. 다시 붙으면 새로 등록한다.
func (n *Node) keepRegistered(ctx context.Context) {
	defer close(n.done)
	value, _ := json.Marshal(registration{API: n.cfg.APIURL, Started: time.Now().UnixMilli(), Version: version.String()})
	for ctx.Err() == nil {
		func() {
			c, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			lease, err := n.Client.Grant(c, aliveTTL)
			if err != nil {
				return
			}
			if _, err := n.Client.Put(c, nodesPrefix+n.cfg.Name, string(value), clientv3.WithLease(lease.ID)); err != nil {
				return
			}
			alive, err := n.Client.KeepAlive(ctx, lease.ID)
			if err != nil {
				return
			}
			for range alive { // 수명이 끝나거나 ctx가 끝나면 채널이 닫힌다
			}
		}()
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

// Close는 등록을 지우고 합의 저장소를 내린다.
// Halt는 합의 저장소를 바로 내린다. 기다리던 요청은 오류로 끝난다. 그 뒤에 Close를 불러야 한다.
func (n *Node) Halt() { n.halt.Do(n.etcd.Close) }

func (n *Node) Close() {
	n.stop()
	<-n.done
	c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_, _ = n.Client.Delete(c, nodesPrefix+n.cfg.Name)
	cancel()
	n.Client.Close()
	n.Halt()
}

// Members lists every configured node and whether it is alive right now.
func (n *Node) Members(ctx context.Context) ([]Member, error) {
	alive, err := n.Client.Get(ctx, nodesPrefix, clientv3.WithPrefix())
	if err != nil {
		return nil, err
	}
	regs := map[string]registration{}
	for _, kv := range alive.Kvs {
		var r registration
		_ = json.Unmarshal(kv.Value, &r)
		regs[strings.TrimPrefix(string(kv.Key), nodesPrefix)] = r
	}
	leader := n.etcd.Server.Leader()
	var out []Member
	for _, m := range n.etcd.Server.Cluster().Members() {
		r, ok := regs[m.Name]
		out = append(out, Member{Name: m.Name, Alive: ok, Leader: m.ID == leader, Self: m.Name == n.cfg.Name, Version: r.Version, APIURL: r.API})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// APIURL returns where to send a request for another node, or "" if that node is not alive.
func (n *Node) APIURL(ctx context.Context, name string) (string, error) {
	res, err := n.Client.Get(ctx, nodesPrefix+name)
	if err != nil || len(res.Kvs) == 0 {
		return "", err
	}
	var r registration
	_ = json.Unmarshal(res.Kvs[0].Value, &r)
	return r.API, nil
}

// ── 이중화 (노드 2대) ─────────────────────────────────────
//
// 주 노드 한 대만 투표하고 대기 노드는 사본만 받는다 (etcd의 learner). 대기 노드는 투표하지 않으므로 꺼져도
// 주 노드가 멈추지 않고, 스스로 리더가 될 수도 없다. 주 노드가 죽으면 대기 노드는 Restore로 자기 사본을
// 혼자 투표하는 새 클러스터로 바꿔서 이어받는다.

// IsLearner는 이 노드가 투표하지 않고 사본만 받는 구성원인지다.
func (n *Node) IsLearner() bool { return n.etcd.Server.IsLearner() }

// SyncPeerURL은 합의 저장소에 적힌 이 노드의 주소를 설정의 PeerURL로 맞춘다. 주소는 저장소를 처음 만들 때 적히고,
// 그 뒤에는 설정을 바꿔 다시 띄워도 그대로다. 혼자 돌던 노드(127.0.0.1)를 묶으면 다른 노드가 옛 주소를 받아
// 붙지 못하므로, 주 노드가 다른 노드를 받기 전에 부른다.
func (n *Node) SyncPeerURL(ctx context.Context) error {
	list, err := n.Client.MemberList(ctx)
	if err != nil {
		return err
	}
	self := uint64(n.etcd.Server.MemberID())
	for _, m := range list.Members {
		if m.ID != self || (len(m.PeerURLs) == 1 && m.PeerURLs[0] == n.cfg.PeerURL) {
			continue
		}
		if _, err := n.Client.MemberUpdate(ctx, self, []string{n.cfg.PeerURL}); err != nil {
			return err
		}
		log.Printf("합의 저장소에 적힌 이 노드의 주소를 바꿨습니다: %s → %s", strings.Join(m.PeerURLs, ","), n.cfg.PeerURL)
	}
	return nil
}

// AddLearner는 다른 노드를 사본만 받는 구성원으로 넣는다. 같은 이름이나 주소로 남아 있는 옛 구성원은 먼저 뺀다
// (데이터를 지우고 다시 붙는 노드는 새 구성원이어야 한다). 주 노드에서 부른다.
func (n *Node) AddLearner(ctx context.Context, name, peerURL string) error {
	list, err := n.Client.MemberList(ctx)
	if err != nil {
		return err
	}
	self := uint64(n.etcd.Server.MemberID())
	for _, m := range list.Members {
		same := m.Name == name
		for _, u := range m.PeerURLs {
			same = same || u == peerURL
		}
		if !same {
			continue
		}
		if m.ID == self {
			return fmt.Errorf("cluster: %s는 이 노드 자신입니다", name)
		}
		if _, err := n.Client.MemberRemove(ctx, m.ID); err != nil {
			return err
		}
	}
	_, err = n.Client.MemberAddAsLearner(ctx, []string{peerURL})
	return err
}

func snapshotFile(dir string) string { return filepath.Join(dir, "member", "snap", "db") }

// HasData는 dir에 합의 저장소의 데이터가 있는지다.
func HasData(dir string) bool {
	_, err := os.Stat(snapshotFile(dir))
	return err == nil
}

// Restore는 dir에 있는 사본을 name 혼자 투표하는 새 클러스터로 바꾼다. 내용(계정, 키, 목록)은 그대로 남는다.
// 합의 저장소가 내려가 있을 때 부른다. 옛 폴더는 keep으로 옮겨 둔다.
func Restore(dir, name, peerURL, token, keep string) error {
	if !HasData(dir) {
		return errors.New("cluster: 이어받을 사본이 없습니다")
	}
	fresh := dir + ".restore"
	if err := os.RemoveAll(fresh); err != nil {
		return err
	}
	err := snapshot.NewV3(zap.NewNop()).Restore(snapshot.RestoreConfig{
		SnapshotPath: snapshotFile(dir), Name: name, OutputDataDir: fresh,
		PeerURLs: []string{peerURL}, InitialCluster: name + "=" + peerURL, InitialClusterToken: token,
		// 사본은 내보낸 스냅샷이 아니라 쓰던 파일이라 무결성 값이 붙어 있지 않다
		SkipHashCheck: true,
	})
	if err != nil {
		os.RemoveAll(fresh)
		return fmt.Errorf("cluster: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(keep), 0o700); err != nil {
		return err
	}
	if err := os.Rename(dir, keep); err != nil {
		return err
	}
	return os.Rename(fresh, dir)
}
