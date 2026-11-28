package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/High-PO/handmade-docker/internal/cgroup"
	"github.com/High-PO/handmade-docker/internal/image"
	"github.com/High-PO/handmade-docker/internal/network"
)

// docker CLI 는 모든 경로 앞에 /v1.47 같은 API 버전을 붙여서 보낸다.
var versionPrefix = regexp.MustCompile(`^/v[0-9]+\.[0-9]+`)

// handler 는 Docker Engine API 중에서 우리가 구현한 부분의 라우팅 표다.
func (d *Daemon) handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /_ping", d.ping)
	mux.HandleFunc("HEAD /_ping", d.ping)
	mux.HandleFunc("GET /version", d.version)
	mux.HandleFunc("GET /info", d.info)

	mux.HandleFunc("POST /containers/create", d.containerCreate)
	mux.HandleFunc("GET /containers/json", d.containerList)
	mux.HandleFunc("GET /containers/{id}/json", d.containerInspect)
	mux.HandleFunc("POST /containers/{id}/start", d.containerStart)
	mux.HandleFunc("POST /containers/{id}/stop", d.containerStop)
	mux.HandleFunc("POST /containers/{id}/restart", d.containerRestart)
	mux.HandleFunc("POST /containers/{id}/kill", d.containerKill)
	mux.HandleFunc("POST /containers/{id}/wait", d.containerWait)
	mux.HandleFunc("POST /containers/{id}/attach", d.containerAttach)
	mux.HandleFunc("POST /containers/{id}/resize", d.containerResize)
	mux.HandleFunc("GET /containers/{id}/logs", d.containerLogs)
	mux.HandleFunc("DELETE /containers/{id}", d.containerRemove)

	mux.HandleFunc("POST /images/create", d.imageCreate)
	mux.HandleFunc("GET /images/json", d.imageList)
	mux.HandleFunc("GET /images/{name...}", d.imageInspect) // 이름에 슬래시가 들어가서 끝의 /json 은 직접 뗀다
	mux.HandleFunc("DELETE /images/{name...}", d.imageRemove)

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, errf(http.StatusNotImplemented, "mango does not implement %s %s (yet)", r.Method, r.URL.Path))
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 어떤 요청이 들어오는지 보는 것 자체가 공부라서 전부 찍는다.
		log.Printf("%s %s", r.Method, r.URL.RequestURI())
		r.URL.Path = versionPrefix.ReplaceAllString(r.URL.Path, "")
		mux.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// writeError 는 docker 가 쓰는 에러 형식 {"message": "..."} 으로 응답한다.
// CLI 는 이 message 를 "Error response from daemon: ..." 뒤에 붙여서 보여 준다.
func writeError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	var ae *apiError
	if errors.As(err, &ae) {
		code = ae.code
	}
	if code == http.StatusNotModified {
		w.WriteHeader(code)
		return
	}
	writeJSON(w, code, map[string]string{"message": err.Error()})
}

// ---------- 시스템 ----------

// ping 은 CLI 가 제일 먼저 부르는 엔드포인트다.
// 응답 헤더의 API-Version 을 보고 CLI 가 자기 API 버전을 여기에 맞춰 낮춘다.
func (d *Daemon) ping(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("API-Version", d.opts.APIVersion)
	w.Header().Set("OSType", "linux")
	w.Header().Set("Docker-Experimental", "false")
	w.Header().Set("Server", "mango/"+d.opts.Version+" (linux)")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", "2")
	if r.Method != http.MethodHead {
		io.WriteString(w, "OK")
	}
}

func kernelVersion() string {
	b, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	return strings.TrimSpace(string(b))
}

func (d *Daemon) version(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"Platform":      map[string]string{"Name": "handmade-docker (mango)"},
		"Version":       d.opts.Version,
		"ApiVersion":    d.opts.APIVersion,
		"MinAPIVersion": "1.24",
		"Os":            "linux",
		"Arch":          runtime.GOARCH,
		"KernelVersion": kernelVersion(),
		"GoVersion":     runtime.Version(),
		"GitCommit":     "handmade",
		"Components": []map[string]any{{
			"Name":    "Engine",
			"Version": d.opts.Version,
			"Details": map[string]string{
				"ApiVersion":    d.opts.APIVersion,
				"MinAPIVersion": "1.24",
				"Os":            "linux",
				"Arch":          runtime.GOARCH,
				"KernelVersion": kernelVersion(),
				"GoVersion":     runtime.Version(),
				"GitCommit":     "handmade",
			},
		}},
	})
}

