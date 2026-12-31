package server

import (
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/redundancy/pair"
)

// 듣던 포트를 시스템이 끊었을 때 스스로 다시 여는지의 테스트다. Android는 Wi-Fi의 주소가 사라지면 그 주소에 묶인
// 소켓을 끊는다. 프로세스는 살아 있는데 accept가 "invalid argument"로 실패하고, 새 접속은 거절당한다.
// Linux에서 듣는 소켓에 shutdown을 부르면 같은 상태가 된다.

const (
	sysPidfdOpen  = 434
	sysPidfdGetfd = 438
)

// breakPort는 addr에서 듣는 소켓을 끊는다. 이 프로세스와 그 자식(mariadbd)의 것을 찾는다.
func breakPort(t *testing.T, addr string) {
	t.Helper()
	_, portText, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portText)
	self := os.Getpid()
	pids := []int{self}
	kids, _ := filepath.Glob("/proc/self/task/*/children")
	for _, f := range kids {
		raw, _ := os.ReadFile(f)
		for _, s := range strings.Fields(string(raw)) {
			if pid, err := strconv.Atoi(s); err == nil {
				pids = append(pids, pid)
			}
		}
	}
	for _, pid := range pids {
		pidfd, _, e := syscall.Syscall(sysPidfdOpen, uintptr(pid), 0, 0)
		if e != 0 {
			continue
		}
		fds, _ := os.ReadDir("/proc/" + strconv.Itoa(pid) + "/fd")
		for _, f := range fds {
			n, _ := strconv.Atoi(f.Name())
			fd, _, e := syscall.Syscall(sysPidfdGetfd, pidfd, uintptr(n), 0)
			if e == syscall.EPERM {
				syscall.Close(int(pidfd))
				t.Skip("다른 프로세스의 소켓을 끊을 권한이 없어 건너뜁니다")
			}
			if e != 0 {
				continue
			}
			if listensOn(int(fd), port) {
				err := syscall.Shutdown(int(fd), syscall.SHUT_RDWR)
				syscall.Close(int(fd))
				syscall.Close(int(pidfd))
				if err != nil {
					t.Fatalf("shutdown %s: %v", addr, err)
				}
				return
			}
			syscall.Close(int(fd))
		}
		syscall.Close(int(pidfd))
	}
	t.Fatalf("%s에서 듣는 소켓을 찾지 못했습니다", addr)
}

func listensOn(fd, port int) bool {
	if on, err := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_ACCEPTCONN); err != nil || on == 0 {
		return false
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		return false
	}
	switch a := sa.(type) {
	case *syscall.SockaddrInet4:
		return a.Port == port
	case *syscall.SockaddrInet6:
		return a.Port == port
	}
	return false
}

func hostOf(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host
}

func dials(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func TestPairReopensTheConsensusPort(t *testing.T) {
	a, b := startPair(t, nil)
	key := a.signup("kim")
	id := a.newDB(key, "shop")
	want(t, a.sql(key, id, "CREATE TABLE t(x)").status, 200, "create table")
	want(t, a.sql(key, id, "INSERT INTO t VALUES (1)").status, 200, "insert")

	for _, n := range []*pnode{a, b} {
		addr := hostOf(t, n.opt.Cluster.PeerURL)
		breakPort(t, addr)
		want(t, dials(addr), false, "port is refused after the break")
		eventually(t, 30*time.Second, n.opt.Cluster.Name+" opens the consensus port again", func() bool { return dials(addr) })
		// 역할은 바뀌지 않는다
		eventually(t, 30*time.Second, "both nodes serve in their old roles", func() bool {
			return a.is(pair.Primary, 1) && b.is(pair.Standby, 1)
		})
		okSoon(t, "write after the port is back", func() response { return a.sql(key, id, "INSERT INTO t VALUES (2)") })
	}
	r := okSoon(t, "read through the standby", func() response { return b.sql(key, id, "SELECT count(*) FROM t") })
	want(t, r.rows()[0][0], any(float64(3)), "rows")
}

func TestPairReopensTheHotline(t *testing.T) {
	a, _ := startPair(t, func(o *Options, po *PairOptions) { po.Hotline, po.HotlinePort = "127.0.0.0/8", -1 })
	eventually(t, 10*time.Second, "hotline is up", func() bool { return a.status().Hotline != "" })
	old := a.status().Hotline
	breakPort(t, old)
	eventually(t, 10*time.Second, "hotline is opened again", func() bool {
		now := a.status().Hotline
		return now != "" && now != old && dials(now)
	})
}

func TestMariaPortIsReopened(t *testing.T) {
	s := start(t, managed(t))
	key := s.signup("kim")
	id := s.call("POST", "/v1/databases", key, M{"name": "shop"}).json["id"].(string)
	want(t, s.sql(key, id, "CREATE TABLE item (id INT PRIMARY KEY)").status, 200, "create table")
	want(t, s.sql(key, id, "INSERT INTO item VALUES (1)").status, 200, "insert")

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(s.one.maria.Port()))
	breakPort(t, addr)
	want(t, dials(addr), false, "port is refused after the break")
	want(t, s.one.maria.Alive(), true, "the process is still alive")
	until(t, "MariaDB listens again", 60*time.Second, func() bool { return dials(addr) })
	until(t, "MariaDB takes writes again", 60*time.Second, func() bool {
		return s.sql(key, id, "INSERT INTO item VALUES (2)").status == 200
	})
	want(t, s.scalar(key, id, "SELECT COUNT(*) FROM item"), 2, "rows after the port is back")
}

func TestRelayPortIsReopened(t *testing.T) {
	s := start(t, withRelay(t))
	addr := s.one.relay.Addr().String()
	want(t, dials(addr), true, "relay is up")
	breakPort(t, addr)
	until(t, "the relay listens again on the same address", 10*time.Second, func() bool { return dials(addr) })
	want(t, s.one.relay.Addr().String(), addr, "address")
}

// 이중화가 아닌 노드는 스스로 다시 띄우지 못한다. 프로그램이 끝나고 서비스 관리자가 다시 띄우게 알린다.
func TestLostConsensusPortIsReported(t *testing.T) {
	var peer string
	s := start(t, func(o *Options) { peer = o.Cluster.PeerURL })
	select {
	case <-s.one.Broken():
		t.Fatal("reported before the break")
	default:
	}
	breakPort(t, hostOf(t, peer))
	select {
	case <-s.one.Broken():
	case <-time.After(10 * time.Second):
		t.Fatal("the lost port was not reported")
	}
}
