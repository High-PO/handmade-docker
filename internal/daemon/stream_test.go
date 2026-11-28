package daemon

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHubFramesAndLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	f, _ := os.Create(path)
	h := newHub(false)
	h.log = f

	ch, cancel := h.subscribe()
	defer cancel()
	go func() {
		h.write(streamStdout, []byte("one\ntwo\npart"))
		h.write(streamStderr, []byte("oops\n"))
		h.close()
	}()

	var got [][]byte
	for b := range ch {
		got = append(got, b)
	}
	want := []struct {
		stream byte
		body   string
	}{{1, "one\n"}, {1, "two\n"}, {1, "part"}, {2, "oops\n"}}
	if len(got) != len(want) {
		t.Fatalf("프레임 %d개, 기대 %d개", len(got), len(want))
	}
	for i, w := range want {
		if got[i][0] != w.stream || string(got[i][8:]) != w.body || int(got[i][7]) != len(w.body) {
			t.Errorf("프레임 %d: %v", i, got[i])
		}
	}

	// 로그 파일에는 같은 프레임이 그대로 쌓여 있어야 한다.
	b, _ := os.ReadFile(path)
	frames, rest := parseFrames(append(b, 1, 0, 0)) // 덜 쓰인 꼬리는 남겨 둔다
	if len(frames) != 4 || rest != 3 || !bytes.Equal(frames[3][8:], []byte("oops\n")) {
		t.Errorf("로그 파싱 결과: %d개, 나머지 %d", len(frames), rest)
	}

	// 닫힌 hub 에 붙으면 바로 끝난다.
	late, cancelLate := h.subscribe()
	defer cancelLate()
	select {
	case _, ok := <-late:
		if ok {
			t.Error("닫힌 hub 에서 데이터가 나옴")
		}
	case <-time.After(time.Second):
		t.Error("닫힌 hub 구독이 끝나지 않음")
	}
}

// 클라이언트가 떠나도(cancel) 컨테이너 출력이 막히면 안 된다.
func TestHubSlowSubscriberDoesNotBlockAfterCancel(t *testing.T) {
	h := newHub(true)
	_, cancel := h.subscribe()
	done := make(chan struct{})
	go func() {
		for i := 0; i < 200; i++ { // 버퍼(64)보다 많이
			h.write(streamStdout, []byte("x"))
		}
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("구독자가 떠난 뒤에도 write 가 막혀 있음")
	}
}

func TestMergeEnvAndBinds(t *testing.T) {
	env := mergeEnv([]string{"PATH=/bin", "A=1"}, []string{"A=2", "B=3"})
	if len(env) != 3 || env[1] != "A=2" || env[2] != "B=3" {
		t.Errorf("mergeEnv: %v", env)
	}
	b, err := parseBinds([]string{"/host:/data:ro", "/a:/b"})
	if err != nil || len(b) != 2 || !b[0].ReadOnly || b[1].ReadOnly || b[0].Target != "/data" {
		t.Errorf("parseBinds: %+v %v", b, err)
	}
	for _, bad := range []string{"named:/data", "/only", "/a:/b:z"} {
		if _, err := parseBinds([]string{bad}); err == nil {
			t.Errorf("%q 는 거절해야 함", bad)
		}
	}
}
