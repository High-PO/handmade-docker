package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/High-PO/handmade-docker/internal/cgroup"
	"github.com/High-PO/handmade-docker/internal/container"
	"github.com/High-PO/handmade-docker/internal/network"
)

const (
	statusCreated = "created"
	statusRunning = "running"
	statusExited  = "exited"
)

// Config, HostConfig 는 Docker API 의 같은 이름 구조체에서 우리가 알아듣는 필드만 남긴 것이다.
// docker CLI 가 보내는 JSON 을 그대로 받으므로 필드 이름을 바꾸면 안 된다.
type Config struct {
	Hostname     string
	Env          []string
	Cmd          []string
	Entrypoint   []string
	Image        string
	WorkingDir   string
	Tty          bool
	OpenStdin    bool
	StdinOnce    bool
	AttachStdin  bool
	AttachStdout bool
	AttachStderr bool
	Labels       map[string]string
	User         string // --user 는 지원하지 않아서, 값이 오면 거절하려고 받아 둔다
}

type PortBinding struct {
	HostIp   string
	HostPort string
}

type HostConfig struct {
	Memory       int64                    // -m
	NanoCpus     int64                    // --cpus (1.5 → 1500000000)
	CpuQuota     int64                    // --cpu-quota
	CpuPeriod    int64                    // --cpu-period
	PidsLimit    *int64                   // --pids-limit
	AutoRemove   bool                     // --rm
	NetworkMode  string                   // --network
	PortBindings map[string][]PortBinding // -p
	Binds        []string                 // -v /host:/container[:ro]
	Privileged   bool                     // 지원하지 않음
}

type State struct {
	Status     string
	Pid        int
	ExitCode   int
	OOMKilled  bool
	Error      string
	StartedAt  time.Time
	FinishedAt time.Time
}

type Container struct {
	ID         string
	Name       string
	Created    time.Time
	ImageID    string
	Args       []string // Entrypoint + Cmd 를 합친, 실제로 실행할 명령
	Config     Config
	HostConfig HostConfig
	State      State
	IP         string

	// 아래는 실행 중에만 의미가 있고 디스크에는 저장하지 않는다.
	d   *Daemon
	dir string
	mu  sync.Mutex

	hub      *hub
	stdinW   *io.PipeWriter // attach 한 클라이언트가 여기에 쓴다
	stdinR   *io.PipeReader // 컨테이너 stdin 으로 흘려보낸다
	pty      *os.File
	cg       *cgroup.Group
	veth     string
	proxies  []*network.PortProxy
	done     chan struct{} // 실행 중이 아니면 닫혀 있다 (created 상태는 예외로 열려 있다)
	nextExit chan struct{} // 다음번 종료 때 닫히고, 바로 새 채널로 바뀐다
	removed  chan struct{}
}

func (c *Container) init(d *Daemon, dir string) {
	c.d, c.dir = d, dir
	c.done = make(chan struct{})
	c.nextExit = make(chan struct{})
	c.removed = make(chan struct{})
	c.resetIO()
}

// resetIO 는 실행 한 번 분량의 입출력 통로를 새로 만든다.
// docker run 은 start 보다 attach 를 먼저 부르기 때문에, 시작 전에도 붙을 곳이 있어야 한다.
func (c *Container) resetIO() {
	c.hub = newHub(c.Config.Tty)
	if c.Config.OpenStdin {
		c.stdinR, c.stdinW = io.Pipe()
	}
}

