#!/usr/bin/env bash
# 진짜 docker CLI 를 mango 데몬에 붙여서 처음부터 끝까지 돌려 보는 테스트.
#
#   sudo scripts/e2e.sh [mango 바이너리 경로]
#
# 환경 변수
#   E2E_ROOTFS_TAR=alpine.tar   레지스트리에 못 나가는 환경에서, pull 대신 이 tar 를 docker import 한다.
#                               (이때는 인터넷이 필요한 테스트를 건너뛴다)
set -uo pipefail

MANGO=$(readlink -f "${1:-./mango}")
[ "$(id -u)" = 0 ] || { echo "root 로 실행하세요 (sudo)"; exit 1; }
command -v docker >/dev/null || { echo "docker CLI 가 필요합니다"; exit 1; }

ROOT=$(mktemp -d /tmp/mango-e2e.XXXXXX)
SOCK=$ROOT/mango.sock
export DOCKER_HOST=unix://$SOCK
unset DOCKER_CONTEXT

"$MANGO" daemon --socket "$SOCK" --root "$ROOT/data" >"$ROOT/daemon.log" 2>&1 &
DAEMON=$!

PASS=0; FAIL=0
cleanup() {
  docker ps -aq 2>/dev/null | xargs -r docker rm -f >/dev/null 2>&1
  kill "$DAEMON" 2>/dev/null; wait "$DAEMON" 2>/dev/null
  if [ "$FAIL" -gt 0 ]; then echo "----- 데몬 로그 (마지막 60줄) -----"; tail -60 "$ROOT/daemon.log"; fi
  rm -rf "$ROOT"
}
trap cleanup EXIT

