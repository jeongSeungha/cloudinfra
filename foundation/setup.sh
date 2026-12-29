#!/bin/sh
# 파운데이션: cloudinfra를 설치하기 전에 기기를 준비한다. 프로그램보다 먼저 돌린다.
#   sh foundation/setup.sh            준비한다 (설치가 필요하면 하나씩 묻는다)
#   sh foundation/setup.sh --check    바꾸지 않고 상태만 본다
#   sh foundation/setup.sh --yes      묻지 않고 준비한다
#   sh foundation/setup.sh --with-caddy   HTTPS를 받을 Caddy도 준비한다
#   sh foundation/setup.sh --with-tools   운영할 때 쓰는 도구도 준비한다 (vim, nano, nc, ssh, ip, ifconfig)
#
# 지원하는 운영체제는 안드로이드 계열(Termux, pkg)과 우분투 계열(apt-get)이다. 어느 것인지는 스스로 가린다.
# 다른 운영체제에서는 패키지를 설치하지 않고 무엇이 없는지만 알려 준다.
#
# 하는 일: 프로그램과 스크립트가 부르는 명령을 모두 확인하고, 없는 것은 그 패키지를 설치한다.
# 설치 폴더와 백업 폴더를 만들고, 운영 스크립트(status, backup, update)를 설치 폴더에 둔다.
# 포트, 저장 공간, 폰이 잠들지 않게 하는 설정을 살핀다. 폰의 시스템 설정은 바꾸지 않고 알려 주기만 한다.
# 프로그램을 설치하거나 바꾸지는 않는다 (update.sh를 부르지 않는다). 여러 번 돌려도 같은 결과다. 끝나면 설치 폴더에 표시(.foundation)를 남기고, 프로그램 설치(install.sh)는 이 표시를 본다.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
. "$here/lib.sh"

CHECK=0; CADDY=0; TOOLS=0
for a in "$@"; do
  case "$a" in
    --check) CHECK=1 ;;
    --yes) ASSUME_YES=1 ;;
    --with-caddy) CADDY=1 ;;
    --with-tools) TOOLS=1 ;;
    *) die "모르는 옵션: $a (쓸 수 있는 것: --check, --yes, --with-caddy, --with-tools)" ;;
  esac
done

# 운영체제마다 패키지를 설치하는 방법이 다르다. lib.sh가 가린 OS_FAMILY를 따른다.
SUDO=""; [ "$(id -u)" = 0 ] || SUDO="sudo "
case "$OS_FAMILY" in
  android) installer="pkg install -y" ;;
  ubuntu) installer="${SUDO}apt-get install -y" ;;
  macos) installer="brew install" ;;
  *) installer="" ;; # 지원하지 않는 운영체제: 무엇이 없는지만 알려 주고 설치하지 않는다
esac
APT_FRESH=0

# need <명령> <패키지> <설명>: 명령이 없으면 그 패키지를 설치한다 (--check면 알리기만 한다).
# 명령 앞에 ?가 붙은 것은 프로그램이 쓰지 않는 운영 도구다. 없으면 문제가 아니라 주의로 센다.
need() {
  miss=bad
  case "$1" in \?*) miss=warn; set -- "${1#?}" "$2" "$3" ;; esac
  if have "$1"; then ok "$3 ($1)"; return 0; fi
  if [ -z "$installer" ]; then $miss "$3이(가) 없습니다 ($1). 이 운영체제에서는 직접 설치해야 합니다"; return 0; fi
  if [ "$CHECK" = 1 ]; then $miss "$3이(가) 없습니다: $installer $2"; return 0; fi
  if ask "$3이(가) 없습니다. 설치할까요? ($installer $2)"; then
    if [ "$OS_FAMILY" = ubuntu ] && [ "$APT_FRESH" = 0 ]; then
      ${SUDO}apt-get update || true # 패키지 목록이 오래되면 설치가 404로 실패한다
      APT_FRESH=1
    fi
    $installer "$2" || { $miss "$2 설치에 실패했습니다"; return 0; }
    have "$1" && ok "$3을(를) 설치했습니다" || $miss "$2을(를) 설치했지만 $1이(가) 보이지 않습니다"
  else
    $miss "$3이(가) 없습니다: $installer $2"
  fi
}

say "cloudinfra 파운데이션 $(foundation_version "$here")$([ "$CHECK" = 1 ] && printf ' (확인만)')"
say "운영체제: $OS_NAME"
case "$OS_FAMILY" in
  android) say "  안드로이드 계열입니다. 패키지는 pkg로 설치합니다." ;;
  ubuntu) say "  우분투 계열입니다 (데비안 포함). 패키지는 apt-get으로 설치합니다$([ -n "$SUDO" ] && printf ' (sudo가 비밀번호를 물을 수 있습니다)')." ;;
  macos) say "  맥입니다. 개발과 시험에만 씁니다 (지원하는 것은 우분투 계열과 안드로이드 계열입니다)." ;;
  *) warn "지원하지 않는 운영체제입니다 (지원: 우분투 계열, 안드로이드 계열). 패키지를 설치하지 않고 무엇이 없는지만 알려 줍니다." ;;
