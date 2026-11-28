// Package image 는 이미지를 받아서(pull) 레이어 디렉터리로 풀어 두는 부분이다.
//
// 이미지는 결국 "tar 파일 몇 개 + 설정 JSON 하나"다.
// 레지스트리에서 manifest 를 받아 레이어 목록을 알아내고, 레이어(tar.gz)를 하나씩 받아
// 디렉터리에 풀어 두면 그게 overlayfs 의 lowerdir 이 된다.
package image

import (
	"fmt"
	"strings"
)

// Ref 는 "nginx:1.27", "ghcr.io/foo/bar@sha256:..." 같은 이미지 이름을 쪼갠 것이다.
type Ref struct {
	Registry string // "docker.io", "ghcr.io"
	Repo     string // "library/alpine"
	Tag      string // "latest"
	Digest   string // "sha256:..." (있으면 Tag 보다 우선)
}

// ParseRef 는 docker 와 같은 규칙으로 이름을 해석한다.
// 첫 조각에 점이나 콜론이 있거나 localhost 면 레지스트리 주소로 보고,
// 아니면 Docker Hub 로 본다. Docker Hub 에서 슬래시가 없는 이름은 library/ 밑이다.
func ParseRef(s string) (Ref, error) {
	if s == "" {
		return Ref{}, fmt.Errorf("이미지 이름이 비어 있음")
	}
	r := Ref{Registry: "docker.io"}
	rest := s
	if i := strings.Index(rest, "@"); i >= 0 {
		r.Digest = rest[i+1:]
		rest = rest[:i]
	}
	if i := strings.Index(rest, "/"); i >= 0 {
		first := rest[:i]
		if strings.ContainsAny(first, ".:") || first == "localhost" {
			r.Registry = first
			rest = rest[i+1:]
		}
	}
	// 태그의 콜론은 마지막 슬래시 뒤에 있어야 한다. (localhost:5000/foo 의 콜론은 포트)
	if i := strings.LastIndex(rest, ":"); i > strings.LastIndex(rest, "/") {
		r.Tag = rest[i+1:]
		rest = rest[:i]
	}
	if rest == "" || strings.ContainsAny(rest, " \t") {
		return Ref{}, fmt.Errorf("이미지 이름이 이상함: %q", s)
	}
	if r.Registry == "docker.io" && !strings.Contains(rest, "/") {
		rest = "library/" + rest
	}
	r.Repo = rest
	if r.Tag == "" && r.Digest == "" {
		r.Tag = "latest"
	}
	return r, nil
}

// Name 은 사람이 쓰는 짧은 이름이다. docker images 의 REPOSITORY 칸.
func (r Ref) Name() string {
	if r.Registry == "docker.io" {
		return strings.TrimPrefix(r.Repo, "library/")
	}
	return r.Registry + "/" + r.Repo
}

// String 은 "alpine:latest" 처럼 태그까지 붙인 이름이다.
func (r Ref) String() string {
	if r.Tag != "" {
		return r.Name() + ":" + r.Tag
	}
	return r.Name() + "@" + r.Digest
}

// apiHost 는 실제로 HTTP 요청을 보낼 주소다. docker.io 만 예외적으로 이름이 다르다.
func (r Ref) apiHost() string {
	if r.Registry == "docker.io" {
		return "registry-1.docker.io"
	}
	return r.Registry
}

// reference 는 manifest 를 가리킬 때 쓰는 값 (digest 가 있으면 digest).
func (r Ref) reference() string {
	if r.Digest != "" {
		return r.Digest
	}
	return r.Tag
}
