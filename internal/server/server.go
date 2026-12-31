// Package server is the HTTP API: routing, authentication, limits and usage accounting.
// 실제 일은 각 서비스 패키지에 넘긴다.
package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"hash/fnv"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/cluster"
	"github.com/jeongSeungha/cloudinfra/internal/config"
	"github.com/jeongSeungha/cloudinfra/internal/control"
	"github.com/jeongSeungha/cloudinfra/internal/database"
	"github.com/jeongSeungha/cloudinfra/internal/database/mariadbd"
	"github.com/jeongSeungha/cloudinfra/internal/redundancy/replica"
	"github.com/jeongSeungha/cloudinfra/internal/storage"
)

// relayMax는 직접 접속의 동시 연결 수 상한이다. MariaDB의 max-connections(120) 안에서 서비스가 쓸 몫을 남긴다.
const relayMax = 64

// Options configure an App.
type Options struct {
	DataDir    string
	InviteCode string
	TrustProxy bool
	// Admins는 관리자인 계정의 아이디들이다 (쉼표로 구분, 대소문자를 가리지 않는다).
	Admins string
	Limits config.Limits
	Now    func() time.Time

	// MariaDSN을 주면 MariaDB 엔진을 켠다. 이 노드의 MariaDB에 관리 계정으로 접속하는 주소다.
	MariaDSN string
	// MariaDataDir는 MariaDB의 데이터 폴더다. 비우면 MariaDB에 물어본다.
	MariaDataDir string
	// Engine은 엔진을 정하지 않고 만드는 DB의 엔진이다. 비우면 MariaDB가 켜져 있을 때 mariadb, 아니면 sqlite.
	Engine string
	// MariaPort를 주면 이 노드가 서비스 전용 MariaDB를 직접 띄운다 (DataDir 아래). 여러 노드일 때는 서로 복제한다.
	MariaPort int
	// MariaBin은 mariadbd 등이 있는 폴더다. 비우면 PATH에서 찾는다.
	MariaBin string
	// MariaHost는 다른 노드가 이 노드의 MariaDB에 접속하는 주소다. 비우면 Cluster.APIURL의 주소를 쓴다.
	MariaHost string
	// MariaNoRestart가 참이면 죽은 전용 MariaDB를 다시 띄우지 않는다 (테스트용).
	MariaNoRestart bool
	// MariaTick은 MariaDB의 역할을 맞추는 주기다. 0이면 1초.
	MariaTick time.Duration
	// MariaRelayAddr를 주면 그 주소에서 MariaDB 클라이언트의 접속을 받아 주 노드의 MariaDB로 잇는다 (직접 접속).
	// 서비스 전용 MariaDB(MariaPort)일 때만 쓴다.
	MariaRelayAddr string
	// MariaRelayHost는 사용자에게 알려 주는 직접 접속의 주소다. 비우면 MariaRelayAddr의 주소, 그것이 모든 주소면 요청을 받은 주소.
	MariaRelayHost string
	// MariaTLSCert와 MariaTLSKey는 직접 접속을 암호화할 인증서와 개인 키의 파일이다. 주면 직접 접속 계정은 암호화한 접속만 된다.
	MariaTLSCert, MariaTLSKey string
	// MariaTLSCA는 그 인증서에 서명한 인증 기관의 인증서 파일이다 (자체 인증 기관일 때). 사용자에게 내려 준다.
	MariaTLSCA string
	// MariaGuardEvery는 직접 접속의 제한(복제 대기, 크기)을 살피는 주기다. 0이면 5초.
	MariaGuardEvery time.Duration
	// GuardLoopback이 참이면 이 기기 안에서 온 로그인 실패도 세어 막는다. 테스트에서만 쓴다.
	GuardLoopback bool

	// PairRole은 이중화(노드 2대)일 때 이 노드의 역할이다 (pair.Primary, pair.Standby). 아니면 비운다.
	// Pair가 App을 띄울 때 채운다. 역할이 바뀌면 App을 내리고 새 역할로 다시 띄운다.
	PairRole string

	// Cluster는 이 노드와 클러스터의 구성이다. Dir을 비우면 DataDir 아래에 둔다.
	Cluster cluster.Config
	// ClusterSecret은 노드끼리 요청을 넘길 때 서로를 확인하는 값이다. 여러 대로 묶을 때는 꼭 있어야 한다.
	ClusterSecret string
	// ClusterReady는 다른 노드와 묶이기를 기다리는 시간이다. 0이면 60초.
	ClusterReady time.Duration
	// PrimaryTick은 SQLite 엔진의 주 노드 기록을 확인하는 주기다. 0이면 1초.
	PrimaryTick time.Duration
	// RepairEvery는 복제에서 빠진 것을 찾아 맞추는 주기다. 0이면 15초.
	RepairEvery time.Duration
	// BlobGrace는 가리키는 파일이 없는 내용 조각을 지우기 전에 두는 시간이다. 0이면 10분.
	BlobGrace time.Duration
}

