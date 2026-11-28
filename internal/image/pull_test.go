package image

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

// 레이어를 풀 때 테스트 바이너리 자신이 `untar` 인자로 다시 실행된다.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "untar" {
		UntarMain(os.Args[2:])
		return
	}
	os.Exit(m.Run())
}

type entry struct {
	name, body, link string
	typ              byte
}

func makeLayer(t *testing.T, entries []entry) (blob []byte, digest string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: 0o644, Linkname: e.link}
		switch e.typ {
		case tar.TypeDir:
			hdr.Mode = 0o755
		case tar.TypeReg:
			hdr.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(e.body))
	}
	tw.Close()
	gz.Close()
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), "sha256:" + hex.EncodeToString(sum[:])
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// 토큰 인증, 멀티 아키텍처 index, 레이어 2장(whiteout 포함)을 갖춘 가짜 레지스트리로
// pull 전체 흐름을 확인한다.
func TestPullFromFakeRegistry(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("chroot, mknod, trusted.* xattr 때문에 root 가 필요함")
	}

	layer1, d1 := makeLayer(t, []entry{
		{name: "etc/", typ: tar.TypeDir},
		{name: "etc/keep", typ: tar.TypeReg, body: "keep"},
		{name: "etc/gone", typ: tar.TypeReg, body: "gone"},
		{name: "data/", typ: tar.TypeDir},
		{name: "data/old", typ: tar.TypeReg, body: "old"},
		{name: "bin/", typ: tar.TypeDir},
		{name: "bin/busybox", typ: tar.TypeReg, body: "#!"},
		{name: "bin/sh", typ: tar.TypeSymlink, link: "busybox"},
		{name: "../../escape", typ: tar.TypeReg, body: "should stay inside the layer dir"},
	})
	layer2, d2 := makeLayer(t, []entry{
		{name: "etc/", typ: tar.TypeDir},
		{name: "etc/.wh.gone", typ: tar.TypeReg},
		{name: "data/", typ: tar.TypeDir},
		{name: "data/.wh..wh..opq", typ: tar.TypeReg},
		{name: "data/new", typ: tar.TypeReg, body: "new"},
	})
	config := []byte(`{"architecture":"` + runtime.GOARCH + `","os":"linux","created":"2026-01-02T03:04:05Z",
		"config":{"Env":["PATH=/bin","FOO=bar"],"Cmd":["/bin/sh"],"WorkingDir":"/data"}}`)
	man, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     mtOCIManifest,
		"config":        map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": digestOf(config), "size": len(config)},
		"layers": []map[string]any{
			{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": d1, "size": len(layer1)},
			{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": d2, "size": len(layer2)},
		},
	})
	index, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     mtOCIIndex,
		"manifests": []map[string]any{
			{"mediaType": mtOCIManifest, "digest": "sha256:other", "platform": map[string]string{"os": "linux", "architecture": "s390x"}},
			{"mediaType": mtOCIManifest, "digest": digestOf(man), "platform": map[string]string{"os": "linux", "architecture": runtime.GOARCH}},
		},
	})
	blobs := map[string][]byte{d1: layer1, d2: layer2, digestOf(config): config}

	var tokenRequests int
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenRequests++
			if r.URL.Query().Get("scope") != "repository:demo/app:pull" {
				http.Error(w, "bad scope", http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, `{"token":"letmein"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer letmein" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="fake",scope="repository:demo/app:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/v2/demo/app/manifests/v1":
			w.Header().Set("Docker-Content-Digest", digestOf(index))
			w.Write(index)
		case r.URL.Path == "/v2/demo/app/manifests/"+digestOf(man):
			w.Write(man)
		case strings.HasPrefix(r.URL.Path, "/v2/demo/app/blobs/"):
			if b, ok := blobs[strings.TrimPrefix(r.URL.Path, "/v2/demo/app/blobs/")]; ok {
				w.Write(b)
				return
			}
			fallthrough
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	root := t.TempDir()
	store, err := NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	name := strings.TrimPrefix(srv.URL, "http://") + "/demo/app:v1"
	var statuses []string
	img, err := store.Pull(context.Background(), name, func(id, status string, _, _ int64) {
		if status != "Downloading" {
			statuses = append(statuses, status)
		}
	})
	if err != nil {
		t.Fatalf("pull 실패: %v", err)
	}
	if tokenRequests != 1 {
		t.Errorf("토큰은 한 번만 받아야 하는데 %d번 요청함", tokenRequests)
	}
	if got := strings.Join(statuses, ","); got != "Pulling fs layer,Pull complete,Pulling fs layer,Pull complete" {
		t.Errorf("진행 상태가 이상함: %s", got)
	}
	if img.ID != digestOf(config) || len(img.Layers) != 2 || img.Config.WorkingDir != "/data" || img.Config.Cmd[0] != "/bin/sh" {
		t.Errorf("이미지 정보가 이상함: %+v", img)
	}
	if img.Digest != digestOf(index) {
		t.Errorf("digest = %s", img.Digest)
	}

	layers := store.LayerPaths(img)
	// 경로 탈출 시도는 레이어 디렉터리 안에 갇혀야 한다.
	if _, err := os.Stat(filepath.Join(layers[0], "escape")); err != nil {
		t.Errorf("../../escape 가 레이어 안에 풀리지 않음: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "escape")); err == nil {
		t.Error("../../escape 가 레이어 밖으로 나감")
	}
	if target, _ := os.Readlink(filepath.Join(layers[0], "bin/sh")); target != "busybox" {
		t.Errorf("심볼릭 링크가 이상함: %q", target)
	}
	// whiteout 은 0:0 문자 장치로, opaque 는 xattr 로 바뀌어 있어야 한다.
	var st syscall.Stat_t
	if err := syscall.Lstat(filepath.Join(layers[1], "etc/gone"), &st); err != nil || st.Mode&syscall.S_IFMT != syscall.S_IFCHR || st.Rdev != 0 {
		t.Errorf("whiteout 이 0:0 문자 장치가 아님: mode=%o rdev=%d err=%v", st.Mode, st.Rdev, err)
	}
	buf := make([]byte, 8)
	if n, err := syscall.Getxattr(filepath.Join(layers[1], "data"), "trusted.overlay.opaque", buf); err != nil || string(buf[:n]) != "y" {
		t.Errorf("opaque xattr 가 없음: %q %v", buf[:n], err)
	}

	// 실제로 overlayfs 로 합쳐서 "지워진 것처럼" 보이는지 확인한다.
	merged, upper, work := filepath.Join(root, "m"), filepath.Join(root, "u"), filepath.Join(root, "w")
	for _, d := range []string{merged, upper, work} {
		os.Mkdir(d, 0o755)
	}
	opts := fmt.Sprintf("lowerdir=%s:%s,upperdir=%s,workdir=%s", layers[1], layers[0], upper, work)
	if err := syscall.Mount("overlay", merged, "overlay", 0, opts); err != nil {
		t.Skipf("이 환경에서는 overlay 마운트를 할 수 없음: %v", err)
	}
	defer syscall.Unmount(merged, 0)
	for path, want := range map[string]bool{"etc/keep": true, "etc/gone": false, "data/old": false, "data/new": true} {
		_, err := os.Stat(filepath.Join(merged, path))
		if (err == nil) != want {
			t.Errorf("merged/%s: 존재=%v, 기대=%v", path, err == nil, want)
		}
	}

	// 한 번 더 받으면 레이어는 다시 받지 않는다.
	statuses = nil
	if _, err := store.Pull(context.Background(), name, func(id, status string, _, _ int64) { statuses = append(statuses, status) }); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(statuses, ","); got != "Already exists,Already exists" {
		t.Errorf("두 번째 pull 상태: %s", got)
	}
	if got, err := store.Get(name); err != nil || got.ID != img.ID {
		t.Errorf("이름으로 다시 찾기 실패: %v", err)
	}
	if len(store.List()) != 1 {
		t.Errorf("이미지가 중복 등록됨: %d", len(store.List()))
	}
}

func TestPullNotFound(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	store, _ := NewStore(t.TempDir())
	_, err := store.Pull(context.Background(), strings.TrimPrefix(srv.URL, "http://")+"/nope:v1", nil)
	if err == nil || !strings.Contains(err.Error(), ErrNotFound.Error()) {
		t.Errorf("없는 이미지는 ErrNotFound 여야 함: %v", err)
	}
}
