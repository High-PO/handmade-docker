package daemon

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// openPTY 는 가상 터미널 한 쌍을 만든다. (docker run -t)
// master 는 데몬이 쥐고, slave 는 컨테이너 프로세스의 stdin/stdout/stderr 가 된다.
func openPTY() (master, slave *os.File, err error) {
	master, err = os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	var n uint32
	var unlock int32
	if err = ioctl(master, syscall.TIOCGPTN, unsafe.Pointer(&n)); err == nil {
		err = ioctl(master, syscall.TIOCSPTLCK, unsafe.Pointer(&unlock))
	}
	if err == nil {
		slave, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	}
	if err != nil {
		master.Close()
		return nil, nil, fmt.Errorf("pty 생성 실패: %w", err)
	}
	return master, slave, nil
}

// resizePTY 는 터미널 크기를 바꾼다. docker CLI 가 창 크기가 바뀔 때마다 알려 준다.
func resizePTY(master *os.File, rows, cols uint16) error {
	ws := struct{ Row, Col, X, Y uint16 }{rows, cols, 0, 0}
	return ioctl(master, syscall.TIOCSWINSZ, unsafe.Pointer(&ws))
}

func ioctl(f *os.File, req uintptr, arg unsafe.Pointer) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), req, uintptr(arg)); e != 0 {
		return e
	}
	return nil
}