type App struct {
	repl    *replica.Replicator
	opt     Options
	node    *cluster.Node
	maria   *mariadbd.Server // 서비스 전용 MariaDB. 쓰지 않으면 nil
	relay   *database.Relay  // 직접 접속의 중계. 쓰지 않으면 nil
	guard   *guard           // 막은 주소, 로그인 실패 세기, 보안 기록
	closing sync.Once
	peers   *http.Client // 다른 노드로 요청을 넘길 때 쓴다
	store   *control.Store
	dbs     *database.Service
	objects *storage.Service

	requests, signups, logins *window
	started                   time.Time
	localToken                string // 이 기기에서 온 운영자 명령을 알아보는 값 (DATA_DIR/local-token)

	// 아래 둘은 이중화에서 Pair가 바꾼다.
	solo     atomic.Bool // 다른 노드가 꺼져 있다. 복제하지 못해도 쓰기를 받는다
	isolated atomic.Bool // 이 노드가 고립됐거나 물러나는 중이다. 읽기만 받는다
}

// others는 이 노드 말고 데이터를 함께 갖는 노드의 수다.
func (o *Options) others() int {
	if o.PairRole != "" {
		return 1 // 합의 저장소의 구성은 역할마다 다르지만 데이터는 늘 두 노드가 갖는다
	}
	return strings.Count(o.Cluster.Members, ",")
}