func (c *Container) save() error {
	b, _ := json.MarshalIndent(c, "", "  ")
	tmp := filepath.Join(c.dir, "container.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(c.dir, "container.json"))
}

func (c *Container) logPath() string { return filepath.Join(c.dir, "container.log") }

// create 는 컨테이너 "기록"만 만든다. 프로세스는 아직 없다. (docker create)
func (d *Daemon) create(name string, cfg Config, hc HostConfig) (*Container, error) {
	img, err := d.images.Get(cfg.Image)
	if err != nil {
		// docker CLI 는 이 404 를 보고 알아서 pull 한 뒤 create 를 다시 부른다.
		return nil, errf(http.StatusNotFound, "No such image: %s", cfg.Image)
	}

	// 이미지에 박힌 기본값과 요청을 합친다. (Dockerfile 의 ENTRYPOINT/CMD 규칙)
	entrypoint, cmd := cfg.Entrypoint, cfg.Cmd
	if entrypoint == nil {
		entrypoint = img.Config.Entrypoint
		if len(cmd) == 0 {
			cmd = img.Config.Cmd
		}
	}
	args := append(append([]string{}, entrypoint...), cmd...)
	if len(args) == 0 {
		return nil, errf(http.StatusBadRequest, "no command specified")
	}
	cfg.Env = mergeEnv(img.Config.Env, cfg.Env)
	if cfg.WorkingDir == "" {
		cfg.WorkingDir = img.Config.WorkingDir
	}
	switch hc.NetworkMode {
	case "", "default", "bridge":
		hc.NetworkMode = "bridge"
	case "none", "host":
	default:
		return nil, errf(http.StatusBadRequest, "network %q is not supported (bridge, host, none only)", hc.NetworkMode)
	}

	// 못 하는 걸 조용히 무시하면 "된 줄 알고" 쓰게 되므로, 알아듣지 못하는 옵션은 거절한다.
	if cfg.User != "" {
		return nil, errf(http.StatusBadRequest, "--user is not supported: mango always runs the process as root")
	}
	if hc.Privileged {
		return nil, errf(http.StatusBadRequest, "--privileged is not supported")
	}
	if _, err := parseBinds(hc.Binds); err != nil {
		return nil, err
	}

	id := newID()
	if cfg.Hostname == "" {
		cfg.Hostname = id[:12]
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if name == "" {
		for name = randomName(); d.nameTaken(name); name = randomName() {
		}
	} else if d.nameTaken(name) {
		return nil, errf(http.StatusConflict, "Conflict. The container name \"/%s\" is already in use. You have to remove (or rename) that container to be able to reuse that name.", name)
	}
	c := &Container{
		ID:         id,
		Name:       name,
		Created:    time.Now().UTC(),
		ImageID:    img.ID,
		Args:       args,
		Config:     cfg,
		HostConfig: hc,
		State:      State{Status: statusCreated},
	}
	dir := filepath.Join(d.opts.Root, "containers", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	c.init(d, dir)
	if err := c.save(); err != nil {
		return nil, err
	}
	d.containers[id] = c
	return c, nil
}

func (d *Daemon) nameTaken(name string) bool {
	for _, c := range d.containers {
		if c.Name == name {
			return true
		}
	}
	return false
}

// parseBinds 는 "-v /host:/container:ro" 를 해석한다. 이름 붙은 볼륨(-v data:/x)은 지원하지 않는다.
func parseBinds(binds []string) ([]container.Bind, error) {
	var out []container.Bind
	for _, b := range binds {
		parts := strings.Split(b, ":")
		if len(parts) < 2 || len(parts) > 3 || !strings.HasPrefix(parts[0], "/") || !strings.HasPrefix(parts[1], "/") {
			return nil, errf(http.StatusBadRequest, "volume %q is not supported: only absolute host paths work (-v /host/dir:/container/dir[:ro])", b)
		}
		bind := container.Bind{Source: parts[0], Target: parts[1]}
		if len(parts) == 3 {
			switch parts[2] {
			case "ro":
				bind.ReadOnly = true
			case "rw":
			default:
				return nil, errf(http.StatusBadRequest, "volume option %q is not supported (ro, rw only)", parts[2])
			}
		}
		out = append(out, bind)
	}
	return out, nil
}

func mergeEnv(base, override []string) []string {
	out := append([]string{}, base...)
	for _, kv := range override {
		k, _, _ := strings.Cut(kv, "=")
		replaced := false
		for i, old := range out {
			if ok, _, _ := strings.Cut(old, "="); ok == k {
				out[i], replaced = kv, true
			}
		}
		if !replaced {
			out = append(out, kv)
		}
	}
	return out
}

func (c *Container) limits() cgroup.Limits {
	l := cgroup.Limits{MemoryBytes: c.HostConfig.Memory}
	if c.HostConfig.NanoCpus > 0 {
		l.CPUs = float64(c.HostConfig.NanoCpus) / 1e9
	} else if c.HostConfig.CpuQuota > 0 {
		period := c.HostConfig.CpuPeriod
		if period == 0 {
			period = 100000
		}
		l.CPUs = float64(c.HostConfig.CpuQuota) / float64(period)
	}
	if c.HostConfig.PidsLimit != nil && *c.HostConfig.PidsLimit > 0 {
		l.PidsMax = *c.HostConfig.PidsLimit
	}
	return l
}

// start 가 실제로 프로세스를 만든다. (docker start)
func (c *Container) start() error {
	c.mu.Lock()
	if c.State.Status == statusRunning {
		c.mu.Unlock()
		return errf(http.StatusNotModified, "container already started")
	}
	err := c.startLocked()
	if err != nil {
		// docker run 은 start 전에 이미 attach 와 wait 를 걸어 두고 있다.
		// 시작에 실패하면 그쪽이 영원히 기다리지 않도록 스트림을 닫아 준다.
		c.hub.close()
		c.resetIO()
		c.State.Error = err.Error()
	}
	autoRemove := c.HostConfig.AutoRemove
	c.mu.Unlock()
	if err != nil && autoRemove {
		c.d.remove(c, true) // --rm 이면 실패한 컨테이너도 치운다 (CLI 가 삭제를 기다린다)
	}
	return err
}

func (c *Container) startLocked() (err error) {
	d := c.d
	img, ierr := d.images.Get(c.ImageID)
	if ierr != nil {
		return errf(http.StatusConflict, "image %s was removed", c.Config.Image)
	}
	if c.State.Status == statusExited {
		// 다시 시작하는 경우. upper 디렉터리는 그대로라서 파일 변경분은 남아 있다.
		c.done = make(chan struct{})
		c.resetIO()
	}

	// 실패하면 여기까지 만든 것을 되돌린다.
	var undo []func()
	defer func() {
		if err != nil {
			for i := len(undo) - 1; i >= 0; i-- {
				undo[i]()
			}
		}
	}()

	spec := container.Spec{
		ID:       c.ID,
		Hostname: c.Config.Hostname,
		Args:     c.Args,
		Env:      c.Config.Env,
		Cwd:      c.Config.WorkingDir,
		Layers:   d.images.LayerPaths(img),
		Dir:      c.dir,
		DNS:      network.HostDNS(),
	}
	if c.Config.Tty {
		spec.Env = mergeEnv([]string{"TERM=xterm"}, spec.Env)
	}
	if spec.Binds, err = parseBinds(c.HostConfig.Binds); err != nil {
		return err
	}

	// --- cgroup ---
	limits := c.limits()
	if cgroup.Available() {
		if c.cg, err = cgroup.Create(c.ID, limits); err != nil {
			return err
		}
		undo = append(undo, c.cg.Remove)
	} else if !limits.IsZero() {
		err = errf(http.StatusInternalServerError, "resource limits need cgroup v2, but this host does not have it mounted at /sys/fs/cgroup")
		return err
	}

	// --- 네트워크 (호스트 쪽 준비) ---
	var hostVeth, peer string
	switch c.HostConfig.NetworkMode {
	case "host":
		spec.HostNet = true
	case "bridge":
		if err = d.ensureBridge(); err != nil {
			return fmt.Errorf("bridge 준비 실패: %w", err)
		}
		if c.IP, err = d.ipam.Allocate(); err != nil {
			return err
		}
		undo = append(undo, func() { d.ipam.Release(c.IP); c.IP = "" })
		hostVeth, peer = network.Names(c.ID)
		spec.Net = &container.NetSpec{Peer: peer, Address: network.CIDR(c.IP), Gateway: network.Gateway}
		// -p: 호스트 포트를 먼저 잡아 본다. 이미 쓰는 포트면 컨테이너를 띄우기 전에 실패한다.
		for port, binds := range c.HostConfig.PortBindings {
			num, proto, _ := strings.Cut(port, "/")
			if proto != "" && proto != "tcp" {
				return errf(http.StatusBadRequest, "only tcp ports can be published (got %s)", port)
			}
			for _, b := range binds {
				hostPort := b.HostPort
				if hostPort == "" {
					hostPort = "0"
				}
				p, perr := network.StartPortProxy(net.JoinHostPort(b.HostIp, hostPort), net.JoinHostPort(c.IP, num))
				if perr != nil {
					err = errf(http.StatusInternalServerError, "failed to bind host port %s: %v", hostPort, perr)
					return err
				}
				c.proxies = append(c.proxies, p)
			}
		}
		undo = append(undo, c.closeProxies)
	default: // none
		spec.DNS = nil
	}

	// --- 표준 입출력 ---
	opts := container.StartOpts{Spec: spec, Tty: c.Config.Tty}
	var closeAfterStart []*os.File
	var readers sync.WaitGroup
	h := c.hub
	if c.Config.Tty {
		master, slave, perr := openPTY()
		if perr != nil {
			err = perr
			return err
		}
		c.pty = master
		opts.Stdin, opts.Stdout, opts.Stderr = slave, slave, slave
		closeAfterStart = append(closeAfterStart, slave)
		undo = append(undo, func() { slave.Close(); c.pty = nil })
		readers.Add(1)
		go pump(&readers, h, streamStdout, master)
		if c.stdinR != nil {
			go io.Copy(master, c.stdinR)
		}
	} else {
		outR, outW, _ := os.Pipe()
		errR, errW, _ := os.Pipe()
		opts.Stdout, opts.Stderr = outW, errW
		closeAfterStart = append(closeAfterStart, outW, errW)
		undo = append(undo, func() { outW.Close(); errW.Close() })
		readers.Add(2)
		go pump(&readers, h, streamStdout, outR)
		go pump(&readers, h, streamStderr, errR)
		if c.stdinR != nil {
			inR, inW, _ := os.Pipe()
			opts.Stdin = inR
			closeAfterStart = append(closeAfterStart, inR)
			go func(r *io.PipeReader) {
				io.Copy(inW, r)
				inW.Close() // 클라이언트가 stdin 을 닫으면 컨테이너도 EOF 를 본다
			}(c.stdinR)
		}
	}
	if h.log, err = os.OpenFile(c.logPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err != nil {
		return err
	}

	// --- 자식이 태어난 직후, 움직이기 전에 호스트에서 해 줄 일 ---
	opts.Setup = func(pid int) error {
		if c.cg != nil {
			if err := c.cg.Add(pid); err != nil {
				return fmt.Errorf("cgroup 에 넣기 실패: %w", err)
			}
		}
		if spec.Net != nil {
			if _, _, err := network.Attach(c.ID, pid); err != nil {
				return err
			}
			c.veth = hostVeth
		}
		return nil
	}
	undo = append(undo, func() { network.Detach(c.veth); c.veth = "" })

	cmd, err := container.Start(opts)
	for _, f := range closeAfterStart {
		f.Close()
	}
	if err != nil {
		err = errf(http.StatusInternalServerError, "failed to start container: %v", err)
		return err
	}

	c.State = State{Status: statusRunning, Pid: cmd.Process.Pid, StartedAt: time.Now().UTC()}
	c.save()
	go c.reap(cmd, &readers)
	return nil
}

// pump 는 컨테이너가 쓴 것을 읽어서 hub 로 넘긴다.
func pump(wg *sync.WaitGroup, h *hub, stream byte, r *os.File) {
	defer wg.Done()
	defer r.Close()
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			h.write(stream, buf[:n])
		}
		if err != nil {
			return // pty 는 반대쪽이 닫히면 EOF 대신 EIO 가 온다
		}
	}
}

// reap 은 컨테이너 프로세스가 끝나기를 기다렸다가 뒷정리를 한다.
// 진짜 docker 에서는 containerd-shim 이 하는 일이다.
func (c *Container) reap(cmd *exec.Cmd, readers *sync.WaitGroup) {
	err := cmd.Wait()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = 128 + int(ws.Signal()) // 시그널로 죽으면 128 + 시그널 번호 (SIGKILL → 137)
		} else {
			code = ee.ExitCode()
		}
	} else if err != nil {
		code = 255
	}

	// PID 1 이 죽으면 커널이 그 PID 네임스페이스의 프로세스를 전부 죽이므로 출력 파이프도 곧 닫힌다.
	// pty 는 혹시 안 닫히는 경우를 대비해 조금 기다렸다가 master 를 직접 닫는다.
	c.mu.Lock()
	master := c.pty
	c.mu.Unlock()
	if master != nil {
		t := time.AfterFunc(500*time.Millisecond, func() { master.Close() })
		defer t.Stop()
	}
	readers.Wait()

	c.mu.Lock()
	c.State.Status = statusExited
	c.State.Pid = 0
	c.State.ExitCode = code
	c.State.FinishedAt = time.Now().UTC()
	if c.cg != nil {
		c.State.OOMKilled = c.cg.OOMKilled()
		c.cg.Kill()
		c.cg.Remove()
		c.cg = nil
	}
	c.closeProxies()
	network.Detach(c.veth)
	c.veth = ""
	if c.IP != "" {
		c.d.ipam.Release(c.IP)
		c.IP = ""
	}
	c.pty = nil
	if c.stdinR != nil {
		c.stdinR.CloseWithError(io.ErrClosedPipe)
	}
	c.hub.close()
	c.save()
	close(c.done)
	close(c.nextExit)
	c.nextExit = make(chan struct{})
	autoRemove := c.HostConfig.AutoRemove
	c.mu.Unlock()

	if autoRemove {
		c.d.remove(c, true)
	}
}

