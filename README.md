# handmade-docker

손으로 만든 미니 Docker입니다. 바이너리 이름은 `mango`입니다.

컨테이너가 결국 `clone`, `mount`, `pivot_root`, `execve` 같은 평범한 시스템 콜의 조합이라는 걸 직접 확인해 보려고 만들었습니다. 네임스페이스, overlayfs, cgroup v2, veth/bridge, 레지스트리 pull, 그리고 Docker Engine API까지 표준 라이브러리만으로 구현했습니다. 외부 Go 의존성은 없습니다.

Docker Engine API를 흉내 내기 때문에 **진짜 `docker` CLI를 그대로 붙여서** 쓸 수 있습니다.

```console
$ sudo mango daemon &
$ export DOCKER_HOST=unix:///run/mango.sock

$ docker run --rm alpine echo hello
Unable to find image 'alpine:latest' locally
latest: Pulling from library/alpine
...
hello

$ docker run -d --name web -p 8080:80 -m 64m nginx:alpine
$ docker ps
$ docker logs web
$ docker stop web && docker rm web
```

> 공부용 장난감입니다. 보안 격리를 목표로 하지 않습니다 (capability, seccomp, user namespace 없음). 운영 환경이나 쿠버네티스 노드에서 돌리지 마세요.

관련 글: [커널은 컨테이너라는 개념을 모른다?](https://blog.itmango.net/64)

## 구조

진짜 Docker와 나란히 놓으면 이렇습니다.

```
docker CLI ──HTTP/unix socket──▶ dockerd ──▶ containerd ──▶ containerd-shim ──▶ runc ──▶ 컨테이너
docker CLI ──HTTP/unix socket──▶ mango daemon ─────────────────────────▶ mango init ──▶ 컨테이너
```

| 진짜 Docker | 여기서는 | 코드 |
|---|---|---|
| dockerd (Engine API) | `mango daemon` | `internal/daemon` |
| containerd-shim (프로세스 부모 노릇, 입출력 중계) | 데몬이 직접 한다 | `internal/daemon/container.go`, `stream.go` |
| runc (네임스페이스, pivot_root, exec) | `mango run`, `mango init` | `internal/container` |
| overlay2 스토리지 드라이버 | 레이어를 디렉터리로 풀어서 overlayfs 마운트 | `internal/image`, `internal/container/init.go` |
| libnetwork (bridge, veth, NAT) | `ip`, `iptables` 명령 호출 | `internal/network` |
| cgroup 드라이버 | `/sys/fs/cgroup/mango/<id>` 에 직접 쓰기 | `internal/cgroup` |

컨테이너 하나가 뜨는 순서입니다.

1. 데몬이 `/proc/self/exe init` 을 `CLONE_NEWNS | NEWUTS | NEWIPC | NEWPID | NEWNET` 플래그로 실행합니다.
2. 자식은 파이프에서 설정이 올 때까지 멈춰 있습니다. 그 사이 데몬이 자식 PID를 cgroup에 넣고 veth 한쪽을 자식의 네트워크 네임스페이스로 보냅니다.
3. 자식이 설정을 받으면 overlayfs로 rootfs를 조립하고 `/proc`, `/dev`, `/sys` 를 붙입니다.
4. `pivot_root` 로 루트를 갈아 끼우고 옛 루트를 떼어 냅니다.
5. `execve` 로 사용자 명령이 됩니다. 이 프로세스가 컨테이너입니다.

## 설치

리눅스(커널 5.x 이상)와 root 권한이 필요합니다. `ip`(iproute2)와 `iptables` 명령을 사용합니다.

[릴리즈 페이지](https://github.com/High-PO/handmade-docker/releases)에서 바이너리를 받거나 직접 빌드합니다.

```bash
git clone https://github.com/High-PO/handmade-docker
cd handmade-docker
make build          # Go 1.22 이상
sudo install mango /usr/local/bin/
```

## 사용법

### 1. 데몬 + docker CLI

```bash
sudo mango daemon                       # 기본 소켓: /run/mango.sock, 저장소: /var/lib/mango
export DOCKER_HOST=unix:///run/mango.sock
sudo -E docker run -it --rm alpine sh   # 소켓이 root 소유라 docker 도 root 로
```

데몬은 들어오는 요청을 전부 로그로 찍습니다. `docker run` 한 번에 CLI가 어떤 API를 어떤 순서로 부르는지 볼 수 있습니다.

```
HEAD /_ping
POST /v1.47/containers/create
POST /v1.47/containers/1aee.../attach?stderr=1&stdout=1&stream=1
POST /v1.47/containers/1aee.../wait?condition=next-exit
POST /v1.47/containers/1aee.../start
```

레지스트리에 나갈 수 없는 환경이면 rootfs tar를 직접 넣을 수 있습니다.

```bash
docker import alpine-rootfs.tar alpine
```

### 2. 데몬 없이 컨테이너 하나만

rootfs 디렉터리만 있으면 됩니다. runc 를 직접 쓰는 것과 비슷합니다.

```bash
mkdir rootfs && docker export $(docker create alpine) | tar -C rootfs -xf -
sudo mango run --hostname hello --memory 100m --pids 50 --net rootfs sh
```

### 3. 셸 명령만으로

`scripts/by-hand.sh` 는 mango 도 쓰지 않고 `unshare`, `mount`, `pivot_root`, `ip` 만으로 같은 일을 합니다.

```bash
sudo scripts/by-hand.sh rootfs
```

### 정리

```bash
sudo mango cleanup    # mango0 브리지, iptables 규칙, /sys/fs/cgroup/mango 삭제
sudo rm -rf /var/lib/mango
```

## 되는 것

| docker 명령 | 비고 |
|---|---|
| `pull` | 익명 pull. Docker Hub, public.ecr.aws 처럼 Registry API v2 를 쓰는 곳. 멀티 아키텍처 이미지에서 내 아키텍처 선택 |
| `import` | rootfs tar 를 레이어 한 장짜리 이미지로 |
| `images`, `rmi`, `image inspect` | |
| `run`, `create`, `start` | `-d`, `-i`, `-t`, `--rm`, `--name`, `--hostname`, `-e`, `-w`, `--entrypoint` |
| `run -m`, `--cpus`, `--pids-limit` | cgroup v2 필요 |
| `run -p 8080:80` | TCP만. 데몬 안의 유저스페이스 프록시로 중계 |
| `run -v /host:/container[:ro]` | 절대 경로 bind mount 만 |
| `run --network bridge\|host\|none` | 기본 bridge (`mango0`, 10.99.0.0/24) |
| `ps`, `inspect`, `logs` (`-f`, `--tail`), `wait` | |
| `stop`, `kill`, `restart`, `rm` (`-f`) | |
| `version`, `info` | |

## 안 되는 것

- `docker exec`: 이미 있는 네임스페이스에 들어가려면 `setns` 가 필요한데, 멀티스레드인 Go 런타임에서는 마운트 네임스페이스에 `setns` 할 수 없습니다. runc 가 C 코드(nsexec)를 품고 있는 이유입니다. 여기서는 구현하지 않고 501 을 돌려줍니다.
- `docker build`, `cp`, `stats`, `network`, `volume`, compose
- 이미지에 지정된 `USER`, `--user`, `--privileged`, capability, seccomp: 항상 root 로, 권한을 줄이지 않고 실행합니다.
- 이름 붙은 볼륨, UDP 포트 게시, IPv6, 컨테이너끼리 이름으로 찾기(DNS)
- 로그인 필요한 레지스트리, zstd 로 압축된 레이어
- 데몬 재시작 후 컨테이너 유지: shim 이 없어서 데몬이 꺼지면 컨테이너도 같이 종료됩니다.
- cgroup v1 호스트에서는 리소스 제한을 걸 수 없습니다. (제한 없이 실행은 됩니다)
- `-t` 의 pty 를 호스트 쪽 devpts 에서 만들기 때문에 컨테이너 안에서 `tty` 명령은 "not a tty" 라고 답합니다. 셸 사용에는 지장이 없습니다.

지원하지 않는 API가 오면 조용히 무시하지 않고 에러를 돌려줍니다.

## 테스트

```bash
make test             # 단위 테스트 (가짜 레지스트리로 pull, whiteout 처리 등). sudo 사용
make e2e              # 진짜 docker CLI 를 붙여서 run/ps/logs/stop/네트워크/cgroup 확인
```

CI(GitHub Actions)에서는 cgroup v2 호스트에서 Docker Hub pull, 리소스 제한, OOM kill, NAT 까지 확인합니다.

## 디렉터리

```
cmd/mango/            진입점: run, daemon, cleanup + 내부용 init, untar
internal/container/   네임스페이스 생성(부모)과 rootfs 조립·pivot_root·exec(자식)
internal/cgroup/      cgroup v2 제한
internal/network/     bridge, veth, NAT, IP 할당, 포트 프록시
internal/image/       레지스트리 클라이언트, 레이어 풀기, 이미지 저장소
internal/daemon/      Docker Engine API 서버와 컨테이너 생명주기
scripts/by-hand.sh    셸 명령만으로 컨테이너 만들기
scripts/e2e.sh        docker CLI 로 돌리는 통합 테스트
```

저장소(`/var/lib/mango`)는 이렇게 생겼습니다.

```
images.json                      이미지 목록
layers/<sha256>/                 풀어 놓은 레이어 (overlayfs lowerdir)
containers/<id>/container.json   컨테이너 기록
containers/<id>/container.log    stdout/stderr (docker 의 멀티플렉스 프레임 그대로)
containers/<id>/upper/           컨테이너가 쓴 파일 (overlayfs upperdir)
```

## 릴리즈 만들기

태그를 푸시하면 GitHub Actions가 바이너리를 빌드하고 통합 테스트를 돌린 뒤 릴리즈를 만듭니다.

```bash
git tag v0.1.0 && git push origin v0.1.0
```

Actions 탭의 `release` 워크플로를 직접 실행해도 됩니다. 릴리즈 노트는 `docs/releases/<버전>.md` 가 있으면 그걸 쓰고, 없으면 자동 생성합니다.