func New(opt Options) (*App, error) {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Cluster.Dir == "" {
		opt.Cluster.Dir = filepath.Join(opt.DataDir, "consensus")
	}
	if opt.ClusterReady == 0 {
		opt.ClusterReady = time.Minute
	}
	if opt.MariaRelayAddr != "" && opt.MariaPort == 0 {
		return nil, errors.New("MARIADB_RELAY_PORT에는 MARIADB_PORT(서비스 전용 MariaDB)가 필요합니다")
	}
	if (opt.MariaTLSCert == "") != (opt.MariaTLSKey == "") {
		return nil, errors.New("MARIADB_TLS_CERT와 MARIADB_TLS_KEY는 함께 줘야 합니다")
	}
	if opt.MariaTLSCert != "" {
		if opt.MariaRelayAddr == "" {
			return nil, errors.New("MARIADB_TLS_CERT에는 MARIADB_RELAY_PORT(직접 접속)가 필요합니다")
		}
		pair, err := tls.LoadX509KeyPair(opt.MariaTLSCert, opt.MariaTLSKey)
		if err != nil {
			return nil, errors.New("직접 접속의 인증서를 읽지 못했습니다: " + err.Error())
		}
		if leaf, err := x509.ParseCertificate(pair.Certificate[0]); err == nil {
			log.Printf("직접 접속의 인증서는 %s까지입니다", leaf.NotAfter.Local().Format("2006-01-02"))
		}
	}
	if opt.MariaTLSCA != "" {
		if opt.MariaTLSCert == "" {
			return nil, errors.New("MARIADB_TLS_CA에는 MARIADB_TLS_CERT가 필요합니다")
		}
		if _, err := caPEM(opt.MariaTLSCA); err != nil {
			return nil, err
		}
	}
	if opt.others() > 0 && opt.ClusterSecret == "" {
		return nil, errors.New("여러 노드로 묶을 때는 CLUSTER_SECRET이 필요합니다")
	}
	if err := leftPair(opt); err != nil {
		return nil, err
	}
	node, err := cluster.Start(opt.Cluster, opt.ClusterReady)
	if err != nil {
		return nil, err
	}
	store := control.Open(node.Client, node.Name())
	closeAll := func() { store.Close(); node.Close() }
	dbs, err := database.New(store, opt.DataDir, opt.Limits, opt.Now)
	if err != nil {
		closeAll()
		return nil, err
	}
	switch opt.Engine {
	case "", database.SQLite, database.MariaDB:
	default:
		closeAll()
		return nil, errors.New("DB_ENGINE은 sqlite 또는 mariadb여야 합니다")
	}
	if opt.MariaPort > 0 && opt.MariaDSN != "" {
		closeAll()
		return nil, errors.New("MARIADB_PORT와 MARIADB_DSN은 함께 쓸 수 없습니다")
	}
	peers := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 8, IdleConnTimeout: time.Minute, ResponseHeaderTimeout: 30 * time.Second}}
	var mariaSrv *mariadbd.Server
	var leader func() string
	var relay *database.Relay
	app := &App{}
	app.opt = opt
	app.guard = newGuard(store, &app.opt)
	{
		inner := closeAll
		closeAll = func() { app.guard.close(); inner() }
	}
	if opt.MariaPort > 0 {
		others := opt.others()
		host := opt.MariaHost
		if host == "" {
			host = "127.0.0.1"
			if u, err := url.Parse(opt.Cluster.APIURL); err == nil && u.Hostname() != "" && others > 0 {
				host = u.Hostname()
			}
		}
		id := fnv.New32a()
		id.Write([]byte(node.Name()))
		srv, err := mariadbd.Start(mariadbd.Options{
			Dir: filepath.Join(opt.DataDir, "mariadb"), Bin: opt.MariaBin, Bind: host, Port: opt.MariaPort,
			ServerID: id.Sum32()%4000000000 + 1, Repl: others > 0,
			TLSCert: opt.MariaTLSCert, TLSKey: opt.MariaTLSKey,
			ProxyFrom: proxyFrom(opt.MariaRelayAddr),
		})
		if err != nil {
			closeAll()
			return nil, err
		}
		maria, err := database.OpenManagedMaria(srv, database.MariaCluster{
			Store: store, Peers: &mariaPeers{node: node, client: peers, secret: opt.ClusterSecret}, Host: host, Secret: opt.ClusterSecret, Others: others, Tick: opt.MariaTick,
			Pair: opt.PairRole, NoRestart: opt.MariaNoRestart,
		})
		if err != nil {
			srv.Stop()
			closeAll()
			return nil, err
		}
		mariaSrv = srv
		leader = maria.Primary // SQLite 엔진의 DB도 MariaDB의 주 노드를 따른다
		dbs.UseMaria(maria, opt.Engine != database.SQLite)
		if opt.MariaTLSCert != "" {
			maria.UseTLS(opt.MariaTLSCert)
		}
		if opt.MariaRelayAddr != "" {
			maria.WatchDenied(app.guard.denied)
		}
		dbs.Guard(opt.MariaGuardEvery)
		closeAll = func() { app.guard.close(); dbs.Close(); srv.Stop(); store.Close(); node.Close() }
		if opt.MariaRelayAddr != "" {
			r, err := database.StartRelay(opt.MariaRelayAddr, maria.Target, database.RelayOptions{
				Max: relayMax, PerIP: opt.Limits.DirectConnsPerIP, PerMinute: opt.Limits.DirectConnsPerMinute,
				Blocked: func(ip netip.Addr) bool { return app.guard.blocked(ip, true) },
				Note:    func(kind string, ip netip.Addr) { app.guard.note(kind, ip.String(), "") },
			})
			if err != nil {
				closeAll()
				return nil, errors.New("MariaDB 직접 접속의 포트를 열지 못했습니다: " + err.Error())
			}
			relay = r
			closeAll = func() {
				r.Close()
				app.guard.close()
				dbs.Close()
				srv.Stop()
				store.Close()
				node.Close()
			}
		}
	} else if opt.MariaDSN != "" {
		maria, err := database.OpenMaria(opt.MariaDSN, opt.MariaDataDir)
		if err != nil {
			closeAll()
			return nil, err
		}
		dbs.UseMaria(maria, opt.Engine != database.SQLite)
		closeAll = func() { app.guard.close(); dbs.Close(); store.Close(); node.Close() }
		if opt.others() > 0 {
			log.Printf("주의: MARIADB_DSN으로 붙인 MariaDB는 다른 노드에 복제하지 않습니다. 복제하려면 MARIADB_PORT로 서비스 전용 MariaDB를 씁니다.")
		}
	} else if opt.Engine == database.MariaDB {
		closeAll()
		return nil, errors.New("DB_ENGINE=mariadb에는 MARIADB_PORT 또는 MARIADB_DSN이 필요합니다")
	}
	objs, err := storage.New(store, opt.DataDir, opt.Limits, opt.Now)
	if err != nil {
		closeAll()
		return nil, err
	}
	repl := replica.New(replica.Options{
		DataDir: opt.DataDir, Self: node.Name(), Secret: opt.ClusterSecret, Others: opt.others(), Solo: app.solo.Load,
		Store: store, Client: peers, LockDB: dbs.Lock, Interval: opt.RepairEvery, BlobGrace: opt.BlobGrace,
		Leader: leader, Pair: opt.PairRole, PrimaryTick: opt.PrimaryTick,
		Peers: func(ctx context.Context) ([]replica.Peer, error) {
			members, err := node.Members(ctx)
			if err != nil {
				return nil, err
			}
			var out []replica.Peer
			for _, m := range members {
				if !m.Self {
					out = append(out, replica.Peer{Name: m.Name, URL: m.APIURL, Alive: m.Alive})
				}
			}
			return out, nil
		},
	})
	dbs.SetReplicator(repl)
	objs.SetReplicator(repl)
	app.started = time.Now()
	app.opt, app.node, app.store, app.dbs, app.objects, app.repl = opt, node, store, dbs, objs, repl
	app.peers, app.maria, app.relay = peers, mariaSrv, relay
	app.requests = newWindow(opt.Limits.RequestsPerMinute, time.Minute, opt.Now)
	app.signups = newWindow(opt.Limits.SignupsPerHour, time.Hour, opt.Now)
	app.logins = newWindow(opt.Limits.LoginFailsPer10Min, 10*time.Minute, opt.Now)
	app.writeLocalToken()
	return app, nil
}

