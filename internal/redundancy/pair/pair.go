// Package pair holds the pieces two-node operation (이중화) needs besides the consensus store:
// the role this node remembers, how it asks the other node what it is, and how it tells
// "the other node is dead" from "the path between us is cut".
//
// 노드가 둘이면 과반수를 만들 수 없다. 그래서 한 노드(주 노드)만 합의 저장소에서 투표하고, 다른 노드(대기 노드)는
// 사본만 받는다. 누가 주 노드인지는 합의 저장소가 아니라 각 노드의 파일(pair.json)과 서로에게 묻는 것으로 정한다.
// 설계는 docs/design.md 7절 "이중화"에 있다.
package pair

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	Primary = "primary" // 합의 저장소에서 혼자 투표하고 쓰기를 받는다
	Standby = "standby" // 사본만 받는다. 주 노드가 죽으면 이어받는다

	// HopHeader는 노드끼리의 요청에 붙이는 머리말이다. 값은 클러스터의 비밀 값이다.
	HopHeader = "X-Cloudinfra-Hop"
	// StatusPath는 다른 노드가 이 노드의 상태를 묻는 주소다. 핫라인으로도 같은 주소를 쓴다.
	StatusPath = "/internal/pair/status"
)

// State는 이 노드가 기억하는 자기 역할이다. 데이터 폴더의 pair.json에 둔다.
type State struct {
	Role string `json:"role"` // Primary, Standby. 아직 정해지지 않았으면 ""
	// Generation은 주 노드가 바뀔 때마다 1씩 커진다. 두 노드가 모두 주 노드라고 할 때 큰 쪽이 맞다.
	Generation uint64 `json:"generation"`
	// PeerHotline은 다른 노드가 마지막으로 알려 준 핫라인 주소다 ("ip:port").
	PeerHotline string `json:"peerHotline,omitempty"`
}

func file(dataDir string) string { return filepath.Join(dataDir, "pair.json") }

// Load는 저장된 역할을 읽는다. 파일이 없으면 빈 State를 돌려준다.
func Load(dataDir string) (State, error) {
	var s State
	b, err := os.ReadFile(file(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

// Save는 역할을 파일에 적는다. 쓰다가 꺼져도 옛 내용이나 새 내용 가운데 하나가 남는다.
func Save(dataDir string, s State) error {
	b, _ := json.Marshal(s)
	tmp := file(dataDir) + ".tmp"
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, file(dataDir))
}

// Status는 노드가 서로에게 알려 주는 상태다.
type Status struct {
	Name       string `json:"name"`
	Role       string `json:"role"`
	Generation uint64 `json:"generation"`
	// Serving은 서비스가 떠서 요청을 받고 있는지다. 역할을 바꾸는 중에는 거짓이다.
	Serving bool `json:"serving"`
	// Hotline은 이 노드의 핫라인 주소다 ("ip:port"). 핫라인을 쓰지 않거나 그 대역의 주소가 없으면 ""다.
	Hotline string `json:"hotline,omitempty"`
}

// Ask는 base 주소의 노드에게 상태를 묻는다. 답이 온전하지 않으면 오류다.
func Ask(ctx context.Context, client *http.Client, base, secret string) (*Status, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", base+StatusPath, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(HopHeader, secret)
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, errors.New("pair: " + res.Status)
	}
	var st Status
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&st); err != nil {
		return nil, err
	}
	if st.Name == "" {
		return nil, errors.New("pair: empty status")
	}
	return &st, nil
}

// Reachable은 addr("ip:port")의 기기에 닿는지 본다. 공유기처럼 두 노드가 함께 보는 기기에 쓴다.
// 접속이 되거나 그 기기가 접속을 거절하면 닿는 것이다 (거절도 그 기기가 보낸 답이다). 답이 없으면 닿지 않는 것이다.
// 권한이 필요한 ping을 쓰지 않으므로 루팅하지 않은 폰에서도 된다.
func Reachable(ctx context.Context, addr string, timeout time.Duration) bool {
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err == nil {
		conn.Close()
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

// HotlineIP는 이 기기의 주소 가운데 cidr 대역에 드는 것을 돌려준다. 없으면 ""다.
// 핫라인은 평소의 길(Wi-Fi)과 다른 길에 잡힌 대역이다: 서버라면 따로 꽂은 케이블의 대역, 폰이라면 블루투스나
// 핫스팟으로 묶었을 때 생기는 대역. 어느 쪽이든 서비스는 "그 대역에서의 내 주소"만 알면 된다.
func HotlineIP(cidr string) string {
	_, network, err := net.ParseCIDR(cidr)
	if err != nil {
		return ""
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && network.Contains(ipn.IP) {
			return ipn.IP.String()
		}
	}
	return ""
}
