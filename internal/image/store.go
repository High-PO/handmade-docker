package image

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

var ErrNotFound = errors.New("이미지를 찾을 수 없음")

// Config 는 이미지에 박혀 있는 기본 실행 설정이다. (Dockerfile 의 ENV, CMD, ENTRYPOINT, WORKDIR)
type Config struct {
	Env        []string `json:"Env"`
	Cmd        []string `json:"Cmd"`
	Entrypoint []string `json:"Entrypoint"`
	WorkingDir string   `json:"WorkingDir"`
}

type Image struct {
	ID       string    `json:"id"`     // "sha256:..." 설정 파일의 digest
	Tags     []string  `json:"tags"`   // "alpine:latest"
	Digest   string    `json:"digest"` // 레지스트리의 manifest digest
	Layers   []string  `json:"layers"` // 레이어 디렉터리 이름, 아래 → 위
	Config   Config    `json:"config"`
	Created  time.Time `json:"created"`
	Size     int64     `json:"size"`
	Arch     string    `json:"arch"`
	Imported bool      `json:"imported,omitempty"`
}

// Store 는 디스크에 풀어 둔 이미지들을 관리한다.
//
//	<root>/images.json      이미지 목록
//	<root>/layers/<digest>  풀어 놓은 레이어 (overlayfs 의 lowerdir 로 그대로 쓴다)
type Store struct {
	root   string
	mu     sync.Mutex
	images []*Image
}

func NewStore(root string) (*Store, error) {
	s := &Store{root: root}
	if err := os.MkdirAll(filepath.Join(root, "layers"), 0o700); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(root, "images.json"))
	if err == nil {
		if err := json.Unmarshal(b, &s.images); err != nil {
			return nil, fmt.Errorf("images.json 이 깨짐: %w", err)
		}
	}
	return s, nil
}

func (s *Store) save() error {
	b, _ := json.MarshalIndent(s.images, "", "  ")
	tmp := filepath.Join(s.root, "images.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.root, "images.json"))
}

// LayerPaths 는 이미지의 레이어 디렉터리 절대 경로를 아래 → 위 순서로 돌려준다.
func (s *Store) LayerPaths(img *Image) []string {
	out := make([]string, len(img.Layers))
	for i, l := range img.Layers {
		out[i] = filepath.Join(s.root, "layers", l)
	}
	return out
}

func (s *Store) List() []*Image {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]*Image(nil), s.images...)
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

// Get 은 이름("alpine", "alpine:3.20") 이나 ID 앞부분으로 이미지를 찾는다.
func (s *Store) Get(name string) (*Image, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.get(name)
}

