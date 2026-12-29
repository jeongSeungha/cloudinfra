// Package config holds the service limits and the process settings.
package config

import (
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

const MB = 1024 * 1024

// Limits are the per-account quotas and the per-request caps.
// 기본값은 임시 값이다. 폰의 남은 저장 공간을 확인한 뒤 정한다 (docs/design.md 5.4).
type Limits struct {
	DatabasesPerAccount int
	DatabaseBytes       int64
	StorageBytes        int64
	ObjectBytes         int64
	BucketsPerAccount   int
	KeysPerAccount      int
	RequestsPerMinute   int
	QueryTimeout        time.Duration
	QueryRows           int
	QueryResultBytes    int64
	BatchStatements     int
	// QueryHeapBytes는 SQLite 전체(모든 연결 합계)의 메모리 상한이다. 프로세스 단위로만 걸 수 있다.
	QueryHeapBytes     int64
	ValueBytes         int
	JSONBodyBytes      int64
	SignupsPerHour     int
	LoginFailsPer10Min int
	ConcurrentQueries  int
	// 아래 둘은 MariaDB 엔진의 DB에 MariaDB 클라이언트로 직접 붙은 연결에 건다.
	// DirectStatementTime은 한 문장의 실행 시간 상한이다 (DB 전용 계정의 MAX_STATEMENT_TIME, 초 단위로 내림).
	DirectStatementTime time.Duration
	// DirectAckWait는 쓰기가 복제본의 답을 기다릴 수 있는 시간이다. 넘으면 서비스가 그 연결을 끊는다.
	DirectAckWait time.Duration
	// 아래는 직접 접속을 받는 중계의 주소별 제한이다.
	DirectConnsPerIP     int           // 한 주소가 동시에 열 수 있는 연결
	DirectConnsPerMinute int           // 한 주소가 1분에 새로 열 수 있는 연결
	DirectFails          int           // 이 횟수만큼 로그인에 실패한 주소는 막는다
	DirectFailWindow     time.Duration // 실패를 세는 시간
	DirectBan            time.Duration // 막아 두는 시간
}

func DefaultLimits() Limits {
	return Limits{
		DatabasesPerAccount: 3,
		DatabaseBytes:       100 * MB,
		StorageBytes:        1024 * MB,
		ObjectBytes:         50 * MB,
		BucketsPerAccount:   10,
		KeysPerAccount:      10,
		RequestsPerMinute:   120,
		QueryTimeout:        5 * time.Second,
		QueryRows:           1000,
		QueryResultBytes:    4 * MB,
		BatchStatements:     100,
		QueryHeapBytes:      256 * MB,
		ValueBytes:          16 * MB,
		JSONBodyBytes:       1 * MB,
		SignupsPerHour:      5,
		LoginFailsPer10Min:  10,
		ConcurrentQueries:   4,
		DirectStatementTime: 30 * time.Second,
		DirectAckWait:       10 * time.Second,

		DirectConnsPerIP:     16,
		DirectConnsPerMinute: 60,
		DirectFails:          10,
		DirectFailWindow:     10 * time.Minute,
		DirectBan:            time.Hour,
	}
}

// Overrides are one account's own quotas. 0은 "기본값을 쓴다"는 뜻이다.
type Overrides struct {
	Databases         int   `json:",omitempty"`
	DatabaseBytes     int64 `json:",omitempty"`
	StorageBytes      int64 `json:",omitempty"`
	RequestsPerMinute int   `json:",omitempty"`
}

// For returns the limits that apply to an account with these overrides.
func (l Limits) For(o Overrides) Limits {
	if o.Databases > 0 {
		l.DatabasesPerAccount = o.Databases
	}
	if o.DatabaseBytes > 0 {
		l.DatabaseBytes = o.DatabaseBytes
	}
	if o.StorageBytes > 0 {
		l.StorageBytes = o.StorageBytes
	}
	if o.RequestsPerMinute > 0 {
		l.RequestsPerMinute = o.RequestsPerMinute
	}
	return l
}

// Config is what the process reads from its environment.
type Config struct {
	Addr       string
	DataDir    string
	InviteCode string
	TrustProxy bool
	Admins     string // ADMIN_NAMES: 관리자인 계정의 아이디들 (쉼표로 구분). 모든 노드에 같은 값을 준다

	// MariaDB 엔진. MARIADB_PORT를 주면 서비스가 전용 MariaDB를 직접 띄우고, 여러 노드일 때는 서로 복제한다.
	MariaPort int    // MARIADB_PORT: 전용 MariaDB가 듣는 포트
	MariaBin  string // MARIADB_BIN: mariadbd가 있는 폴더. 비우면 PATH에서 찾는다
	MariaHost string // MARIADB_HOST: 다른 노드가 이 노드의 MariaDB에 접속하는 주소. 비우면 NODE_URL의 주소
	// MARIADB_RELAY_PORT를 주면 HOST의 그 포트에서 MariaDB 클라이언트의 접속을 받아 주 노드의 MariaDB로 이어 준다.
	// 듣는 주소는 MARIADB_RELAY_BIND로 따로 줄 수 있다 (서비스는 127.0.0.1에서 프록시 뒤에 두고 중계만 내부망에 열 때).
	RelayAddr string // HOST:MARIADB_RELAY_PORT. 포트가 없으면 비어 있다 (직접 접속을 받지 않는다)
	// MARIADB_TLS_CERT, MARIADB_TLS_KEY: 직접 접속을 암호화할 인증서(중간 인증서 포함)와 개인 키의 파일. 절대 경로로 준다
	MariaTLSCert, MariaTLSKey string
	// MARIADB_TLS_CA: 위 인증서에 서명한 인증 기관의 인증서 파일. 자체 인증 기관을 쓸 때 준다. 사용자가 내려받아 접속 도구에 넣는다
	MariaTLSCA string
	RelayHost  string // MARIADB_RELAY_HOST: 사용자에게 알려 주는 접속 주소. 비우면 HOST, HOST가 모든 주소(0.0.0.0)면 요청을 받은 주소
	// MARIADB_DSN은 이미 떠 있는 MariaDB에 접속해 쓴다 (복제하지 않는다). 둘 다 없으면 SQLite 엔진만 쓴다.
	MariaDSN     string // MARIADB_DSN: 이 노드의 MariaDB에 관리 계정으로 접속하는 주소. 예: "svc:<비밀번호>@tcp(127.0.0.1:3306)/"
	MariaDataDir string // MARIADB_DATADIR: MariaDB의 데이터 폴더. 비우면 MariaDB에 물어본다
	Engine       string // DB_ENGINE: 엔진을 정하지 않고 만드는 DB의 엔진. 비우면 MariaDB가 켜져 있을 때 mariadb, 아니면 sqlite

	// 아래는 클러스터 설정이다. 아무것도 주지 않으면 혼자 도는 클러스터가 된다.
	NodeName      string // NODE_NAME
	PeerURL       string // PEER_URL: 다른 노드가 이 노드의 합의 저장소에 접속하는 주소
	ClientURL     string // CONSENSUS_CLIENT_URL: 합의 저장소의 클라이언트 주소 (이 프로세스만 쓴다)
	Members       string // CLUSTER: "n1=http://…,n2=http://…,n3=http://…"
	APIURL        string // NODE_URL: 다른 노드가 요청을 넘길 때 쓰는 이 노드의 API 주소
	ClusterSecret string // CLUSTER_SECRET: 노드끼리 서로를 확인하는 값

	// 아래는 이중화(CLUSTER에 노드가 2개일 때)에서만 쓴다.
	PairNodeURL     string // PAIR_NODE_URL: 다른 노드의 API 주소 (그 노드의 NODE_URL). 꼭 있어야 한다
	PairHotline     string // PAIR_HOTLINE: 핫라인의 대역 (예: 10.0.0.0/24). 평소의 길과 다른 길에 잡힌 대역. 비우면 쓰지 않는다
	PairHotlinePort int    // PAIR_HOTLINE_PORT: 핫라인에서 상태를 묻는 포트. 비우면 7303
	PairWitness     string // PAIR_WITNESS: 두 노드가 함께 보는 기기의 주소 "ip:port" (보통 공유기). 비우면 확인하지 않는다
	PairFailAfter   int    // PAIR_FAIL_AFTER: 다른 노드가 이만큼(초) 응답하지 않으면 꺼졌다고 본다. 비우면 10
	PairManual      bool   // PAIR_AUTO=0: 주 노드가 죽어도 스스로 승격하지 않는다
}

// Pair는 이중화로 띄워야 하는지다 (CLUSTER에 노드가 정확히 2개).
func (c Config) Pair() bool { return strings.Count(c.Members, ",") == 1 }

func port(v string) int {
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 65535 {
		return 0
	}
	return n
}

// relayAddr는 중계가 듣는 주소다. 포트가 없거나 잘못됐으면 ""다.
func relayAddr(host, p string) string {
	n := port(p)
	if n == 0 {
		return ""
	}
	return net.JoinHostPort(host, strconv.Itoa(n))
}

func seconds(v string) int {
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 3600 {
		return 0
	}
	return n
}

func FromEnv() Config {
	get := func(k, d string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return d
	}
	return Config{
		Addr:       get("HOST", "127.0.0.1") + ":" + get("PORT", "7300"),
		DataDir:    get("DATA_DIR", "data"),
		InviteCode: os.Getenv("INVITE_CODE"),
		TrustProxy: os.Getenv("TRUST_PROXY") == "1",
		Admins:     os.Getenv("ADMIN_NAMES"),

		MariaPort:    port(os.Getenv("MARIADB_PORT")),
		MariaBin:     os.Getenv("MARIADB_BIN"),
		MariaHost:    os.Getenv("MARIADB_HOST"),
		RelayAddr:    relayAddr(get("MARIADB_RELAY_BIND", get("HOST", "127.0.0.1")), os.Getenv("MARIADB_RELAY_PORT")),
		RelayHost:    os.Getenv("MARIADB_RELAY_HOST"),
		MariaTLSCert: os.Getenv("MARIADB_TLS_CERT"),
		MariaTLSKey:  os.Getenv("MARIADB_TLS_KEY"),
		MariaTLSCA:   os.Getenv("MARIADB_TLS_CA"),
		MariaDSN:     os.Getenv("MARIADB_DSN"),
		MariaDataDir: os.Getenv("MARIADB_DATADIR"),
		Engine:       os.Getenv("DB_ENGINE"),

		NodeName:      get("NODE_NAME", "n1"),
		PeerURL:       get("PEER_URL", "http://127.0.0.1:7301"),
		ClientURL:     get("CONSENSUS_CLIENT_URL", "http://127.0.0.1:7302"),
		Members:       os.Getenv("CLUSTER"),
		APIURL:        get("NODE_URL", "http://"+get("HOST", "127.0.0.1")+":"+get("PORT", "7300")),
		ClusterSecret: os.Getenv("CLUSTER_SECRET"),

		PairNodeURL:     os.Getenv("PAIR_NODE_URL"),
		PairHotline:     os.Getenv("PAIR_HOTLINE"),
		PairHotlinePort: port(os.Getenv("PAIR_HOTLINE_PORT")),
		PairWitness:     os.Getenv("PAIR_WITNESS"),
		PairFailAfter:   seconds(os.Getenv("PAIR_FAIL_AFTER")),
		PairManual:      os.Getenv("PAIR_AUTO") == "0",
	}
}
