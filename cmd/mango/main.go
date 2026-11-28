// mango: 손으로 만든 미니 Docker.
//
//	mango run     rootfs 디렉터리 하나로 컨테이너를 바로 띄운다 (runc 역할)
//	mango daemon  Docker Engine API 를 흉내 내는 데몬. 진짜 docker CLI 를 붙일 수 있다 (dockerd 역할)
//
// init, untar 는 mango 가 자기 자신을 다시 실행할 때 쓰는 내부 명령이다.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"math/big"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/High-PO/handmade-docker/internal/cgroup"
	"github.com/High-PO/handmade-docker/internal/container"
	"github.com/High-PO/handmade-docker/internal/daemon"
	"github.com/High-PO/handmade-docker/internal/image"
	"github.com/High-PO/handmade-docker/internal/network"
)

// version 은 빌드할 때 -ldflags "-X main.version=..." 으로 덮어쓴다.
var version = "dev"

const usage = `mango: 손으로 만든 미니 Docker

사용법:
  mango run [옵션] <rootfs 디렉터리> <명령> [인자...]   컨테이너 하나를 바로 실행
  mango daemon [옵션]                                 Docker API 데몬 실행
  mango cleanup                                       호스트에 남긴 브리지·iptables 규칙·cgroup 정리
  mango version

"mango run -h", "mango daemon -h" 로 옵션을 볼 수 있습니다.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "init": // 내부용: 새 네임스페이스 안에서 컨테이너를 조립하고 execve
		container.Init()
	case "untar": // 내부용: chroot 안에서 레이어 tar 풀기
		image.UntarMain(os.Args[2:])
	case "run":
		os.Exit(cmdRun(os.Args[2:]))
	case "daemon":
		cmdDaemon(os.Args[2:])
	case "cleanup":
		// mango 가 호스트에 남긴 것(브리지, iptables 규칙, 빈 cgroup)을 지운다.
		network.TeardownBridge()
		cgroup.RemoveParent()
		fmt.Println("mango0 브리지, iptables 규칙, /sys/fs/cgroup/mango 를 정리했습니다")
	case "version", "-v", "--version":
		fmt.Println("mango", version)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}

func cmdDaemon(args []string) {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	opts := daemon.Options{Version: version}
	fs.StringVar(&opts.Socket, "socket", "/run/mango.sock", "docker CLI 가 붙을 유닉스 소켓 경로")
	fs.StringVar(&opts.Root, "root", "/var/lib/mango", "이미지와 컨테이너를 저장할 디렉터리")
	fs.StringVar(&opts.APIVersion, "api-version", "1.47", "CLI 에게 알려 줄 Docker Engine API 버전")
	fs.Parse(args)

	d, err := daemon.New(opts)
	if err != nil {
		log.Fatalf("mango daemon: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := d.Serve(ctx); err != nil {
		log.Fatalf("mango daemon: %v", err)
	}
}

type envList []string

func (e *envList) String() string     { return strings.Join(*e, ",") }
func (e *envList) Set(v string) error { *e = append(*e, v); return nil }

// cmdRun 은 데몬 없이 컨테이너 하나를 앞에서(foreground) 실행한다.
func cmdRun(args []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "사용법: mango run [옵션] <rootfs 디렉터리> <명령> [인자...]")
		fs.PrintDefaults()
	}
	var (
		hostname = fs.String("hostname", "mango", "컨테이너 호스트네임")
		memory   = fs.String("memory", "", "메모리 제한 (예: 100m, 1g)")
		cpus     = fs.Float64("cpus", 0, "CPU 제한 (예: 0.5)")
		pids     = fs.Int64("pids", 0, "프로세스 수 제한")
		useNet   = fs.Bool("net", false, "bridge 네트워크(mango0)에 연결")
		root     = fs.String("root", "/var/lib/mango", "작업 디렉터리를 만들 위치")
		env      envList
	)
	fs.Var(&env, "e", "환경 변수 KEY=VALUE (여러 번 가능)")
	fs.Parse(args)
	if fs.NArg() < 2 {
		fs.Usage()
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "mango run:", err)
		return 1
	}
	if os.Geteuid() != 0 {
		return fail(fmt.Errorf("root 로 실행해야 함"))
	}
	rootfs, err := filepath.Abs(fs.Arg(0))
	if err != nil {
		return fail(err)
	}
	if st, err := os.Stat(rootfs); err != nil || !st.IsDir() {
		return fail(fmt.Errorf("rootfs 디렉터리가 아님: %s", rootfs))
	}
	limits := cgroup.Limits{CPUs: *cpus, PidsMax: *pids}
	if limits.MemoryBytes, err = parseSize(*memory); err != nil {
		return fail(err)
	}

	raw := make([]byte, 6)
	rand.Read(raw)
	id := hex.EncodeToString(raw)

	// rootfs 는 읽기 전용 레이어로만 쓰고, 컨테이너가 쓰는 파일은 upper 로 간다.
	// 끝나면 dir 을 통째로 지우므로 원본 rootfs 는 깨끗하게 남는다.
	dir := filepath.Join(*root, "run", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fail(err)
	}
	defer os.RemoveAll(dir)

	spec := container.Spec{
		ID:       id,
		Hostname: *hostname,
		Args:     fs.Args()[1:],
		Env:      append([]string{"TERM=" + os.Getenv("TERM")}, env...),
		Layers:   []string{rootfs},
		Dir:      dir,
	}

	var cg *cgroup.Group
	if cgroup.Available() {
		if cg, err = cgroup.Create(id, limits); err != nil {
			return fail(err)
		}
		defer cg.Remove()
	} else if !limits.IsZero() {
		return fail(fmt.Errorf("리소스 제한은 cgroup v2 가 필요함"))
	}

	if *useNet {
		if err := network.SetupBridge(); err != nil {
			return fail(err)
		}
		// 데몬 없이 도는 모드라 IP 를 기억해 둘 곳이 없다. 데몬이 잘 안 쓰는 뒤쪽 대역에서 하나 뽑는다.
		n, _ := rand.Int(rand.Reader, big.NewInt(50))
		_, peer := network.Names(id)
		spec.Net = &container.NetSpec{
			Peer:    peer,
			Address: network.CIDR(fmt.Sprintf("10.99.0.%d", 200+n.Int64())),
			Gateway: network.Gateway,
		}
		spec.DNS = network.HostDNS()
	}

	cmd, err := container.Start(container.StartOpts{
		Spec:  spec,
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
		Setup: func(pid int) error {
			if cg != nil {
				if err := cg.Add(pid); err != nil {
					return err
				}
			}
			if spec.Net != nil {
				host, _, err := network.Attach(id, pid)
				if err != nil {
					return err
				}
				_ = host // netns 가 사라질 때 커널이 같이 지운다
			}
			return nil
		},
	})
	if err != nil {
		return fail(err)
	}

	// 받은 시그널은 컨테이너에게 넘긴다. 컨테이너의 1번 프로세스는 핸들러가 없는 시그널을
	// 무시하므로(sleep 등), 두 번째부터는 SIGKILL 로 확실히 끝낸다.
	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGHUP)
	go func() {
		count := 0
		for s := range sigs {
			count++
			if count > 1 {
				s = syscall.SIGKILL
			}
			cmd.Process.Signal(s)
		}
	}()

	err = cmd.Wait()
	if cg != nil {
		cg.Kill()
	}
	if ee, ok := err.(*exec.ExitError); ok {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	} else if err != nil {
		return fail(err)
	}
	return 0
}

// parseSize 는 "100m", "1g", "512k", "1048576" 을 바이트 수로 바꾼다.
func parseSize(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	mult := int64(1)
	switch strings.ToLower(s[len(s)-1:]) {
	case "k":
		mult, s = 1<<10, s[:len(s)-1]
	case "m":
		mult, s = 1<<20, s[:len(s)-1]
	case "g":
		mult, s = 1<<30, s[:len(s)-1]
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("크기를 해석할 수 없음: %q", s)
	}
	return n * mult, nil
}
