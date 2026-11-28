#!/usr/bin/env bash
# Docker 도 runc 도 mango 도 없이, 리눅스 기본 명령만으로 컨테이너를 만든다.
# mango 가 Go 로 하는 일을 손으로 하면 이렇게 된다는 걸 보여 주는 스크립트.
#
#   sudo scripts/by-hand.sh <rootfs 디렉터리> [명령...]
#
# rootfs 준비 예:
#   mkdir rootfs && docker export $(docker create alpine) | tar -C rootfs -xf -
set -euo pipefail

ROOTFS=$(readlink -f "${1:?사용법: by-hand.sh <rootfs 디렉터리> [명령...]}"); shift || true
[ $# -gt 0 ] || set -- /bin/sh
[ "$(id -u)" = 0 ] || { echo "root 로 실행하세요 (sudo)"; exit 1; }

ID=hand$$
WORK=$(mktemp -d /tmp/$ID.XXXXXX)
BRIDGE=hand0; GATEWAY=10.98.0.1; ADDR=10.98.0.2
CG=/sys/fs/cgroup/$ID

cleanup() {
  ip netns del "$ID" 2>/dev/null || true          # netns 가 사라지면 veth 도 같이 사라진다
  ip link del "$BRIDGE" 2>/dev/null || true
  iptables -t nat -D POSTROUTING -s 10.98.0.0/24 ! -o "$BRIDGE" -j MASQUERADE 2>/dev/null || true
  iptables -D FORWARD -i "$BRIDGE" -j ACCEPT 2>/dev/null || true
  iptables -D FORWARD -o "$BRIDGE" -j ACCEPT 2>/dev/null || true
  [ -d "$CG" ] && rmdir "$CG" 2>/dev/null || true
  rm -rf "$WORK"
}
trap cleanup EXIT

# 1. overlayfs: rootfs 는 읽기 전용으로 깔고, 쓰는 건 upper 로 보낸다.
mkdir -p "$WORK"/{upper,work,merged}

# 2. 네트워크: 브리지 + veth 한 쌍 + NAT
ip link add "$BRIDGE" type bridge
ip addr add "$GATEWAY/24" dev "$BRIDGE"
ip link set "$BRIDGE" up
ip netns add "$ID"                                  # 이름 붙은 네트워크 네임스페이스
ip link add "veth$$" type veth peer name eth0 netns "$ID"
ip link set "veth$$" master "$BRIDGE"
ip link set "veth$$" up
ip -n "$ID" link set lo up
ip -n "$ID" addr add "$ADDR/24" dev eth0
ip -n "$ID" link set eth0 up
ip -n "$ID" route add default via "$GATEWAY"
echo 1 > /proc/sys/net/ipv4/ip_forward
iptables -t nat -I POSTROUTING -s 10.98.0.0/24 ! -o "$BRIDGE" -j MASQUERADE
iptables -I FORWARD -i "$BRIDGE" -j ACCEPT
iptables -I FORWARD -o "$BRIDGE" -j ACCEPT

# 3. cgroup v2: 디렉터리를 만들고 파일에 숫자를 쓰는 게 전부다.
HAVE_CG=0
if [ -f /sys/fs/cgroup/cgroup.controllers ]; then
  mkdir "$CG"
  echo $((100 * 1024 * 1024)) > "$CG/memory.max" 2>/dev/null || true   # 메모리 100MB
  echo 0 > "$CG/memory.swap.max" 2>/dev/null || true                   # 스왑으로 도망가지 못하게
  echo 50 > "$CG/pids.max" 2>/dev/null || true                         # 프로세스 50개
  HAVE_CG=1
else
  echo "(cgroup v2 가 아니라서 리소스 제한은 건너뜁니다)" >&2
fi

# 4. 네임스페이스 안으로 들어가서 rootfs 를 조립하고 pivot_root 한다.
#    서브셸이 먼저 cgroup 에 들어가고, 그 상태로 exec 하므로 컨테이너 전체가 제한을 물려받는다.
(
  [ "$HAVE_CG" = 1 ] && echo "$BASHPID" > "$CG/cgroup.procs"
  exec ip netns exec "$ID" \
    unshare --mount --uts --ipc --pid --fork \
    sh -c '
      set -e
      rootfs=$1 work=$2; shift 2
      mount -t overlay overlay -o "lowerdir=$rootfs,upperdir=$work/upper,workdir=$work/work" "$work/merged"
      mount -t proc proc "$work/merged/proc"
      mount --rbind /dev "$work/merged/dev"          # 간단히 호스트 /dev 를 통째로 빌려 쓴다
      echo "nameserver 1.1.1.1" > "$work/merged/etc/resolv.conf"
      hostname handmade
      mkdir -p "$work/merged/.old"
      cd "$work/merged"
      pivot_root . .old
      cd /
      umount -l /.old
      rmdir /.old
      exec env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin TERM="${TERM:-xterm}" HOME=/root "$@"
    ' sh "$ROOTFS" "$WORK" "$@"
)
