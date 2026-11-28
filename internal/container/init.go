package container

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

const defaultPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// Init 은 `mango init` 으로 재실행된 자식이 하는 일이다.
// 이 시점에 우리는 이미 새 네임스페이스 안에 있고, PID 는 1 이다.
// 끝까지 성공하면 execve 로 사용자 명령이 되어 버리므로 이 함수는 돌아오지 않는다.
func Init() {
	if err := initContainer(); err != nil {
		fmt.Fprintln(os.Stderr, "mango init:", err)
		var ee *exitError
		if errors.As(err, &ee) {
			os.Exit(ee.code)
		}
		os.Exit(1)
	}
}

type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string { return e.err.Error() }

func initContainer() error {
	// 1. 부모가 Spec 을 써 줄 때까지 기다린다.
	pipe := os.NewFile(3, "spec")
	var spec Spec
	if err := json.NewDecoder(pipe).Decode(&spec); err != nil {
		return fmt.Errorf("spec 을 받지 못함 (부모 쪽 준비 실패): %w", err)
	}
	pipe.Close()

	// 2. 마운트 전파를 끊는다. systemd 환경은 / 가 shared 라서
	//    이걸 안 하면 여기서 하는 마운트가 호스트로 새어 나가고 pivot_root 도 EINVAL 로 실패한다.
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("mount --make-rprivate /: %w", err)
	}

	// 3. 네트워크. 아직 pivot_root 전이라 호스트의 ip 명령을 그대로 쓸 수 있다.
	if !spec.HostNet {
		if err := setupNetwork(spec.Net); err != nil {
			return err
		}
	}

	// 4. rootfs 조립: overlayfs 로 레이어를 합치고 /proc, /dev, /sys 를 붙인다.
	merged, err := mountRootfs(&spec)
	if err != nil {
		return err
	}
	if err := writeEtcFiles(merged, &spec); err != nil {
		return err
	}

	// 5. 호스트네임 (UTS 네임스페이스)
	if spec.Hostname != "" {
		if err := syscall.Sethostname([]byte(spec.Hostname)); err != nil {
			return fmt.Errorf("sethostname: %w", err)
		}
	}

	// 6. pivot_root: 루트를 통째로 갈아 끼우고, 옛 루트는 떼어 버린다.
	if err := pivotRoot(merged); err != nil {
		return err
	}

	// 7. 환경 변수와 작업 디렉터리를 맞추고 execve.
	os.Clearenv()
	os.Setenv("PATH", defaultPath)
	os.Setenv("HOME", "/root")
	if spec.Hostname != "" {
		os.Setenv("HOSTNAME", spec.Hostname)
	}
	for _, kv := range spec.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			os.Setenv(k, v)
		}
	}
	cwd := spec.Cwd
	if cwd == "" {
		cwd = "/"
	}
	if err := os.Chdir(cwd); err != nil {
		return fmt.Errorf("chdir %s: %w", cwd, err)
	}
	if len(spec.Args) == 0 {
		return errors.New("실행할 명령이 없음")
	}
	path, err := exec.LookPath(spec.Args[0])
	if err != nil {
		// docker 와 같은 종료 코드: 127 = 명령을 못 찾음
		return &exitError{127, fmt.Errorf("exec: %q: 컨테이너 안에서 실행 파일을 찾을 수 없음", spec.Args[0])}
	}
	// 여기서 mango init 이라는 프로세스는 사라지고, 같은 PID 로 사용자 명령이 된다.
	if err := syscall.Exec(path, spec.Args, os.Environ()); err != nil {
		return &exitError{126, fmt.Errorf("execve %s: %w", path, err)}
	}
	return nil
}

