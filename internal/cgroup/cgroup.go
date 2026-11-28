// Package cgroup 은 cgroup v2 로 컨테이너의 리소스를 제한한다.
//
// 네임스페이스가 "무엇이 보이는가"를 나눈다면, cgroup 은 "얼마나 쓸 수 있는가"를 나눈다.
// 특별한 시스템 콜이 있는 게 아니라 /sys/fs/cgroup 밑에 디렉터리를 만들고 파일에 값을 쓰는 게 전부다.
package cgroup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	root   = "/sys/fs/cgroup"
	parent = "mango" // /sys/fs/cgroup/mango/<컨테이너 ID>
)

// Limits 에서 0 은 "제한 없음"이다.
type Limits struct {
	MemoryBytes int64   // memory.max
	CPUs        float64 // cpu.max (1.5 = 코어 1.5개 분량)
	PidsMax     int64   // pids.max
}

func (l Limits) IsZero() bool { return l == Limits{} }

// Available 은 이 호스트가 cgroup v2 (unified hierarchy) 인지 본다.
func Available() bool {
	_, err := os.Stat(filepath.Join(root, "cgroup.controllers"))
	return err == nil
}

type Group struct{ path string }

// Create 는 컨테이너용 cgroup 을 만들고 제한 값을 써 넣는다.
func Create(id string, l Limits) (*Group, error) {
	if !Available() {
		return nil, errors.New("cgroup v2 가 아님 (/sys/fs/cgroup/cgroup.controllers 없음)")
	}
	base := filepath.Join(root, parent)
	if err := os.MkdirAll(base, 0o755); err != nil {
		return nil, err
	}
	// 자식 cgroup 에서 컨트롤러를 쓰려면 부모의 cgroup.subtree_control 에 켜 줘야 한다.
	// 하나라도 실패하면 write 전체가 실패하므로 컨트롤러별로 따로 쓴다.
	for _, dir := range []string{root, base} {
		for _, c := range []string{"cpu", "memory", "pids"} {
			_ = os.WriteFile(filepath.Join(dir, "cgroup.subtree_control"), []byte("+"+c), 0o644)
		}
	}
	g := &Group{path: filepath.Join(base, id)}
	if err := os.Mkdir(g.path, 0o755); err != nil && !os.IsExist(err) {
		return nil, err
	}
	set := func(file, value string) error {
		if err := os.WriteFile(filepath.Join(g.path, file), []byte(value), 0o644); err != nil {
			return fmt.Errorf("cgroup %s=%s: %w", file, value, err)
		}
		return nil
	}
	if l.MemoryBytes > 0 {
		if err := set("memory.max", strconv.FormatInt(l.MemoryBytes, 10)); err != nil {
			g.Remove()
			return nil, err
		}
		// 스왑으로 도망가지 못하게 한다. 스왑 컨트롤러가 없는 커널이면 파일이 없으니 무시.
		_ = set("memory.swap.max", "0")
	}
	if l.CPUs > 0 {
		// "quota period": 100ms 주기마다 quota 마이크로초만큼만 CPU 를 쓸 수 있다.
		const period = 100000
		if err := set("cpu.max", fmt.Sprintf("%d %d", int64(l.CPUs*period), period)); err != nil {
			g.Remove()
			return nil, err
		}
	}
	if l.PidsMax > 0 {
		if err := set("pids.max", strconv.FormatInt(l.PidsMax, 10)); err != nil {
			g.Remove()
			return nil, err
		}
	}
	return g, nil
}

func (g *Group) Path() string { return g.path }

// Add 는 프로세스를 이 cgroup 에 넣는다. 이후 그 프로세스가 만드는 자식도 전부 여기 속한다.
func (g *Group) Add(pid int) error {
	return os.WriteFile(filepath.Join(g.path, "cgroup.procs"), []byte(strconv.Itoa(pid)), 0o644)
}

// Kill 은 cgroup 에 속한 프로세스를 전부 SIGKILL 한다. (커널 5.14+)
func (g *Group) Kill() {
	_ = os.WriteFile(filepath.Join(g.path, "cgroup.kill"), []byte("1"), 0o644)
}

// Remove 는 cgroup 디렉터리를 지운다. 안에 프로세스가 남아 있으면 EBUSY 라서 잠깐 기다려 본다.
func (g *Group) Remove() {
	for i := 0; i < 50; i++ {
		err := os.Remove(g.path)
		if err == nil || os.IsNotExist(err) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// OOMKilled 는 memory.events 의 oom_kill 카운터를 본다.
func (g *Group) OOMKilled() bool {
	b, err := os.ReadFile(filepath.Join(g.path, "memory.events"))
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, " "); ok && k == "oom_kill" {
			n, _ := strconv.Atoi(strings.TrimSpace(v))
			return n > 0
		}
	}
	return false
}

// RemoveParent 는 비어 있는 /sys/fs/cgroup/mango 를 지운다.
func RemoveParent() {
	_ = os.Remove(filepath.Join(root, parent))
}