ok()   { PASS=$((PASS+1)); echo "  ok    $1"; }
fail() { FAIL=$((FAIL+1)); echo "  FAIL  $1"; [ $# -gt 1 ] && echo "        $2"; }
# check "설명" "기대값" "실제값"
check() { if [ "$2" = "$3" ]; then ok "$1"; else fail "$1" "기대: [$2] 실제: [$3]"; fi; }
# has "설명" "포함되어야 할 문자열" "전체 출력"
has()   { if grep -qF -- "$2" <<<"$3"; then ok "$1"; else fail "$1" "[$2] 가 없음: $3"; fi; }
section() { echo; echo "== $1"; }

for _ in $(seq 50); do [ -S "$SOCK" ] && break; sleep 0.1; done
[ -S "$SOCK" ] || { echo "데몬이 뜨지 않음"; cat "$ROOT/daemon.log"; exit 1; }

ONLINE=1
section "docker version / 이미지 준비"
has "CLI 가 mango 를 서버로 인식" "handmade-docker" "$(docker version 2>&1)"
if [ -n "${E2E_ROOTFS_TAR:-}" ]; then
  ONLINE=0
  docker import "$E2E_ROOTFS_TAR" alpine >/dev/null && ok "docker import" || fail "docker import"
else
  out=$(docker pull alpine 2>&1); echo "$out" | sed 's/^/        /'
  has "docker pull alpine (Docker Hub)" "Downloaded newer image for alpine:latest" "$out"
fi
has "docker images 에 alpine 이 보임" "alpine" "$(docker images 2>&1)"

section "실행과 종료 코드"
check "stdout 이 그대로 온다" "hello" "$(docker run --rm alpine echo hello 2>/dev/null)"
check "stderr 는 stdout 과 섞이지 않는다" "" "$(docker run --rm alpine sh -c 'echo err >&2' 2>/dev/null)"
docker run --rm alpine sh -c 'exit 7'; check "종료 코드 전달" 7 $?
docker run --rm alpine nosuchcommand >/dev/null 2>&1; check "없는 명령은 127" 127 $?
check "stdin 파이프 (-i)" "piped" "$(echo piped | docker run -i --rm alpine cat)"
if command -v script >/dev/null; then
  has "TTY (-it)" "TTY_OK" "$(script -qec "docker run -it --rm alpine sh -c 'test -t 0 && echo TTY_OK'" /dev/null 2>&1)"
fi

section "격리"
check "PID 네임스페이스: 내가 1번" 1 "$(docker run --rm alpine sh -c 'echo $$')"
check "프로세스가 나밖에 안 보인다" "/proc/1" "$(docker run --rm alpine sh -c 'echo /proc/[0-9]*')"
check "UTS 네임스페이스: --hostname" "handmade" "$(docker run --rm --hostname handmade alpine hostname)"
has "rootfs 가 이미지의 것 (pivot_root)" "Alpine" "$(docker run --rm alpine cat /etc/os-release)"
check "호스트 파일이 안 보인다" "" "$(docker run --rm alpine ls "$ROOT" 2>/dev/null)"
docker run --name writer alpine sh -c 'echo secret > /only-here' >/dev/null
check "쓴 파일은 다른 컨테이너에 안 보인다 (overlay upper)" "" "$(docker run --rm alpine cat /only-here 2>/dev/null)"
docker start -a writer >/dev/null 2>&1
check "같은 컨테이너를 다시 시작하면 남아 있다" "secret" "$(cat "$ROOT"/data/containers/*/upper/only-here 2>/dev/null)"
docker rm writer >/dev/null

section "백그라운드 실행, ps, logs, stop, rm"
id=$(docker run -d --name bg alpine sh -c 'echo started; exec sleep 300')
check "run -d 는 64자 ID 를 준다" 64 "${#id}"
sleep 0.5
has "docker ps 에 보인다" "bg" "$(docker ps)"
pid=$(docker inspect bg --format '{{.State.Pid}}')
check "호스트에서는 평범한 프로세스로 보인다" "sleep 300" "$(tr '\0' ' ' </proc/"$pid"/cmdline | sed 's/ $//')"
check "그 부모는 mango 데몬이다 (shim 없음)" "$DAEMON" "$(awk '{print $4}' /proc/"$pid"/stat)"
check "docker logs" "started" "$(docker logs bg 2>&1)"
start=$(date +%s); docker stop -t 1 bg >/dev/null; took=$(( $(date +%s) - start ))
[ "$took" -ge 1 ] && [ "$took" -le 4 ] && ok "PID 1 은 SIGTERM 을 무시해서 timeout 후 SIGKILL (${took}s)" || fail "docker stop 시간" "${took}s"
has "종료 코드 137 (128+SIGKILL)" "Exited (137)" "$(docker ps -a)"
docker rm bg >/dev/null; check "docker rm 후 목록에서 사라진다" "" "$(docker ps -aq)"
docker run -d --name dup alpine sleep 300 >/dev/null
has "같은 이름은 409" "already in use" "$(docker run -d --name dup alpine sleep 1 2>&1)"
has "실행 중이면 rm 거절" "container is running" "$(docker rm dup 2>&1)"
docker rm -f dup >/dev/null; check "rm -f" "" "$(docker ps -aq)"

section "네트워크"
has "eth0 에 10.99.0.x 주소" "inet 10.99.0." "$(docker run --rm alpine ip -4 addr show eth0)"
has "기본 게이트웨이는 브리지" "default via 10.99.0.1" "$(docker run --rm alpine ip route)"
has "게이트웨이(호스트)까지 ping" "1 packets received" "$(docker run --rm alpine ping -c1 -W2 10.99.0.1 2>&1)"
docker run -d --name web -p 18080:80 alpine sh -c 'while true; do printf "HTTP/1.0 200 OK\r\n\r\nhello from $(hostname)\n" | nc -l -p 80; done' >/dev/null
sleep 0.5
short=$(docker inspect web --format '{{.Config.Hostname}}')
check "-p 18080:80 으로 호스트에서 접속" "hello from $short" "$(curl -s -m 5 --noproxy '*' http://127.0.0.1:18080/)"
has "docker ps 의 PORTS" "0.0.0.0:18080->80/tcp" "$(docker ps)"
docker rm -f web >/dev/null
check "--network none 은 lo 만" 1 "$(docker run --rm --network none alpine sh -c 'ip link | grep -c mtu')"
check "컨테이너가 끝나면 veth 도 사라진다" 0 "$(ip -o link | grep -c ' veth')"
if [ "$ONLINE" = 1 ]; then
  has "컨테이너에서 인터넷 (NAT + DNS)" "Example Domain" "$(docker run --rm alpine wget -q -T 10 -O - http://example.com 2>&1)"
fi

section "bind mount (-v)"
mkdir -p "$ROOT/share"; echo from-host > "$ROOT/share/file"
check "호스트 디렉터리가 보인다" "from-host" "$(docker run --rm -v "$ROOT/share:/mnt/share" alpine cat /mnt/share/file)"
docker run --rm -v "$ROOT/share:/mnt/share" alpine sh -c 'echo from-container > /mnt/share/out'
check "컨테이너가 쓴 파일이 호스트에 보인다" "from-container" "$(cat "$ROOT/share/out")"
has ":ro 는 쓰기 거절" "Read-only" "$(docker run --rm -v "$ROOT/share:/mnt/share:ro" alpine sh -c 'echo x > /mnt/share/nope' 2>&1)"
has "이름 붙은 볼륨은 거절" "not supported" "$(docker run --rm -v data:/data alpine true 2>&1)"

section "cgroup v2 리소스 제한"
if [ -f /sys/fs/cgroup/cgroup.controllers ]; then
  id=$(docker run -d -m 64m --cpus 0.5 --pids-limit 20 alpine sleep 300)
  cg=/sys/fs/cgroup/mango/$id
  check "memory.max" 67108864 "$(cat "$cg/memory.max")"
  check "cpu.max" "50000 100000" "$(cat "$cg/cpu.max")"
  check "pids.max" 20 "$(cat "$cg/pids.max")"
  has "컨테이너 프로세스가 그 cgroup 에 있다" "/mango/$id" "$(cat /proc/"$(docker inspect "$id" --format '{{.State.Pid}}')"/cgroup)"
  docker rm -f "$id" >/dev/null
  [ ! -d "$cg" ] && ok "컨테이너가 끝나면 cgroup 디렉터리도 지워진다" || fail "cgroup 디렉터리가 남음" "$cg"
  docker run --name oom -m 32m alpine sh -c 'tail /dev/zero' >/dev/null 2>&1; check "메모리를 넘기면 OOM kill (137)" 137 $?
  check "inspect 의 OOMKilled" "true" "$(docker inspect oom --format '{{.State.OOMKilled}}')"
  docker rm oom >/dev/null
  out=$(docker run --rm --pids-limit 10 alpine sh -c 'for i in $(seq 30); do sleep 2 & done; wait' 2>&1)
  has "pids.max 를 넘으면 fork 실패" "fork" "$out"
else
  echo "  skip  cgroup v2 가 아님"
  has "제한을 걸면 솔직하게 에러" "cgroup v2" "$(docker run --rm -m 64m alpine true 2>&1)"
  check "실패한 --rm 컨테이너는 남지 않는다" "" "$(docker ps -aq)"
fi

if [ "$ONLINE" = 1 ]; then
  section "여러 레이어 이미지 / 다른 레지스트리"
  out=$(docker pull nginx:alpine 2>&1)
  has "docker pull nginx:alpine" "Downloaded newer image" "$out"
  layers=$(docker inspect nginx:alpine --format '{{len .RootFS.Layers}}' 2>/dev/null)
  [ "${layers:-0}" -gt 1 ] && ok "레이어 ${layers}장" || fail "레이어 수" "$layers"
  docker run -d --name nginx -p 18081:80 nginx:alpine >/dev/null
  page=""; for _ in $(seq 30); do page=$(curl -s -m 2 --noproxy '*' http://127.0.0.1:18081/) && [ -n "$page" ] && break; sleep 0.3; done
  has "nginx 가 뜨고 응답한다 (이미지의 ENTRYPOINT/CMD 사용)" "Welcome to nginx" "$page"
  docker rm -f nginx >/dev/null
  out=$(docker pull public.ecr.aws/docker/library/busybox:latest 2>&1)
  if grep -q "429" <<<"$out"; then
    # 익명 pull 은 레지스트리 쪽 사용량 제한에 걸릴 수 있다. 우리 코드 문제가 아니므로 건너뛴다.
    echo "  skip  public.ecr.aws 가 요청 제한(429)을 걸어서 건너뜀"
  else
    has "Docker Hub 가 아닌 레지스트리 (public.ecr.aws)" "Downloaded newer image" "$out"
    check "그 이미지로 실행" "ok" "$(docker run --rm public.ecr.aws/docker/library/busybox:latest echo ok)"
  fi
  has "사용 중이 아니면 docker rmi" "Deleted" "$(docker rmi nginx:alpine 2>&1)"
fi

section "구현하지 않은 것"
docker run -d --name x alpine sleep 300 >/dev/null
has "docker exec 는 501 로 솔직하게" "does not implement" "$(docker exec x ls 2>&1)"
has "--user 는 거절" "not supported" "$(docker run --rm --user 1000 alpine id 2>&1)"
docker rm -f x >/dev/null

section "뒷정리"
check "남은 컨테이너 없음" "" "$(docker ps -aq)"
check "남은 컨테이너 디렉터리 없음" 0 "$(ls "$ROOT/data/containers" | wc -l)"
check "호스트 마운트 목록에 흔적 없음" 0 "$(grep -c "$ROOT" /proc/mounts)"

echo
echo "결과: 통과 $PASS, 실패 $FAIL"
[ "$FAIL" = 0 ]