func (s *Store) get(name string) (*Image, error) {
	if ref, err := ParseRef(name); err == nil {
		for _, img := range s.images {
			for _, t := range img.Tags {
				if t == ref.String() {
					return img, nil
				}
			}
			if ref.Digest != "" && img.Digest == ref.Digest {
				return img, nil
			}
		}
	}
	id := strings.TrimPrefix(name, "sha256:")
	if len(id) >= 4 {
		for _, img := range s.images {
			if strings.HasPrefix(strings.TrimPrefix(img.ID, "sha256:"), id) {
				return img, nil
			}
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
}

// add 는 이미지를 목록에 넣는다. 같은 태그를 쓰던 예전 이미지에서는 태그를 떼어 낸다.
func (s *Store) add(img *Image) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var kept []*Image
	for _, old := range s.images {
		if old.ID == img.ID {
			for _, t := range old.Tags {
				if !contains(img.Tags, t) {
					img.Tags = append(img.Tags, t)
				}
			}
			continue
		}
		var tags []string
		for _, t := range old.Tags {
			if !contains(img.Tags, t) {
				tags = append(tags, t)
			}
		}
		old.Tags = tags
		kept = append(kept, old)
	}
	s.images = append(kept, img)
	return s.save()
}

// Remove 는 이미지를 지우고, 더는 아무도 안 쓰는 레이어 디렉터리도 지운다.
func (s *Store) Remove(name string) (*Image, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	img, err := s.get(name)
	if err != nil {
		return nil, err
	}
	inUse := map[string]bool{}
	var kept []*Image
	for _, other := range s.images {
		if other == img {
			continue
		}
		kept = append(kept, other)
		for _, l := range other.Layers {
			inUse[l] = true
		}
	}
	s.images = kept
	for _, l := range img.Layers {
		if !inUse[l] {
			os.RemoveAll(filepath.Join(s.root, "layers", l))
		}
	}
	return img, s.save()
}

// Progress 는 pull 진행 상황을 바깥(API 응답 스트림)에 알려 주는 콜백이다.
type Progress func(id, status string, current, total int64)

// Pull 은 레지스트리에서 이미지를 받아 온다.
func (s *Store) Pull(ctx context.Context, name string, progress Progress) (*Image, error) {
	ref, err := ParseRef(name)
	if err != nil {
		return nil, err
	}
	if progress == nil {
		progress = func(string, string, int64, int64) {}
	}
	reg := newRegistry(ref)

	// 1. manifest: 레이어 목록을 알아낸다.
	m, digest, err := reg.manifest(ctx)
	if err != nil {
		return nil, err
	}

	// 2. config: 기본 CMD, ENV 같은 실행 설정.
	body, err := reg.blob(ctx, m.Config.Digest)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(body)
	body.Close()
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Architecture string    `json:"architecture"`
		Created      time.Time `json:"created"`
		Config       Config    `json:"config"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("이미지 config 해석 실패: %w", err)
	}

	// 3. 레이어: 없는 것만 받아서 디렉터리로 풀어 둔다.
	img := &Image{
		ID:      m.Config.Digest,
		Tags:    []string{ref.String()},
		Digest:  digest,
		Config:  cfg.Config,
		Created: cfg.Created,
		Arch:    cfg.Architecture,
	}
	if ref.Tag == "" {
		img.Tags = nil
	}
	for _, l := range m.Layers {
		hexd := strings.TrimPrefix(l.Digest, "sha256:")
		short := hexd
		if len(short) > 12 {
			short = short[:12]
		}
		img.Layers = append(img.Layers, hexd)
		img.Size += l.Size
		dir := filepath.Join(s.root, "layers", hexd)
		if _, err := os.Stat(dir); err == nil {
			progress(short, "Already exists", 0, 0)
			continue
		}
		progress(short, "Pulling fs layer", 0, 0)
		if err := s.pullLayer(ctx, reg, l, dir, func(n int64) { progress(short, "Downloading", n, l.Size) }); err != nil {
			return nil, fmt.Errorf("레이어 %s: %w", short, err)
		}
		progress(short, "Pull complete", 0, 0)
	}
	if err := s.add(img); err != nil {
		return nil, err
	}
	return img, nil
}

func (s *Store) pullLayer(ctx context.Context, reg *registry, l descriptor, dir string, onRead func(int64)) error {
	body, err := reg.blob(ctx, l.Digest)
	if err != nil {
		return err
	}
	defer body.Close()

	// 받으면서 동시에 sha256 을 계산해, 다 받은 뒤 digest 와 맞는지 확인한다.
	h := sha256.New()
	src := &countingReader{r: io.TeeReader(body, h), fn: onRead}
	tmp := dir + ".tmp"
	os.RemoveAll(tmp)
	defer os.RemoveAll(tmp)
	if err := extractLayer(src, tmp); err != nil {
		return err
	}
	io.Copy(io.Discard, src) // tar 끝 뒤에 남은 패딩까지 읽어야 해시가 맞는다
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != l.Digest {
		return fmt.Errorf("digest 불일치: 기대 %s, 실제 %s", l.Digest, got)
	}
	return os.Rename(tmp, dir)
}

// Import 는 rootfs tar 하나를 레이어 한 장짜리 이미지로 만든다. (docker import)
// 레지스트리에 못 나가는 환경에서 `docker export` 로 뽑은 tar 를 넣을 때 쓴다.
func (s *Store) Import(r io.Reader, name string) (*Image, error) {
	ref, err := ParseRef(name)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	src := &countingReader{r: io.TeeReader(r, h)}
	tmp, err := os.MkdirTemp(filepath.Join(s.root, "layers"), "import-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	if err := extractLayer(src, tmp); err != nil {
		return nil, err
	}
	io.Copy(io.Discard, src)
	layer := hex.EncodeToString(h.Sum(nil))
	dir := filepath.Join(s.root, "layers", layer)
	if _, err := os.Stat(dir); err != nil {
		if err := os.Rename(tmp, dir); err != nil {
			return nil, err
		}
	}
	// 레이어 내용이 같으면 같은 이미지 ID 가 나오도록, 레이어 digest 로 ID 를 만든다.
	id := sha256.Sum256([]byte("mango-import:" + layer))
	img := &Image{
		ID:       "sha256:" + hex.EncodeToString(id[:]),
		Tags:     []string{ref.String()},
		Layers:   []string{layer},
		Config:   Config{Cmd: []string{"/bin/sh"}},
		Created:  time.Now().UTC(),
		Size:     src.n,
		Arch:     runtime.GOARCH,
		Imported: true,
	}
	if err := s.add(img); err != nil {
		return nil, err
	}
	return img, nil
}

type countingReader struct {
	r  io.Reader
	n  int64
	fn func(int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.fn != nil && n > 0 {
		c.fn(c.n)
	}
	return n, err
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