// mountRootfs 는 overlayfs 로 레이어들을 합쳐서 컨테이너의 / 가 될 디렉터리를 만든다.
// 새 마운트 네임스페이스 안에서 마운트하므로 호스트의 mount 목록에는 보이지 않고,
// 컨테이너 프로세스가 죽으면 커널이 알아서 정리한다.
func mountRootfs(spec *Spec) (string, error) {
	upper := filepath.Join(spec.Dir, "upper")
	work := filepath.Join(spec.Dir, "work")
	merged := filepath.Join(spec.Dir, "merged")
	for _, d := range []string{upper, work, merged} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", err
		}
	}
	if len(spec.Layers) == 0 {
		return "", errors.New("레이어가 하나도 없음")
	}
	// overlayfs 의 lowerdir 은 "위에 있는 레이어가 먼저" 온다.
	lower := make([]string, 0, len(spec.Layers))
	for i := len(spec.Layers) - 1; i >= 0; i-- {
		lower = append(lower, spec.Layers[i])
	}
	// mount 옵션 문자열은 한 페이지(4096바이트)를 넘을 수 없다. 레이어가 많으면 경로가 길어서 넘친다.
	// 레이어들이 한 디렉터리에 모여 있으면 거기로 이동해서 상대 경로(디렉터리 이름)만 넘긴다.
	if parent := filepath.Dir(lower[0]); len(lower) > 1 {
		same := true
		for _, l := range lower {
			same = same && filepath.Dir(l) == parent
		}
		if same && os.Chdir(parent) == nil {
			for i, l := range lower {
				lower[i] = filepath.Base(l)
			}
		}
	}
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", strings.Join(lower, ":"), upper, work)
	if err := syscall.Mount("overlay", merged, "overlay", 0, opts); err != nil {
		return "", fmt.Errorf("overlay 마운트 실패 (%d 레이어): %w", len(lower), err)
	}

	// /proc: PID 네임스페이스 안에서 새로 마운트해야 ps 가 컨테이너 프로세스만 보여준다.
	if err := mountAt("proc", merged, "proc", "proc", syscall.MS_NOSUID|syscall.MS_NOEXEC|syscall.MS_NODEV, ""); err != nil {
		return "", err
	}
	// /sys: 읽기 전용
	if err := mountAt("sysfs", merged, "sys", "sysfs", syscall.MS_RDONLY|syscall.MS_NOSUID|syscall.MS_NOEXEC|syscall.MS_NODEV, ""); err != nil {
		return "", err
	}
	// /dev: 빈 tmpfs 를 깔고 꼭 필요한 장치 파일만 호스트 것을 bind mount 한다.
	if err := mountAt("tmpfs", merged, "dev", "tmpfs", syscall.MS_NOSUID|syscall.MS_STRICTATIME, "mode=755,size=65536k"); err != nil {
		return "", err
	}
	for _, dev := range []string{"null", "zero", "full", "random", "urandom", "tty"} {
		target := filepath.Join(merged, "dev", dev)
		f, err := os.OpenFile(target, os.O_CREATE|os.O_RDONLY, 0o666)
		if err != nil {
			return "", err
		}
		f.Close()
		if err := syscall.Mount("/dev/"+dev, target, "", syscall.MS_BIND, ""); err != nil {
			return "", fmt.Errorf("bind /dev/%s: %w", dev, err)
		}
	}
	if err := mountAt("devpts", merged, "dev/pts", "devpts", syscall.MS_NOSUID|syscall.MS_NOEXEC, "newinstance,ptmxmode=0666,mode=0620"); err != nil {
		return "", err
	}
	if err := mountAt("shm", merged, "dev/shm", "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, "mode=1777,size=65536k"); err != nil {
		return "", err
	}
	// -v 로 넘어온 호스트 디렉터리들. pivot_root 전이라 호스트 경로가 아직 보인다.
	for _, b := range spec.Binds {
		target := filepath.Join(merged, filepath.Clean("/"+b.Target))
		st, err := os.Stat(b.Source)
		if err != nil {
			return "", fmt.Errorf("bind mount 원본이 없음: %s", b.Source)
		}
		if st.IsDir() {
			err = os.MkdirAll(target, 0o755)
		} else if err = os.MkdirAll(filepath.Dir(target), 0o755); err == nil {
			var f *os.File
			if f, err = os.OpenFile(target, os.O_CREATE|os.O_RDONLY, 0o644); err == nil {
				f.Close()
			}
		}
		if err != nil {
			return "", err
		}
		if err := syscall.Mount(b.Source, target, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
			return "", fmt.Errorf("bind mount %s → %s: %w", b.Source, b.Target, err)
		}
		if b.ReadOnly {
			// bind mount 는 만들 때 읽기 전용을 줄 수 없어서, 만든 뒤에 remount 로 바꾼다.
			if err := syscall.Mount("", target, "", syscall.MS_BIND|syscall.MS_REMOUNT|syscall.MS_RDONLY, ""); err != nil {
				return "", fmt.Errorf("읽기 전용 remount %s: %w", b.Target, err)
			}
		}
	}
	for name, to := range map[string]string{
		"ptmx":   "pts/ptmx",
		"fd":     "/proc/self/fd",
		"stdin":  "/proc/self/fd/0",
		"stdout": "/proc/self/fd/1",
		"stderr": "/proc/self/fd/2",
	} {
		if err := os.Symlink(to, filepath.Join(merged, "dev", name)); err != nil {
			return "", err
		}
	}
	return merged, nil
}

