package daemon

import (
	"bytes"
	"encoding/binary"
	"os"
	"sync"
)

// docker 의 attach / logs 응답은 stdout 과 stderr 를 한 연결에 섞어 보낸다.
// 그래서 조각마다 8바이트 헤더를 붙인다.
//
//	[0]    1 = stdout, 2 = stderr
//	[1:4]  0
//	[4:8]  본문 길이 (big endian)
//
// TTY 가 붙은 컨테이너는 stdout/stderr 구분이 없으므로 헤더 없이 날것 그대로 보낸다.
const (
	streamStdout = 1
	streamStderr = 2
)

func frame(stream byte, p []byte) []byte {
	b := make([]byte, 8+len(p))
	b[0] = stream
	binary.BigEndian.PutUint32(b[4:], uint32(len(p)))
	copy(b[8:], p)
	return b
}

// parseFrames 는 로그 파일에서 온전한 프레임만 잘라 낸다. 남은 바이트 수도 돌려준다.
func parseFrames(b []byte) (frames [][]byte, rest int) {
	for len(b) >= 8 {
		n := int(binary.BigEndian.Uint32(b[4:8]))
		if len(b) < 8+n {
			break
		}
		frames = append(frames, b[:8+n])
		b = b[8+n:]
	}
	return frames, len(b)
}

// hub 는 컨테이너 출력을 로그 파일에 쌓으면서, 붙어 있는(attach) 클라이언트들에게도 뿌려 준다.
type hub struct {
	tty bool

	wmu sync.Mutex // write 와 close 가 겹치지 않게
	mu  sync.Mutex
	log *os.File
	// 구독자 채널. 컨테이너가 끝나면 전부 닫힌다.
	subs   map[*subscriber]struct{}
	closed bool
}

type subscriber struct {
	ch   chan []byte
	quit chan struct{}
	once sync.Once
}

func newHub(tty bool) *hub {
	return &hub{tty: tty, subs: map[*subscriber]struct{}{}}
}

// write 는 컨테이너가 뱉은 출력 한 덩어리를 받는다.
// TTY 가 아니면 줄 단위로 쪼개서 프레임 하나에 한 줄씩 담는다. (logs --tail 을 쉽게 하려고)
func (h *hub) write(stream byte, p []byte) {
	h.wmu.Lock()
	defer h.wmu.Unlock()
	var out [][]byte
	if h.tty {
		out = [][]byte{append([]byte(nil), p...)}
	} else {
		for len(p) > 0 {
			n := bytes.IndexByte(p, '\n') + 1
			if n == 0 {
				n = len(p)
			}
			out = append(out, frame(stream, p[:n]))
			p = p[n:]
		}
	}
	h.mu.Lock()
	subs := make([]*subscriber, 0, len(h.subs))
	for s := range h.subs {
		subs = append(subs, s)
	}
	log := h.log
	h.mu.Unlock()

	for _, b := range out {
		if log != nil {
			log.Write(b)
		}
		for _, s := range subs {
			select {
			case s.ch <- b:
			case <-s.quit: // 클라이언트가 떠났다
			}
		}
	}
}

// subscribe 는 지금부터 나오는 출력을 받을 채널을 돌려준다.
func (h *hub) subscribe() (<-chan []byte, func()) {
	s := &subscriber{ch: make(chan []byte, 64), quit: make(chan struct{})}
	h.mu.Lock()
	if h.closed {
		close(s.ch)
	} else {
		h.subs[s] = struct{}{}
	}
	h.mu.Unlock()
	cancel := func() {
		s.once.Do(func() { close(s.quit) })
		h.mu.Lock()
		delete(h.subs, s)
		h.mu.Unlock()
	}
	return s.ch, cancel
}

func (h *hub) close() {
	h.wmu.Lock()
	defer h.wmu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for s := range h.subs {
		close(s.ch)
	}
	h.subs = map[*subscriber]struct{}{}
	if h.log != nil {
		h.log.Close()
		h.log = nil
	}
}
