package image

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strings"
)

// 레지스트리가 돌려줄 수 있는 manifest 종류. Accept 헤더에 전부 적어 보낸다.
const (
	mtDockerList     = "application/vnd.docker.distribution.manifest.list.v2+json"
	mtOCIIndex       = "application/vnd.oci.image.index.v1+json"
	mtDockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	mtOCIManifest    = "application/vnd.oci.image.manifest.v1+json"
)

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	Platform  *struct {
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
	} `json:"platform,omitempty"`
}

// manifest 는 "이 이미지는 설정 파일 하나와 레이어 N개로 되어 있다"는 목록이다.
// 멀티 아키텍처 이미지는 manifest 대신 index(manifest 들의 목록)가 먼저 온다.
type manifest struct {
	MediaType string       `json:"mediaType"`
	Config    descriptor   `json:"config"`
	Layers    []descriptor `json:"layers"`
	Manifests []descriptor `json:"manifests"` // index 일 때만
}

// registry 는 Registry HTTP API v2 클라이언트다. 익명 pull 만 한다.
type registry struct {
	ref    Ref
	scheme string
	token  string
	http   *http.Client
}

func newRegistry(ref Ref) *registry {
	scheme := "https"
	host, _, _ := strings.Cut(ref.Registry, ":")
	if host == "localhost" || host == "127.0.0.1" {
		scheme = "http" // 로컬 테스트용 레지스트리
	}
	return &registry{ref: ref, scheme: scheme, http: http.DefaultClient}
}

func (c *registry) url(kind, id string) string {
	return fmt.Sprintf("%s://%s/v2/%s/%s/%s", c.scheme, c.ref.apiHost(), c.ref.Repo, kind, id)
}

// get 은 요청을 보내고, 401 이 오면 토큰을 받아서 한 번 더 보낸다.
//
// Docker Hub 는 익명 pull 에도 토큰을 요구한다. 순서는 이렇다.
//  1. 그냥 요청 → 401 + "WWW-Authenticate: Bearer realm=...,service=...,scope=..."
//  2. realm 주소에 service, scope 를 붙여 GET → {"token": "..."}
//  3. Authorization: Bearer <token> 을 달고 다시 요청
func (c *registry) get(ctx context.Context, rawURL, accept string) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			challenge := resp.Header.Get("WWW-Authenticate")
			resp.Body.Close()
			if err := c.authenticate(ctx, challenge); err != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnauthorized {
				return nil, fmt.Errorf("%w: %s", ErrNotFound, c.ref)
			}
			return nil, fmt.Errorf("레지스트리 응답 %s: %s", resp.Status, strings.TrimSpace(string(body)))
		}
		return resp, nil
	}
}

func (c *registry) authenticate(ctx context.Context, challenge string) error {
	scheme, params, _ := strings.Cut(challenge, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return fmt.Errorf("지원하지 않는 인증 방식: %q", challenge)
	}
	kv := map[string]string{}
	for _, part := range strings.Split(params, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		kv[k] = strings.Trim(v, `"`)
	}
	q := url.Values{}
	q.Set("service", kv["service"])
	scope := kv["scope"]
	if scope == "" {
		scope = "repository:" + c.ref.Repo + ":pull"
	}
	q.Set("scope", scope)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, kv["realm"]+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("토큰 발급 실패: %s", resp.Status)
	}
	var out struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return err
	}
	if c.token = out.Token; c.token == "" {
		c.token = out.AccessToken
	}
	return nil
}

// manifest 는 이 머신의 아키텍처에 맞는 manifest 를 찾아 준다.
// 돌려주는 digest 는 태그가 가리키는 최상위 manifest(또는 index)의 것이다.
func (c *registry) manifest(ctx context.Context) (*manifest, string, error) {
	accept := strings.Join([]string{mtOCIIndex, mtDockerList, mtOCIManifest, mtDockerManifest}, ", ")
	m, digest, err := c.fetchManifest(ctx, c.ref.reference(), accept)
	if err != nil {
		return nil, "", err
	}
	if len(m.Manifests) > 0 {
		// index 다. linux/<내 아키텍처> 용 manifest 를 골라서 한 번 더 받는다.
		var pick string
		for _, d := range m.Manifests {
			if d.Platform != nil && d.Platform.OS == "linux" && d.Platform.Architecture == runtime.GOARCH {
				pick = d.Digest
				break
			}
		}
		if pick == "" {
			return nil, "", fmt.Errorf("%s 에 linux/%s 용 이미지가 없음", c.ref, runtime.GOARCH)
		}
		if m, _, err = c.fetchManifest(ctx, pick, accept); err != nil {
			return nil, "", err
		}
	}
	if m.Config.Digest == "" {
		return nil, "", fmt.Errorf("이해할 수 없는 manifest 형식: %s", m.MediaType)
	}
	return m, digest, nil
}

func (c *registry) fetchManifest(ctx context.Context, reference, accept string) (*manifest, string, error) {
	resp, err := c.get(ctx, c.url("manifests", reference), accept)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	var m manifest
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return nil, "", err
	}
	return &m, resp.Header.Get("Docker-Content-Digest"), nil
}

// blob 은 레이어나 설정 파일의 본문을 스트림으로 돌려준다.
func (c *registry) blob(ctx context.Context, digest string) (io.ReadCloser, error) {
	resp, err := c.get(ctx, c.url("blobs", digest), "")
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}
