package database

import (
	"io"
	"log"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/listen"
)

// Relay는 MariaDB 클라이언트의 접속을 받아 지금 주 노드의 MariaDB로 그대로 잇는다.
// MariaDB의 프로토콜은 읽지 않고 바이트만 옮긴다. 로그인과 권한은 MariaDB가 맡는다.
// 어느 노드의 중계로 붙어도 주 노드에 닿으므로, 클라이언트는 주 노드가 어디인지 몰라도 된다.
type Relay struct {
	addr   net.Addr // 듣는 주소. 포트를 다시 열어도 같다
	target func() (addr string, epoch uint64)
	slots  chan struct{}
	opt    RelayOptions

	mu    sync.Mutex
	ln    net.Listener // 끊기면 새로 연 것으로 바뀐다
	conns map[*relayConn]struct{}
	uses  map[netip.Addr]*relayUse // 주소별로 지금 열린 연결과 이번 분에 새로 연 횟수

	stop chan struct{}
	wg   sync.WaitGroup
}

type relayConn struct {
	client, server net.Conn
	epoch          uint64
	once           sync.Once
}

func (c *relayConn) close() {
	c.once.Do(func() {
		c.client.Close()
		c.server.Close()
	})
}

type relayUse struct {
	open   int
	minute int64 // 세고 있는 분 (유닉스 시각 / 60)
	opened int   // 그 분에 새로 연 횟수
}

// RelayOptions는 중계가 받는 접속의 상한과, 막을 주소를 묻는 길이다.
// 중계는 로그인이 됐는지 알 수 없다 (암호화된 바이트만 옮긴다). 그래서 여기서는 주소별로 수만 세고,
// 로그인 실패를 세어 막는 일은 MariaDB의 기록을 읽는 쪽이 한다 (Blocked로 알려 준다).
type RelayOptions struct {
	Max       int // 동시에 잇는 연결 전체의 상한
	PerIP     int // 한 주소가 동시에 열 수 있는 연결. 0이면 세지 않는다
	PerMinute int // 한 주소가 1분에 새로 열 수 있는 연결. 0이면 세지 않는다
	// Blocked가 참을 돌려주는 주소의 접속은 바로 닫는다.
	Blocked func(netip.Addr) bool
	// Note는 접속을 받지 않은 까닭을 알린다: "direct_blocked", "direct_too_fast", "direct_too_many".
	Note func(kind string, ip netip.Addr)
}

const relayDialTimeout = 3 * time.Second

// StartRelay는 addr에서 접속을 받기 시작한다. target은 이을 곳과 그 세대를 알려 준다.
// 상한을 넘는 접속은 바로 닫는다.
func StartRelay(addr string, target func() (string, uint64), opt RelayOptions) (*Relay, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	if opt.Max <= 0 {
		opt.Max = 64
	}
	r := &Relay{ln: ln, addr: ln.Addr(), target: target, opt: opt, slots: make(chan struct{}, opt.Max), conns: map[*relayConn]struct{}{},
		uses: map[netip.Addr]*relayUse{}, stop: make(chan struct{})}
	r.wg.Add(2)
	go r.accept()
	go r.watch()
	return r, nil
}

// Conns는 지금 이어져 있는 접속의 수다.
func (r *Relay) Conns() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.conns)
}

// Addr는 중계가 듣는 주소다.
func (r *Relay) Addr() net.Addr { return r.addr }

// Close는 접속을 그만 받고 이어 둔 연결을 모두 닫는다.
func (r *Relay) Close() {
	close(r.stop)
	r.mu.Lock()
	r.ln.Close()
	for c := range r.conns {
		c.close()
	}
	r.mu.Unlock()
	r.wg.Wait()
}

// reopen은 끊긴 포트를 같은 주소로 다시 연다. 주소가 아직 기기에 없으면 실패하고, 부른 쪽이 잠시 뒤에 다시 부른다.
func (r *Relay) reopen() (net.Listener, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	select {
	case <-r.stop:
		return nil, net.ErrClosed
	default:
	}
	r.ln.Close()
	ln, err := net.Listen("tcp", r.addr.String())
	if err != nil {
		return nil, err
	}
	r.ln = ln
	return ln, nil
}

func (r *Relay) accept() {
	defer r.wg.Done()
	ln, lost := r.ln, false
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-r.stop:
				return
			default:
			}
			if !listen.Dead(err) {
				log.Printf("mariadb 중계: 접속을 받지 못했습니다: %v", err)
				time.Sleep(100 * time.Millisecond)
				continue
			}
			if !lost {
				lost = true
				log.Printf("mariadb 중계: 포트가 끊겼습니다. 다시 엽니다: %v", err)
			}
			if fresh, err := r.reopen(); err == nil {
				ln, lost = fresh, false
				log.Printf("mariadb 중계: 포트를 다시 열었습니다 (%s)", r.addr)
				continue
			}
			select {
			case <-r.stop:
				return
			case <-time.After(time.Second):
			}
			continue
		}
		ip := addrOf(conn.RemoteAddr())
		if why := r.admit(ip); why != "" {
			conn.Close()
			if r.opt.Note != nil {
				r.opt.Note(why, ip)
			}
			continue
		}
		select {
		case r.slots <- struct{}{}:
		default:
			conn.Close() // 동시 연결이 너무 많다
			r.release(ip)
			continue
		}
		r.wg.Add(1)
		go r.serve(conn, ip)
	}
}