func (d *Daemon) info(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	total, running := len(d.containers), 0
	for _, c := range d.containers {
		c.mu.Lock()
		if c.State.Status == statusRunning {
			running++
		}
		c.mu.Unlock()
	}
	d.mu.Unlock()
	host, _ := os.Hostname()
	writeJSON(w, http.StatusOK, map[string]any{
		"ID":                "mango",
		"Name":              host,
		"ServerVersion":     d.opts.Version,
		"Containers":        total,
		"ContainersRunning": running,
		"ContainersStopped": total - running,
		"Images":            len(d.images.List()),
		"Driver":            "overlay (handmade)",
		"DockerRootDir":     d.opts.Root,
		"OperatingSystem":   "handmade-docker (mango)",
		"OSType":            "linux",
		"Architecture":      runtime.GOARCH,
		"KernelVersion":     kernelVersion(),
		"NCPU":              runtime.NumCPU(),
		"CgroupDriver":      "cgroupfs",
		"CgroupVersion":     cgroupVersion(),
	})
}

func cgroupVersion() string {
	if cgroup.Available() {
		return "2"
	}
	return "1"
}

// ---------- 컨테이너 ----------

func (d *Daemon) containerCreate(w http.ResponseWriter, r *http.Request) {
	// CLI 가 보내는 본문은 Config 필드들이 최상위에 펼쳐져 있고, HostConfig 만 따로 묶여 있다.
	var req struct {
		Config
		HostConfig HostConfig
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, errf(http.StatusBadRequest, "invalid JSON: %v", err))
		return
	}
	c, err := d.create(r.URL.Query().Get("name"), req.Config, req.HostConfig)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"Id": c.ID, "Warnings": []string{}})
}