func (c *Container) closeProxies() {
	for _, p := range c.proxies {
		p.Close()
	}
	c.proxies = nil
}

// stop 은 SIGTERM 을 보내고, timeout 안에 안 죽으면 SIGKILL 한다. (docker stop)
//
// 컨테이너의 1번 프로세스는 시그널 핸들러를 등록하지 않은 시그널을 무시한다. (PID 1 의 특권)
// 그래서 sleep 같은 프로그램은 SIGTERM 에 반응하지 않고, timeout 을 다 채운 뒤 SIGKILL 로 죽는다.
// 진짜 docker 에서 docker stop 이 10초씩 걸리는 이유와 같다.
func (c *Container) stop(sig syscall.Signal, timeout time.Duration) error {
	c.mu.Lock()
	if c.State.Status != statusRunning {
		c.mu.Unlock()
		return errf(http.StatusNotModified, "container already stopped")
	}
	pid, done := c.State.Pid, c.done
	c.mu.Unlock()

	syscall.Kill(pid, sig)
	select {
	case <-done:
		return nil
	case <-time.After(timeout):
	}
	syscall.Kill(pid, syscall.SIGKILL)
	<-done
	return nil
}

func (c *Container) kill(sig syscall.Signal) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.State.Status != statusRunning {
		return errf(http.StatusConflict, "container %s is not running", c.ID)
	}
	return syscall.Kill(c.State.Pid, sig)
}

// remove 는 컨테이너 기록과 upper 디렉터리(컨테이너가 쓴 파일)를 지운다. (docker rm)
func (d *Daemon) remove(c *Container, force bool) error {
	c.mu.Lock()
	running, pid, done := c.State.Status == statusRunning, c.State.Pid, c.done
	c.mu.Unlock()
	if running {
		if !force {
			return errf(http.StatusConflict, "cannot remove container \"/%s\": container is running: stop the container before removing or force remove", c.Name)
		}
		syscall.Kill(pid, syscall.SIGKILL)
		<-done
	}
	d.mu.Lock()
	if _, ok := d.containers[c.ID]; !ok {
		d.mu.Unlock()
		return nil // 이미 지워짐 (--rm 과 docker rm 이 겹친 경우)
	}
	delete(d.containers, c.ID)
	d.mu.Unlock()
	os.RemoveAll(c.dir)
	close(c.removed)
	return nil
}