func mountAt(source, root, rel, fstype string, flags uintptr, data string) error {
	target := filepath.Join(root, rel)
	if err := os.MkdirAll(target, 0o755); err != nil {
		return err
	}
	if err := syscall.Mount(source, target, fstype, flags, data); err != nil {
		return fmt.Errorf("mount %s → /%s: %w", fstype, rel, err)
	}
	return nil
}

// pivotRoot 는 newRoot 를 / 로 만든다.
//
// chroot 는 "이 프로세스가 보는 / 의 위치"만 바꾸지만,
// pivot_root 는 마운트 네임스페이스의 루트 마운트 자체를 바꿔 치기 한다.
// 옛 루트를 umount 해 버리면 호스트 파일시스템으로 돌아갈 길이 아예 없어진다.
func pivotRoot(newRoot string) error {
	const oldName = ".old_root"
	old := filepath.Join(newRoot, oldName)
	if err := os.MkdirAll(old, 0o700); err != nil {
		return err
	}
	// newRoot 는 overlay 마운트 지점이라 "마운트 포인트여야 한다"는 조건을 이미 만족한다.
	if err := syscall.PivotRoot(newRoot, old); err != nil {
		return fmt.Errorf("pivot_root: %w", err)
	}
	if err := os.Chdir("/"); err != nil {
		return err
	}
	if err := syscall.Unmount("/"+oldName, syscall.MNT_DETACH); err != nil {
		return fmt.Errorf("옛 루트 umount: %w", err)
	}
	return os.Remove("/" + oldName)
}

// setupNetwork 는 컨테이너 netns 안쪽 설정을 한다. (바깥쪽 절반은 internal/network 가 한다)
func setupNetwork(n *NetSpec) error {
	ip, err := lookHost("ip")
	if err != nil {
		return err
	}
	run := func(args ...string) error {
		out, err := exec.Command(ip, args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("ip %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	// 새 netns 의 lo 는 DOWN 상태로 태어난다.
	if err := run("link", "set", "lo", "up"); err != nil {
		return err
	}
	if n == nil {
		return nil
	}
	for _, args := range [][]string{
		{"link", "set", n.Peer, "name", "eth0"},
		{"addr", "add", n.Address, "dev", "eth0"},
		{"link", "set", "eth0", "up"},
		{"route", "add", "default", "via", n.Gateway},
	} {
		if err := run(args...); err != nil {
			return err
		}
	}
	return nil
}

func lookHost(name string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	for _, dir := range strings.Split(defaultPath, ":") {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("호스트에서 %q 명령을 찾을 수 없음 (iproute2 설치 필요)", name)
}

// writeEtcFiles 는 docker 가 컨테이너마다 만들어 주는 세 파일을 흉내 낸다.
func writeEtcFiles(root string, spec *Spec) error {
	etc := filepath.Join(root, "etc")
	if err := os.MkdirAll(etc, 0o755); err != nil {
		return err
	}
	host := spec.Hostname
	if host == "" {
		host = "localhost"
	}
	hosts := "127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\n"
	if spec.Net != nil {
		addr, _, _ := strings.Cut(spec.Net.Address, "/")
		hosts += addr + "\t" + host + "\n"
	}
	files := map[string]string{
		"hostname": host + "\n",
		"hosts":    hosts,
	}
	if len(spec.DNS) > 0 {
		var b strings.Builder
		for _, ns := range spec.DNS {
			b.WriteString("nameserver " + ns + "\n")
		}
		files["resolv.conf"] = b.String()
	}
	for name, body := range files {
		p := filepath.Join(etc, name)
		os.Remove(p) // 이미지에 심볼릭 링크로 들어 있는 경우가 있다
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			return err
		}
	}
	return nil
}
