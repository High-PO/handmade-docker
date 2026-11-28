package network

import (
	"io"
	"net"
)

// PortProxy 는 `docker run -p 8080:80` 을 흉내 낸다.
// 진짜 docker 는 iptables DNAT + docker-proxy 를 같이 쓰는데, 여기서는 docker-proxy 처럼
// 호스트 포트에서 받은 TCP 연결을 컨테이너 IP 로 그대로 이어 주기만 한다.
type PortProxy struct{ ln net.Listener }

func StartPortProxy(hostAddr, containerAddr string) (*PortProxy, error) {
	ln, err := net.Listen("tcp", hostAddr)
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go pipe(c, containerAddr)
		}
	}()
	return &PortProxy{ln: ln}, nil
}

func pipe(client net.Conn, target string) {
	defer client.Close()
	backend, err := net.Dial("tcp", target)
	if err != nil {
		return
	}
	defer backend.Close()
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		io.Copy(dst, src)
		if t, ok := dst.(*net.TCPConn); ok {
			t.CloseWrite()
		}
		done <- struct{}{}
	}
	go cp(backend, client)
	go cp(client, backend)
	<-done
	<-done
}

func (p *PortProxy) Close() { p.ln.Close() }
