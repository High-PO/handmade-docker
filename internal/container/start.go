package container

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// StartOpts 는 부모 쪽에서 컨테이너를 띄울 때 필요한 것들이다.
type StartOpts struct {
	Spec Spec

	Stdin, Stdout, Stderr *os.File
	// Tty 가 true 면 Stdin 을 pty slave 로 보고, 새 세션의 제어 터미널로 삼는다.
	Tty bool

	// Setup 은 자식이 만들어진 직후, 자식이 아무 일도 하기 전에 불린다.
	// 호스트 쪽에서 해야 하는 일(cgroup 에 PID 넣기, veth 를 netns 로 보내기)을 여기서 한다.
	Setup func(pid int) error
}

// Start 는 새 네임스페이스 안에 자식 프로세스를 만든다.
//
// Go 런타임은 시작하자마자 스레드를 여러 개 띄우기 때문에 "지금 이 프로세스"에서
// unshare 를 부르면 스레드 하나만 격리된다. 그래서 자기 자신(/proc/self/exe)을
// CLONE_NEW* 플래그와 함께 다시 실행한다. 흔히 re-exec 패턴이라고 부르고,
// runc 에 `runc init` 이 따로 있는 것도 같은 이유다.
//
// unshare(CLONE_NEWPID) 는 "다음에 만들 자식"부터 적용되지만,
// clone(CLONE_NEWPID) 는 지금 만드는 자식이 바로 새 PID 네임스페이스의 1번이 된다.
// 그래서 여기서는 clone 한 번이면 된다.
func Start(o StartOpts) (*exec.Cmd, error) {
	// 자식에게 Spec 을 넘겨줄 파이프. 자식은 fd 3 으로 읽는다.
	// 부모가 쓰기 전까지 자식은 read 에서 멈춰 있으므로, 동기화 장치 역할도 겸한다.
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer w.Close()

	flags := syscall.CLONE_NEWNS | // 마운트
		syscall.CLONE_NEWUTS | // 호스트네임
		syscall.CLONE_NEWIPC | // IPC
		syscall.CLONE_NEWPID // PID
	if !o.Spec.HostNet {
		flags |= syscall.CLONE_NEWNET // 네트워크
	}

	cmd := exec.Command("/proc/self/exe", "init")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = o.Stdin, o.Stdout, o.Stderr
	cmd.ExtraFiles = []*os.File{r}
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: uintptr(flags)}
	if o.Tty {
		cmd.SysProcAttr.Setsid = true
		cmd.SysProcAttr.Setctty = true
		cmd.SysProcAttr.Ctty = 0 // 자식 기준 fd 0 (= pty slave)
	}

	if err := cmd.Start(); err != nil {
		r.Close()
		return nil, fmt.Errorf("clone: %w", err)
	}
	r.Close()

	if o.Setup != nil {
		if err := o.Setup(cmd.Process.Pid); err != nil {
			// 파이프를 그냥 닫으면 자식은 EOF 를 읽고 스스로 종료한다.
			w.Close()
			cmd.Process.Kill()
			cmd.Wait()
			return nil, err
		}
	}

	// 여기서부터 자식이 움직이기 시작한다.
	if err := json.NewEncoder(w).Encode(o.Spec); err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		return nil, fmt.Errorf("spec 전달 실패: %w", err)
	}
	return cmd, nil
}
