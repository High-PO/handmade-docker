// Package daemon 은 dockerd 역할을 한다.
//
// 유닉스 소켓에서 Docker Engine API (HTTP) 를 받아서, internal/container 로 컨테이너를 띄운다.
// 진짜 docker 는 dockerd → containerd → containerd-shim → runc 로 일을 넘기지만,
// 여기서는 데몬이 컨테이너 프로세스의 부모 노릇까지 전부 한다. (shim 이 없다)
// 그래서 데몬이 죽으면 컨테이너도 같이 정리한다.
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/High-PO/handmade-docker/internal/cgroup"
	"github.com/High-PO/handmade-docker/internal/image"
	"github.com/High-PO/handmade-docker/internal/network"
)

type Options struct {
	Root       string // 이미지·컨테이너를 쌓아 두는 디렉터리
	Socket     string // docker CLI 가 붙을 유닉스 소켓
	APIVersion string // /_ping 으로 알려 줄 Docker Engine API 버전
	Version    string
}

type Daemon struct {
	opts   Options
	images *image.Store
	ipam   *network.IPAM

	mu         sync.Mutex
	containers map[string]*Container

	bridgeOnce sync.Once
	bridgeErr  error
}

func New(opts Options) (*Daemon, error) {
	if os.Geteuid() != 0 {
		return nil, errors.New("root 로 실행해야 함 (네임스페이스·마운트·cgroup 을 만지기 때문)")
	}
	if err := os.MkdirAll(filepath.Join(opts.Root, "containers"), 0o700); err != nil {
		return nil, err
	}
	store, err := image.NewStore(opts.Root)
	if err != nil {
		return nil, err
	}
	d := &Daemon{
		opts:       opts,
		images:     store,
		ipam:       network.NewIPAM(),
		containers: map[string]*Container{},
	}
	d.restore()
	return d, nil
}

// restore 는 지난번 실행 때 남은 컨테이너 기록을 읽어 온다.
// shim 이 없어서 데몬이 꺼지면 컨테이너도 살아남지 못한다. running 으로 남은 기록은 exited 로 고친다.
func (d *Daemon) restore() {
	entries, _ := os.ReadDir(filepath.Join(d.opts.Root, "containers"))
	for _, e := range entries {
		dir := filepath.Join(d.opts.Root, "containers", e.Name())
		b, err := os.ReadFile(filepath.Join(dir, "container.json"))
		if err != nil {
			continue
		}
		c := &Container{}
		if err := json.Unmarshal(b, c); err != nil || c.ID == "" {
			log.Printf("컨테이너 기록을 읽지 못함: %s: %v", dir, err)
			continue
		}
		c.init(d, dir)
		if c.State.Status == statusRunning {
			if cgroup.Available() {
				if g, err := cgroup.Create(c.ID, cgroup.Limits{}); err == nil {
					g.Kill()
					g.Remove()
				}
			}
			c.State.Status = statusExited
			c.State.Pid = 0
			c.State.ExitCode = 255
			c.State.Error = "데몬이 꺼지면서 같이 종료됨"
			c.State.FinishedAt = time.Now().UTC()
			c.save()
		}
		if c.State.Status != statusCreated {
			close(c.done)
		}
		d.containers[c.ID] = c
	}
}

// Serve 는 소켓을 열고 요청을 받는다. ctx 가 끝나면 컨테이너를 정리하고 돌아온다.
func (d *Daemon) Serve(ctx context.Context) error {
	os.Remove(d.opts.Socket)
	ln, err := net.Listen("unix", d.opts.Socket)
	if err != nil {
		return err
	}
	os.Chmod(d.opts.Socket, 0o660)
	defer os.Remove(d.opts.Socket)

	srv := &http.Server{Handler: d.handler()}
	go func() {
		<-ctx.Done()
		log.Printf("종료 중: 실행 중인 컨테이너를 정리합니다")
		d.killAll()
		srv.Close()
	}()
	log.Printf("mango %s: %s 에서 대기 중 (Docker API %s, 저장소 %s)", d.opts.Version, d.opts.Socket, d.opts.APIVersion, d.opts.Root)
	if !cgroup.Available() {
		log.Printf("경고: cgroup v2 가 아니라서 리소스 제한(-m, --cpus, --pids-limit)은 쓸 수 없습니다")
	}
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (d *Daemon) killAll() {
	d.mu.Lock()
	list := make([]*Container, 0, len(d.containers))
	for _, c := range d.containers {
		list = append(list, c)
	}
	d.mu.Unlock()
	for _, c := range list {
		c.mu.Lock()
		running, pid, done := c.State.Status == statusRunning, c.State.Pid, c.done
		c.mu.Unlock()
		if running {
			syscall.Kill(pid, syscall.SIGKILL)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
			}
		}
	}
}

func (d *Daemon) ensureBridge() error {
	d.bridgeOnce.Do(func() { d.bridgeErr = network.SetupBridge() })
	return d.bridgeErr
}

// find 는 전체 ID, ID 앞부분, 이름 중 무엇으로든 컨테이너를 찾는다.
func (d *Daemon) find(ref string) (*Container, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	ref = strings.TrimPrefix(ref, "/")
	if c, ok := d.containers[ref]; ok {
		return c, nil
	}
	var match *Container
	for _, c := range d.containers {
		if c.Name == ref {
			return c, nil
		}
		if strings.HasPrefix(c.ID, ref) {
			if match != nil {
				return nil, &apiError{http.StatusConflict, fmt.Sprintf("multiple containers match prefix %q", ref)}
			}
			match = c
		}
	}
	if match == nil {
		return nil, &apiError{http.StatusNotFound, "No such container: " + ref}
	}
	return match, nil
}

// apiError 는 HTTP 상태 코드를 같이 들고 다니는 에러다.
type apiError struct {
	code int
	msg  string
}

func (e *apiError) Error() string { return e.msg }

func errf(code int, format string, args ...any) error {
	return &apiError{code, fmt.Sprintf(format, args...)}
}
