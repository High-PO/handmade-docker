// Package network 는 컨테이너 네트워크의 "호스트 쪽 절반"을 맡는다.
//
//	[컨테이너 netns]  eth0 ── veth ──┐
//	[컨테이너 netns]  eth0 ── veth ──┼── mango0 (bridge, 10.99.0.1) ── NAT ── 호스트 NIC ── 인터넷
//
// 일부러 netlink 를 직접 쓰지 않고 ip / iptables 명령을 그대로 부른다.
// 손으로 칠 때와 코드가 1:1 로 대응되게 하려는 것.
package network

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
)

const (
	Bridge  = "mango0"
	Gateway = "10.99.0.1"
	Subnet  = "10.99.0.0/24"
	prefix  = "/24"
)

func run(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// SetupBridge 는 브리지와 NAT 규칙을 준비한다. 여러 번 불러도 된다.
func SetupBridge() error {
	if _, err := net.InterfaceByName(Bridge); err != nil {
		if err := run("ip", "link", "add", Bridge, "type", "bridge"); err != nil {
			return err
		}
		if err := run("ip", "addr", "add", Gateway+prefix, "dev", Bridge); err != nil {
			return err
		}
	}
	if err := run("ip", "link", "set", Bridge, "up"); err != nil {
		return err
	}
	// 호스트가 라우터 노릇을 해야 컨테이너 패킷이 밖으로 나간다.
	if err := os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0o644); err != nil {
		return fmt.Errorf("ip_forward 켜기 실패: %w", err)
	}
	rules := [][]string{
		// 컨테이너 대역에서 나가는 패킷의 출발지 주소를 호스트 주소로 바꾼다. (SNAT)
		{"-t", "nat", "POSTROUTING", "-s", Subnet, "!", "-o", Bridge, "-j", "MASQUERADE"},
		// docker 가 깔린 호스트는 FORWARD 기본 정책이 DROP 이라 명시적으로 열어 준다.
		{"FORWARD", "-i", Bridge, "-j", "ACCEPT"},
		{"FORWARD", "-o", Bridge, "-j", "ACCEPT"},
	}
	for _, r := range rules {
		if err := ensureRule(r); err != nil {
			return err
		}
	}
	return nil
}

// ensureRule 은 규칙이 없을 때만 넣는다. (iptables -C 로 확인 후 -I)
func ensureRule(rule []string) error {
	var table, rest []string
	if rule[0] == "-t" {
		table, rest = rule[:2], rule[2:]
	} else {
		rest = rule
	}
	check := append(append(append([]string{}, table...), "-C"), rest...)
	if exec.Command("iptables", check...).Run() == nil {
		return nil
	}
	insert := append(append(append([]string{}, table...), "-I"), rest...)
	return run("iptables", insert...)
}

// TeardownBridge 는 SetupBridge 가 만든 것을 지운다.
func TeardownBridge() {
	for _, r := range [][]string{
		{"-t", "nat", "-D", "POSTROUTING", "-s", Subnet, "!", "-o", Bridge, "-j", "MASQUERADE"},
		{"-D", "FORWARD", "-i", Bridge, "-j", "ACCEPT"},
		{"-D", "FORWARD", "-o", Bridge, "-j", "ACCEPT"},
	} {
		_ = exec.Command("iptables", r...).Run()
	}
	_ = exec.Command("ip", "link", "del", Bridge).Run()
}

// Attach 는 veth 쌍을 만들어 한쪽은 브리지에 꽂고, 다른 쪽은 pid 의 네트워크 네임스페이스로 보낸다.
// 돌려주는 peer 이름을 컨테이너 안쪽(mango init)이 eth0 로 바꿔서 쓴다.
func Attach(id string, pid int) (host, peer string, err error) {
	host, peer = Names(id)
	if err = run("ip", "link", "add", host, "type", "veth", "peer", "name", peer); err != nil {
		return "", "", err
	}
	for _, args := range [][]string{
		{"link", "set", host, "master", Bridge},
		{"link", "set", host, "up"},
		{"link", "set", peer, "netns", fmt.Sprint(pid)},
	} {
		if err = run("ip", args...); err != nil {
			Detach(host)
			return "", "", err
		}
	}
	return host, peer, nil
}

// Detach 는 호스트 쪽 veth 를 지운다. 컨테이너 netns 가 사라지면 커널이 알아서 지우지만 혹시 몰라서.
func Detach(host string) {
	if host != "" {
		_ = exec.Command("ip", "link", "del", host).Run()
	}
}

// IPAM 은 10.99.0.2 ~ 10.99.0.254 를 순서대로 나눠 주는 아주 단순한 주소 관리자다.
type IPAM struct {
	mu   sync.Mutex
	used map[int]bool
}

func NewIPAM() *IPAM { return &IPAM{used: map[int]bool{}} }

func (p *IPAM) Allocate() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := 2; i < 255; i++ {
		if !p.used[i] {
			p.used[i] = true
			return fmt.Sprintf("10.99.0.%d", i), nil
		}
	}
	return "", fmt.Errorf("남은 IP 가 없음 (%s)", Subnet)
}

func (p *IPAM) Release(ip string) {
	var n int
	if _, err := fmt.Sscanf(ip, "10.99.0.%d", &n); err != nil {
		return
	}
	p.mu.Lock()
	delete(p.used, n)
	p.mu.Unlock()
}

// CIDR 은 "10.99.0.2" → "10.99.0.2/24"
func CIDR(ip string) string { return ip + prefix }

// HostDNS 는 컨테이너에 넣어 줄 네임서버 목록을 고른다.
// 호스트 resolv.conf 가 127.0.0.53 (systemd-resolved) 같은 루프백이면
// 컨테이너 안에서는 닿지 않으므로 공개 DNS 로 대체한다.
func HostDNS() []string {
	var out []string
	for _, path := range []string{"/run/systemd/resolve/resolv.conf", "/etc/resolv.conf"} {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) >= 2 && f[0] == "nameserver" {
				if ip := net.ParseIP(f[1]); ip != nil && !ip.IsLoopback() && ip.To4() != nil {
					out = append(out, f[1])
				}
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return []string{"1.1.1.1", "8.8.8.8"}
}

// Names 는 컨테이너 ID 로부터 veth 양쪽 끝의 이름을 정한다. 인터페이스 이름은 15자 제한이 있다.
func Names(id string) (host, peer string) {
	if len(id) > 8 {
		id = id[:8]
	}
	return "veth" + id, "vp" + id
}