func addrOf(a net.Addr) netip.Addr {
	if t, ok := a.(*net.TCPAddr); ok {
		if ip, ok := netip.AddrFromSlice(t.IP); ok {
			return ip.Unmap()
		}
	}
	return netip.Addr{}
}

// admit은 이 주소의 접속을 받아도 되는지 본다. 받으면 ""를 돌려주고 열린 수를 하나 올린다.
func (r *Relay) admit(ip netip.Addr) string {
	if r.opt.Blocked != nil && r.opt.Blocked(ip) {
		return "direct_blocked"
	}
	now := time.Now().Unix() / 60
	r.mu.Lock()
	defer r.mu.Unlock()
	u := r.uses[ip]
	if u == nil {
		u = &relayUse{}
		r.uses[ip] = u
	}
	if u.minute != now {
		u.minute, u.opened = now, 0
	}
	if r.opt.PerMinute > 0 && u.opened >= r.opt.PerMinute {
		return "direct_too_fast"
	}
	if r.opt.PerIP > 0 && u.open >= r.opt.PerIP {
		return "direct_too_many"
	}
	u.opened++
	u.open++
	return ""
}

func (r *Relay) release(ip netip.Addr) {
	r.mu.Lock()
	if u := r.uses[ip]; u != nil {
		u.open--
	}
	r.mu.Unlock()
}

// proxyHeader는 MariaDB에 클라이언트의 진짜 주소를 알려 주는 줄이다 (PROXY 프로토콜 1판).
// 이것이 없으면 MariaDB에는 모든 접속이 중계의 주소에서 온 것으로 보여, 누가 로그인에 실패했는지 남지 않는다.
func proxyHeader(client, server net.Addr) string {
	c, cok := client.(*net.TCPAddr)
	s, sok := server.(*net.TCPAddr)
	if !cok || !sok {
		return "PROXY UNKNOWN\r\n"
	}
	ca, sa := addrOf(c), addrOf(s)
	if !ca.IsValid() || !sa.IsValid() {
		return "PROXY UNKNOWN\r\n"
	}
	family := "TCP4"
	if !ca.Is4() || !sa.Is4() {
		// 한쪽이라도 IPv6이면 둘 다 IPv6 꼴로 적는다
		family, ca, sa = "TCP6", netip.AddrFrom16(ca.As16()), netip.AddrFrom16(sa.As16())
	}
	return "PROXY " + family + " " + ca.String() + " " + sa.String() + " " + strconv.Itoa(c.Port) + " " + strconv.Itoa(s.Port) + "\r\n"
}

func (r *Relay) serve(client net.Conn, ip netip.Addr) {
	defer r.wg.Done()
	defer func() { <-r.slots }()
	defer r.release(ip)
	addr, epoch := r.target()
	if addr == "" {
		client.Close() // 주 노드를 아직 모른다
		return
	}
	server, err := net.DialTimeout("tcp", addr, relayDialTimeout)
	if err != nil {
		client.Close()
		return
	}
	_ = server.SetWriteDeadline(time.Now().Add(relayDialTimeout))
	if _, err := io.WriteString(server, proxyHeader(client.RemoteAddr(), server.RemoteAddr())); err != nil {
		client.Close()
		server.Close()
		return
	}
	_ = server.SetWriteDeadline(time.Time{})
	c := &relayConn{client: client, server: server, epoch: epoch}
	r.mu.Lock()
	select {
	case <-r.stop:
		r.mu.Unlock()
		c.close()
		return
	default:
	}
	r.conns[c] = struct{}{}
	r.mu.Unlock()

	done := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		done <- struct{}{}
	}
	go pipe(server, client)
	go pipe(client, server)
	<-done // 한쪽이 끝나면 둘 다 닫는다. MariaDB 프로토콜에는 한쪽만 닫힌 상태가 쓸모없다
	c.close()
	<-done

	r.mu.Lock()
	delete(r.conns, c)
	r.mu.Unlock()
}

// watch는 주 노드가 바뀌면 옛 주 노드로 이은 연결을 닫는다.
// 옛 주 노드가 전원이 꺼진 경우 그대로 두면 클라이언트가 TCP 시간 초과까지 기다린다.
// 닫힌 연결을 본 클라이언트(커넥션 풀)는 다시 붙고, 그때는 새 주 노드로 이어진다.
func (r *Relay) watch() {
	defer r.wg.Done()
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-t.C:
		}
		_, epoch := r.target()
		now := time.Now().Unix() / 60
		r.mu.Lock()
		for c := range r.conns {
			if c.epoch != epoch {
				c.close()
			}
		}
		for ip, u := range r.uses { // 쓰지 않는 주소의 기록을 치운다
			if u.open <= 0 && u.minute != now {
				delete(r.uses, ip)
			}
		}
		r.mu.Unlock()
	}
}
