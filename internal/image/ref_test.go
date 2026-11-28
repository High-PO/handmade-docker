package image

import "testing"

func TestParseRef(t *testing.T) {
	cases := []struct {
		in, registry, repo, tag, str string
	}{
		{"alpine", "docker.io", "library/alpine", "latest", "alpine:latest"},
		{"alpine:3.22", "docker.io", "library/alpine", "3.22", "alpine:3.22"},
		{"grafana/grafana:11.0.0", "docker.io", "grafana/grafana", "11.0.0", "grafana/grafana:11.0.0"},
		{"docker.io/library/nginx", "docker.io", "library/nginx", "latest", "nginx:latest"},
		{"ghcr.io/high-po/app:v1", "ghcr.io", "high-po/app", "v1", "ghcr.io/high-po/app:v1"},
		{"localhost:5000/demo", "localhost:5000", "demo", "latest", "localhost:5000/demo:latest"},
		{"public.ecr.aws/docker/library/busybox", "public.ecr.aws", "docker/library/busybox", "latest", "public.ecr.aws/docker/library/busybox:latest"},
	}
	for _, c := range cases {
		r, err := ParseRef(c.in)
		if err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		if r.Registry != c.registry || r.Repo != c.repo || r.Tag != c.tag || r.String() != c.str {
			t.Errorf("%s → %+v (%s), 기대: %s %s %s (%s)", c.in, r, r.String(), c.registry, c.repo, c.tag, c.str)
		}
	}

	r, err := ParseRef("alpine@sha256:abc")
	if err != nil || r.Digest != "sha256:abc" || r.Tag != "" || r.reference() != "sha256:abc" {
		t.Errorf("digest 참조 해석 실패: %+v %v", r, err)
	}
	if _, err := ParseRef(""); err == nil {
		t.Error("빈 이름은 에러여야 함")
	}
}