esac
say ""
say "1. 필요한 프로그램 (없으면 설치합니다)"
# 프로그램과 스크립트들이 부르는 명령을 모두 확인한다. 줄마다 "명령 패키지 설명"이고, 패키지 이름은 운영체제마다 다르다.
# 패키지가 끌고 오는 라이브러리(MariaDB의 openssl, zstd, ncurses 등)는 패키지 관리자가 함께 설치한다.
case "$OS_FAMILY" in
  android)
    # Termux를 처음 깔면 대부분 들어 있지만, 지웠을 수 있으니 빠짐없이 본다
    needs="mariadbd mariadb MariaDB_서버
mariadb-install-db mariadb MariaDB_초기화_도구
mariadb-dump mariadb MariaDB_내보내기_도구
mariadb mariadb MariaDB_클라이언트
curl curl curl
sv termux-services 서비스_관리_(runit)
bash bash bash
tar tar tar
gzip gzip gzip
sed sed sed
awk gawk awk
grep grep grep
od coreutils 기본_도구_(coreutils)
stty coreutils 터미널_설정_(stty)
ps procps 프로세스_도구_(procps)
pgrep procps 프로세스_찾기_(pgrep)
df termux-tools Termux_기본_도구
termux-wake-lock termux-tools 잠들지_않게_하는_도구
?busybox busybox 작은_유틸리티_모음_(busybox)"
    tools="?vim vim 편집기_(vim,_vi)
?nano nano 편집기_(nano)
?nc netcat-openbsd 포트_확인_(nc)
?ssh openssh SSH
?ip iproute2 네트워크_도구_(ip)
?ifconfig net-tools 네트워크_도구_(ifconfig)" ;;
  ubuntu)
    # 우분투는 서버와 클라이언트가 다른 패키지다. 기본 도구는 운영체제에 들어 있지만 최소 설치에는 빠진 것이 있다
    needs="mariadbd mariadb-server MariaDB_서버
mariadb-install-db mariadb-server MariaDB_초기화_도구
mariadb-dump mariadb-client MariaDB_내보내기_도구
mariadb mariadb-client MariaDB_클라이언트
curl curl curl
bash bash bash
tar tar tar
gzip gzip gzip
sed sed sed
awk gawk awk
grep grep grep
od coreutils 기본_도구_(coreutils)
stty coreutils 터미널_설정_(stty)
ps procps 프로세스_도구_(procps)
pgrep procps 프로세스_찾기_(pgrep)
systemctl systemd 서비스_관리_(systemd)
?busybox busybox 작은_유틸리티_모음_(busybox)"
    tools="?vim vim 편집기_(vim,_vi)
?nano nano 편집기_(nano)
?nc netcat-openbsd 포트_확인_(nc)
?ssh openssh-client SSH
?ip iproute2 네트워크_도구_(ip)
?ifconfig net-tools 네트워크_도구_(ifconfig)" ;;
  macos)
    needs="mariadbd mariadb MariaDB_서버
mariadb-install-db mariadb MariaDB_초기화_도구
mariadb-dump mariadb MariaDB_내보내기_도구
mariadb mariadb MariaDB_클라이언트
curl curl curl"
    tools="?vim vim 편집기_(vim,_vi)
?nano nano 편집기_(nano)
?nc netcat 포트_확인_(nc)" ;;
  *)
    needs="mariadbd - MariaDB_서버
mariadb-install-db - MariaDB_초기화_도구
mariadb-dump - MariaDB_내보내기_도구
mariadb - MariaDB_클라이언트
curl - curl
bash - bash
tar - tar
gzip - gzip
awk - awk
ps - ps
pgrep - pgrep"
    tools="" ;;
esac
[ "$CADDY" = 1 ] && needs="$needs
caddy caddy Caddy_(HTTPS)"
[ "$TOOLS" = 1 ] && needs="$needs
$tools"
# 목록은 3번으로 읽는다. 표준 입력은 설치할지 묻는 데 쓴다.
while read -r cmd pkg desc <&3; do
  [ -n "$cmd" ] || continue
  need "$cmd" "$pkg" "$(printf '%s' "$desc" | tr '_' ' ')"
