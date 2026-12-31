// Package listen은 듣던 포트가 끊겼는지, 다시 열 수 있는지를 알아본다.
//
// 특정 주소(예: Wi-Fi의 주소)에 묶어 듣는 소켓은 그 주소가 사라질 때 시스템이 끊을 수 있다. 그러면 프로세스는
// 살아 있는데 accept가 "invalid argument"로 계속 실패하고, 주소가 돌아와도 저절로 낫지 않는다. 소켓을 새로 열어야 한다.
package listen

import (
	"errors"
	"net"
	"syscall"
)

// Dead는 err가 듣는 소켓 자체가 끊겨서 난 accept 오류인지다. 파일 수가 모자란 것처럼 저절로 풀리는 오류는 아니다.
func Dead(err error) bool {
	return errors.Is(err, syscall.EINVAL) || errors.Is(err, net.ErrClosed)
}

// Here는 이 기기에 지금 host라는 주소가 있어서 거기서 들을 수 있는지다.
func Here(host string) bool { return Free(net.JoinHostPort(host, "0")) }

// Free는 addr가 이 기기의 주소인데 거기서 아무도 듣지 않는지다. 접속해 보지 않고 잠깐 들어 보아 확인하므로,
// 듣고 있는 프로그램의 기록에 아무것도 남지 않는다.
func Free(addr string) bool {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return false
	}
	ln.Close()
	return true
}