// Broken은 듣던 포트가 끊겨 이 App을 내리고 다시 띄워야 할 때 닫힌다.
func (a *App) Broken() <-chan struct{} { return a.node.Broken() }

// Close는 서버를 내린다. 여러 번 불러도 된다.
func (a *App) Close() (err error) {
	a.closing.Do(func() {
		if a.relay != nil {
			a.relay.Close()
		}
		a.guard.close()
		a.repl.Close()
		a.dbs.Close()
		if a.maria != nil {
			a.maria.Stop()
		}
		err = a.store.Close()
		a.node.Close()
	})
	return err
}

// caPEM은 인증 기관의 인증서 파일을 읽는다. 인증서만 들어 있어야 한다 (개인 키를 잘못 줘서 내려 주는 일이 없게).
func caPEM(file string) ([]byte, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, errors.New("인증 기관의 인증서를 읽지 못했습니다: " + err.Error())
	}
	rest := raw
	n := 0
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, errors.New("MARIADB_TLS_CA의 파일에 인증서가 아닌 것이 들어 있습니다: " + block.Type)
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return nil, errors.New("인증 기관의 인증서를 읽지 못했습니다: " + err.Error())
		}
		n++
	}
	if n == 0 {
		return nil, errors.New("MARIADB_TLS_CA의 파일에 인증서가 없습니다")
	}
	return raw, nil
}

// proxyFrom은 MariaDB가 PROXY 프로토콜의 머리줄을 받아 줄 주소들이다. 직접 접속을 받을 때만 켠다.
// 중계는 어느 노드에나 있고 주 노드의 MariaDB로 잇기 때문에 모든 노드의 주소에서 받아야 한다. 노드의 주소를
// 일일이 적지 않고 모두 받는다: 이 MariaDB의 포트는 이 기기(노드가 여럿이면 노드끼리의 망)에서만 닿는다.
func proxyFrom(relayAddr string) string {
	if relayAddr == "" {
		return ""
	}
	return "*"
}