done 3<<LIST
$needs
LIST
if [ "$OS_FAMILY" = ubuntu ] && have systemctl && systemctl is-active --quiet mariadb 2>/dev/null; then
  warn "운영체제의 MariaDB 서비스가 돌고 있습니다 (3306 포트). cloudinfra는 자기 것을 따로 띄우므로 쓰지 않습니다. 끄려면: ${SUDO}systemctl disable --now mariadb"
fi

say ""
say "2. 폴더"
for d in "$CI_HOME" "$CI_BACKUPS"; do
  if [ -d "$d" ]; then ok "$d"
  elif [ "$CHECK" = 1 ]; then warn "$d 폴더가 아직 없습니다 (준비하면 만듭니다)"
  else mkdir -p "$d" && chmod 700 "$d" && ok "$d 폴더를 만들었습니다"
  fi
done
if [ "$CHECK" = 0 ] && [ "$here" != "$CI_HOME/foundation" ]; then
  put_foundation "$here"
  ok "운영 스크립트를 $CI_HOME/foundation 에 두었습니다"
fi

say ""
say "3. 기기 상태"
free=$(free_mb "$HOME")
if [ -z "$free" ]; then warn "남은 저장 공간을 알 수 없습니다 (2GB 이상을 권합니다)"
elif [ "$free" -ge 2048 ]; then ok "남은 저장 공간 $((free / 1024))GB"
else warn "남은 저장 공간이 ${free}MB입니다 (2GB 이상을 권합니다)"; fi

# 이미 서비스가 떠 있으면 포트는 그 서비스의 것이다
if health 2 >/dev/null; then
  ok "cloudinfra가 이미 돌고 있습니다 (포트 확인은 건너뜁니다)"
else
  port=$(env_get PORT 7300)
  # 7301과 7302는 합의 저장소가 쓴다 (PEER_URL, CONSENSUS_CLIENT_URL로 바꿀 수 있다)
  for p in "$port" 7301 7302 "$(env_get MARIADB_PORT 3307)"; do
    case "$(port_state "$p")" in
      busy) warn "포트 $p을(를) 다른 프로그램이 쓰고 있습니다 (env에서 다른 포트를 정해야 합니다)" ;;
      free) ok "포트 $p 비어 있음" ;;
      *) warn "포트 $p이(가) 비어 있는지 확인하지 못했습니다 (nc나 bash가 없습니다)" ;;
    esac
  done
fi

if [ "$PLATFORM" = termux ]; then
  say ""
  say "4. 폰이 서버로 버티게 하는 것 (알려 주기만 합니다. 폰 설정은 직접 바꿔야 합니다)"
  if [ -d "$SVDIR" ] && pgrep runsvdir >/dev/null 2>&1; then ok "서비스 관리자(runsvdir)가 돌고 있습니다"
  else warn "서비스 관리자가 돌고 있지 않습니다. Termux를 완전히 닫았다 다시 열면 시작합니다"; fi
  if grep -qs termux-wake-lock "$HOME/.bashrc" "$HOME/.termux/boot"/* 2>/dev/null; then ok "잠들지 않게 하는 설정(termux-wake-lock)이 있습니다"
  else warn "termux-wake-lock이 설정돼 있지 않습니다. ~/.bashrc나 ~/.termux/boot/ 의 스크립트에 넣으세요"; fi
  if [ -d "$HOME/.termux/boot" ] && [ -n "$(ls "$HOME/.termux/boot" 2>/dev/null)" ]; then ok "부팅 스크립트(~/.termux/boot)가 있습니다"
  else warn "부팅 스크립트가 없습니다. 폰을 다시 켜면 서비스가 올라오지 않습니다 (Termux:Boot 앱과 ~/.termux/boot/ 스크립트가 필요합니다)"; fi
  say "  [참고] 배터리 최적화에서 Termux를 빼고, 최근 앱 목록에서 Termux를 잠가 두세요."
  say "  [참고] 화면이 꺼지면 Wi-Fi 수신이 1초까지 늦어지는 폰이 있습니다. 여러 노드로 묶기 전에 다른 노드에서 ping으로 재 보세요."
fi

say ""
if [ "${FAILED:-0}" -gt 0 ]; then
  say "문제 ${FAILED}개, 주의 ${WARNED:-0}개. 문제를 풀고 다시 돌리세요."
  exit 1
fi
if [ "$CHECK" = 1 ]; then
  say "문제 없음 (주의 ${WARNED:-0}개). 바꾼 것은 없습니다."
  exit 0
fi
printf 'prepared=%s\nos=%s\nfoundation=%s\n' "$(stamp)" "$OS_FAMILY" "$(foundation_version "$here")" > "$CI_MARK"
say "준비가 끝났습니다 (주의 ${WARNED:-0}개). 이제 프로그램을 설치합니다: sh install.sh"