func (d *Daemon) containerStart(w http.ResponseWriter, r *http.Request) {
	c, err := d.find(r.PathValue("id"))
	if err == nil {
		err = c.start()
	}
	if err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func parseSignal(s string, def syscall.Signal) syscall.Signal {
	if s == "" {
		return def
	}
	if n, err := strconv.Atoi(s); err == nil {
		return syscall.Signal(n)
	}
	switch strings.TrimPrefix(strings.ToUpper(s), "SIG") {
	case "HUP":
		return syscall.SIGHUP
	case "INT":
		return syscall.SIGINT
	case "QUIT":
		return syscall.SIGQUIT
	case "KILL":
		return syscall.SIGKILL
	case "USR1":
		return syscall.SIGUSR1
	case "USR2":
		return syscall.SIGUSR2
	case "TERM":
		return syscall.SIGTERM
	case "STOP":
		return syscall.SIGSTOP
	case "CONT":
		return syscall.SIGCONT
	}
	return def
}

func stopTimeout(r *http.Request) time.Duration {
	if t, err := strconv.Atoi(r.URL.Query().Get("t")); err == nil && t >= 0 {
		return time.Duration(t) * time.Second
	}
	return 10 * time.Second
}

func (d *Daemon) containerStop(w http.ResponseWriter, r *http.Request) {
	c, err := d.find(r.PathValue("id"))
	if err == nil {
		err = c.stop(parseSignal(r.URL.Query().Get("signal"), syscall.SIGTERM), stopTimeout(r))
	}
	if err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (d *Daemon) containerRestart(w http.ResponseWriter, r *http.Request) {
	c, err := d.find(r.PathValue("id"))
	if err == nil {
		c.stop(syscall.SIGTERM, stopTimeout(r))
		err = c.start()
	}
	if err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (d *Daemon) containerKill(w http.ResponseWriter, r *http.Request) {
	c, err := d.find(r.PathValue("id"))
	if err == nil {
		err = c.kill(parseSignal(r.URL.Query().Get("signal"), syscall.SIGKILL))
	}
	if err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (d *Daemon) containerRemove(w http.ResponseWriter, r *http.Request) {
	c, err := d.find(r.PathValue("id"))
	if err == nil {
		force := r.URL.Query().Get("force")
		err = d.remove(c, force == "1" || force == "true")
	}
	if err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// containerWait 는 컨테이너가 끝날 때까지 응답을 붙잡고 있다가 종료 코드를 돌려준다.
// docker run 은 start 보다 먼저 이걸 불러 놓고 기다린다.
func (d *Daemon) containerWait(w http.ResponseWriter, r *http.Request) {
	c, err := d.find(r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	c.mu.Lock()
	var ch <-chan struct{}
	switch r.URL.Query().Get("condition") {
	case "removed": // docker run --rm
		ch = c.removed
	case "next-exit": // docker run
		ch = c.nextExit
	default: // docker wait
		if c.State.Status == statusRunning {
			ch = c.done
		}
	}
	c.mu.Unlock()

	// 헤더를 먼저 보내야 CLI 가 "기다리기 시작했다"고 보고 다음 단계(start)로 넘어간다.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
	if ch != nil {
		select {
		case <-ch:
		case <-r.Context().Done():
			return
		}
	}
	c.mu.Lock()
	code := c.State.ExitCode
	c.mu.Unlock()
	json.NewEncoder(w).Encode(map[string]any{"StatusCode": code})
}

func isTrue(s string) bool { return s == "1" || strings.EqualFold(s, "true") }

// containerAttach 는 컨테이너의 입출력에 클라이언트를 직접 연결한다.
//
// 보통의 HTTP 요청/응답으로는 양방향 스트림을 만들 수 없어서, 여기서부터는 HTTP 를 그만두고
// TCP(유닉스 소켓) 연결을 통째로 넘겨받는다(hijack). 101 응답 이후로는 날것의 바이트가 오간다.
func (d *Daemon) containerAttach(w http.ResponseWriter, r *http.Request) {
	c, err := d.find(r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	q := r.URL.Query()
	c.mu.Lock()
	h, stdin, tty := c.hub, c.stdinW, c.Config.Tty
	c.mu.Unlock()

	var out <-chan []byte
	cancel := func() {}
	if isTrue(q.Get("stream")) && (isTrue(q.Get("stdout")) || isTrue(q.Get("stderr"))) {
		out, cancel = h.subscribe()
	}
	defer cancel()

	conn, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		writeError(w, err)
		return
	}
	defer conn.Close()
	contentType := "application/vnd.docker.multiplexed-stream"
	if tty {
		contentType = "application/vnd.docker.raw-stream"
	}
	if r.Header.Get("Upgrade") != "" {
		fmt.Fprintf(conn, "HTTP/1.1 101 UPGRADED\r\nContent-Type: %s\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n", contentType)
	} else {
		fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: %s\r\n\r\n", contentType)
	}

	// 클라이언트 → 컨테이너 stdin
	if isTrue(q.Get("stdin")) && stdin != nil {
		go func() {
			io.Copy(stdin, buf.Reader)
			if c.Config.StdinOnce && !tty {
				stdin.Close() // echo hi | docker run -i ... 처럼 입력이 끝나면 컨테이너에도 EOF 를 전한다
			}
		}()
	}
	// 컨테이너 stdout/stderr → 클라이언트. 컨테이너가 끝나면 채널이 닫힌다.
	if out == nil {
		return
	}
	for b := range out {
		if _, err := conn.Write(b); err != nil {
			return
		}
	}
	if uc, ok := conn.(*net.UnixConn); ok {
		uc.CloseWrite()
	}
}

func (d *Daemon) containerResize(w http.ResponseWriter, r *http.Request) {
	c, err := d.find(r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	rows, _ := strconv.Atoi(r.URL.Query().Get("h"))
	cols, _ := strconv.Atoi(r.URL.Query().Get("w"))
	c.mu.Lock()
	if c.pty != nil && rows > 0 && cols > 0 {
		resizePTY(c.pty, uint16(rows), uint16(cols))
	}
	c.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

// containerLogs 는 로그 파일을 그대로 흘려보낸다. 파일 자체가 attach 와 같은 프레임 형식이다.
func (d *Daemon) containerLogs(w http.ResponseWriter, r *http.Request) {
	c, err := d.find(r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	q := r.URL.Query()
	wantOut, wantErr := isTrue(q.Get("stdout")), isTrue(q.Get("stderr"))
	follow := isTrue(q.Get("follow"))
	tail := -1
	if n, err := strconv.Atoi(q.Get("tail")); err == nil && n >= 0 {
		tail = n
	}
	c.mu.Lock()
	tty, done, running := c.Config.Tty, c.done, c.State.Status == statusRunning
	c.mu.Unlock()

	if tty {
		w.Header().Set("Content-Type", "application/vnd.docker.raw-stream")
	} else {
		w.Header().Set("Content-Type", "application/vnd.docker.multiplexed-stream")
	}
	w.WriteHeader(http.StatusOK)
	flusher := w.(http.Flusher)
	flusher.Flush()

	f, err := os.Open(c.logPath())
	if err != nil {
		return // 한 번도 시작한 적 없는 컨테이너
	}
	defer f.Close()

	var pending []byte
	first := true
	emit := func() {
		b, _ := io.ReadAll(f)
		pending = append(pending, b...)
		if tty {
			if first && tail >= 0 {
				lines := strings.SplitAfter(string(pending), "\n")
				if len(lines) > tail {
					lines = lines[len(lines)-tail:]
				}
				pending = []byte(strings.Join(lines, ""))
			}
			w.Write(pending)
			pending = nil
		} else {
			frames, rest := parseFrames(pending)
			var keep [][]byte
			for _, fr := range frames {
				if (fr[0] == streamStdout && wantOut) || (fr[0] == streamStderr && wantErr) {
					keep = append(keep, fr)
				}
			}
			if first && tail >= 0 && len(keep) > tail {
				keep = keep[len(keep)-tail:]
			}
			for _, fr := range keep {
				w.Write(fr)
			}
			pending = pending[len(pending)-rest:]
		}
		first = false
		flusher.Flush()
	}

	emit()
	if !follow || !running {
		return
	}
	// -f: 컨테이너가 끝날 때까지 파일 끝을 계속 따라간다.
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-done:
			emit()
			return
		case <-tick.C:
			emit()
		}
	}
}

func (c *Container) statusText() string {
	switch c.State.Status {
	case statusRunning:
		return "Up " + humanDuration(time.Since(c.State.StartedAt))
	case statusExited:
		return fmt.Sprintf("Exited (%d) %s ago", c.State.ExitCode, humanDuration(time.Since(c.State.FinishedAt)))
	default:
		return "Created"
	}
}

func (c *Container) ports() []map[string]any {
	out := []map[string]any{}
	for port, binds := range c.HostConfig.PortBindings {
		num, proto, _ := strings.Cut(port, "/")
		if proto == "" {
			proto = "tcp"
		}
		private, _ := strconv.Atoi(num)
		for _, b := range binds {
			public, _ := strconv.Atoi(b.HostPort)
			ip := b.HostIp
			if ip == "" {
				ip = "0.0.0.0"
			}
			out = append(out, map[string]any{"IP": ip, "PrivatePort": private, "PublicPort": public, "Type": proto})
		}
	}
	return out
}

func (c *Container) networks() map[string]any {
	if c.HostConfig.NetworkMode != "bridge" {
		return map[string]any{c.HostConfig.NetworkMode: map[string]any{}}
	}
	return map[string]any{"bridge": map[string]any{
		"IPAddress":   c.IP,
		"Gateway":     network.Gateway,
		"IPPrefixLen": 24,
		"NetworkID":   network.Bridge,
	}}
}

// containerList 는 docker ps 가 부른다.
func (d *Daemon) containerList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	all := isTrue(q.Get("all"))
	// filters 는 {"status":["exited"]} 또는 옛 형식 {"status":{"exited":true}} 로 온다.
	filters := map[string]map[string]bool{}
	if raw := q.Get("filters"); raw != "" {
		var generic map[string]json.RawMessage
		json.Unmarshal([]byte(raw), &generic)
		for k, v := range generic {
			filters[k] = map[string]bool{}
			var list []string
			var set map[string]bool
			if json.Unmarshal(v, &list) == nil {
				for _, s := range list {
					filters[k][s] = true
				}
			} else if json.Unmarshal(v, &set) == nil {
				filters[k] = set
			}
		}
	}
	if len(filters["status"]) > 0 {
		all = true
	}

	d.mu.Lock()
	list := make([]*Container, 0, len(d.containers))
	for _, c := range d.containers {
		list = append(list, c)
	}
	d.mu.Unlock()
	// 최근에 만든 것이 위로
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j].Created.After(list[j-1].Created); j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}

	out := []map[string]any{}
	for _, c := range list {
		c.mu.Lock()
		show := all || c.State.Status == statusRunning
		if f := filters["status"]; len(f) > 0 && !f[c.State.Status] {
			show = false
		}
		if f := filters["name"]; len(f) > 0 {
			ok := false
			for n := range f {
				ok = ok || strings.Contains(c.Name, strings.TrimPrefix(n, "/"))
			}
			show = show && ok
		}
		if f := filters["id"]; len(f) > 0 {
			ok := false
			for id := range f {
				ok = ok || strings.HasPrefix(c.ID, id)
			}
			show = show && ok
		}
		if show {
			out = append(out, map[string]any{
				"Id":              c.ID,
				"Names":           []string{"/" + c.Name},
				"Image":           c.Config.Image,
				"ImageID":         c.ImageID,
				"Command":         strings.Join(c.Args, " "),
				"Created":         c.Created.Unix(),
				"Ports":           c.ports(),
				"Labels":          nonNil(c.Config.Labels),
				"State":           c.State.Status,
				"Status":          c.statusText(),
				"HostConfig":      map[string]string{"NetworkMode": c.HostConfig.NetworkMode},
				"NetworkSettings": map[string]any{"Networks": c.networks()},
				"Mounts":          []any{},
			})
		}
		c.mu.Unlock()
	}
	writeJSON(w, http.StatusOK, out)
}

func nonNil(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func (d *Daemon) containerInspect(w http.ResponseWriter, r *http.Request) {
	c, err := d.find(r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	portMap := map[string]any{}
	for port, binds := range c.HostConfig.PortBindings {
		portMap[port] = binds
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Id":      c.ID,
		"Created": c.Created.Format(time.RFC3339Nano),
		"Path":    c.Args[0],
		"Args":    c.Args[1:],
		"State": map[string]any{
			"Status":     c.State.Status,
			"Running":    c.State.Status == statusRunning,
			"Paused":     false,
			"Restarting": false,
			"OOMKilled":  c.State.OOMKilled,
			"Dead":       false,
			"Pid":        c.State.Pid,
			"ExitCode":   c.State.ExitCode,
			"Error":      c.State.Error,
			"StartedAt":  c.State.StartedAt.Format(time.RFC3339Nano),
			"FinishedAt": c.State.FinishedAt.Format(time.RFC3339Nano),
		},
		"Image":        c.ImageID,
		"Name":         "/" + c.Name,
		"RestartCount": 0,
		"Driver":       "overlay (handmade)",
		"Platform":     "linux",
		"LogPath":      c.logPath(),
		"Mounts":       []any{},
		"GraphDriver": map[string]any{"Name": "overlay", "Data": map[string]string{
			"UpperDir":  c.dir + "/upper",
			"WorkDir":   c.dir + "/work",
			"MergedDir": c.dir + "/merged",
		}},
		"Config":     c.Config,
		"HostConfig": c.HostConfig,
		"NetworkSettings": map[string]any{
			"IPAddress": c.IP,
			"Gateway":   network.Gateway,
			"Ports":     portMap,
			"Networks":  c.networks(),
		},
	})
}

// ---------- 이미지 ----------

// imageCreate 는 docker pull (fromImage) 과 docker import (fromSrc) 를 둘 다 받는다.
// 응답은 JSON 한 줄씩을 계속 흘려보내는 스트림이고, CLI 가 이걸 진행률 막대로 그린다.
func (d *Daemon) imageCreate(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	started := false
	send := func(v any) {
		if !started {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			started = true
		}
		json.NewEncoder(w).Encode(v)
		w.(http.Flusher).Flush()
	}
	fail := func(err error) {
		if !started {
			code := http.StatusInternalServerError
			if errors.Is(err, image.ErrNotFound) {
				code = http.StatusNotFound
			}
			writeError(w, &apiError{code, err.Error()})
			return
		}
		// 이미 200 을 보낸 뒤라면 스트림 안에 에러를 실어 보낸다.
		send(map[string]any{"error": err.Error(), "errorDetail": map[string]string{"message": err.Error()}})
	}

	if q.Get("fromSrc") != "" {
		name := q.Get("repo")
		if name == "" {
			fail(errf(http.StatusBadRequest, "mango needs a name for imported images: docker import <file> <name>"))
			return
		}
		if tag := q.Get("tag"); tag != "" {
			name += ":" + tag
		}
		img, err := d.images.Import(r.Body, name)
		if err != nil {
			fail(err)
			return
		}
		send(map[string]string{"status": img.ID})
		return
	}

	name := q.Get("fromImage")
	if tag := q.Get("tag"); strings.HasPrefix(tag, "sha256:") {
		name += "@" + tag
	} else if tag != "" {
		name += ":" + tag
	}
	ref, err := image.ParseRef(name)
	if err != nil {
		fail(errf(http.StatusBadRequest, "%v", err))
		return
	}
	lastSent := map[string]time.Time{}
	announced := false
	progress := func(id, status string, current, total int64) {
		if !announced {
			send(map[string]string{"status": "Pulling from " + ref.Repo, "id": ref.Tag})
			announced = true
		}
		msg := map[string]any{"status": status, "id": id, "progressDetail": map[string]int64{}}
		if status == "Downloading" {
			// 너무 자주 보내면 CLI 가 바빠지니 레이어마다 0.2초에 한 번만.
			if time.Since(lastSent[id]) < 200*time.Millisecond && current < total {
				return
			}
			lastSent[id] = time.Now()
			msg["progressDetail"] = map[string]int64{"current": current, "total": total}
		}
		send(msg)
	}
	img, err := d.images.Pull(r.Context(), name, progress)
	if err != nil {
		fail(err)
		return
	}
	if img.Digest != "" {
		send(map[string]string{"status": "Digest: " + img.Digest})
	}
	send(map[string]string{"status": "Status: Downloaded newer image for " + ref.String()})
}

func (d *Daemon) imageList(w http.ResponseWriter, r *http.Request) {
	out := []map[string]any{}
	for _, img := range d.images.List() {
		out = append(out, map[string]any{
			"Id":          img.ID,
			"ParentId":    "",
			"RepoTags":    append([]string{}, img.Tags...),
			"RepoDigests": []string{},
			"Created":     img.Created.Unix(),
			"Size":        img.Size,
			"SharedSize":  -1,
			"VirtualSize": img.Size,
			"Labels":      map[string]string{},
			"Containers":  -1,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (d *Daemon) imageInspect(w http.ResponseWriter, r *http.Request) {
	name, ok := strings.CutSuffix(r.PathValue("name"), "/json")
	if !ok {
		writeError(w, errf(http.StatusNotImplemented, "mango does not implement GET %s (yet)", r.URL.Path))
		return
	}
	img, err := d.images.Get(name)
	if err != nil {
		writeError(w, errf(http.StatusNotFound, "No such image: %s", name))
		return
	}
	layers := make([]string, len(img.Layers))
	for i, l := range img.Layers {
		layers[i] = "sha256:" + l
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Id":           img.ID,
		"RepoTags":     append([]string{}, img.Tags...),
		"RepoDigests":  []string{},
		"Created":      img.Created.Format(time.RFC3339Nano),
		"Architecture": img.Arch,
		"Os":           "linux",
		"Size":         img.Size,
		"Config":       img.Config,
		"RootFS":       map[string]any{"Type": "layers", "Layers": layers},
	})
}

func (d *Daemon) imageRemove(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	img, err := d.images.Get(name)
	if err != nil {
		writeError(w, errf(http.StatusNotFound, "No such image: %s", name))
		return
	}
	d.mu.Lock()
	for _, c := range d.containers {
		if c.ImageID == img.ID {
			d.mu.Unlock()
			writeError(w, errf(http.StatusConflict, "conflict: unable to remove image %s: container %s is using it", name, c.ID[:12]))
			return
		}
	}
	d.mu.Unlock()
	if _, err := d.images.Remove(name); err != nil {
		writeError(w, err)
		return
	}
	out := []map[string]string{}
	for _, t := range img.Tags {
		out = append(out, map[string]string{"Untagged": t})
	}
	out = append(out, map[string]string{"Deleted": img.ID})
	writeJSON(w, http.StatusOK, out)
}
