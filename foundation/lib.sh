# foundation의 스크립트들이 함께 쓰는 것. 실행하지 않고 `. lib.sh`로 읽어 들인다.
# 여기서 정하는 것: 어느 운영체제인지(OS_FAMILY, OS_NAME, PLATFORM), 설치 폴더(CI_HOME), 백업 폴더(CI_BACKUPS),
# 그리고 서비스를 다루는 함수들(svc_*, backup_*). 서비스 관리자는 안드로이드가 runit, 우분투 계열이 systemd다.

say()  { printf '%s\n' "$*"; }
ok()   { printf '  [확인] %s\n' "$*"; }
warn() { printf '  [주의] %s\n' "$*"; WARNED=$((${WARNED:-0} + 1)); }
bad()  { printf '  [문제] %s\n' "$*"; FAILED=$((${FAILED:-0} + 1)); }
die()  { printf '%s\n' "$*" >&2; exit 1; }
have() { command -v "$1" >/dev/null 2>&1; }

# ask "질문" → 0이면 예. ASSUME_YES=1이면 묻지 않고 예. 터미널이 아니면 아니오.
ask() {
  [ "${ASSUME_YES:-0}" = 1 ] && return 0
  [ -t 0 ] || return 1
  printf '%s [y/N] ' "$1"
  read -r reply || return 1
  case "$reply" in y|Y|yes|YES) return 0 ;; *) return 1 ;; esac
}

# 어느 운영체제인가. 패키지를 설치하는 방법과 패키지 이름이 여기서 갈린다.
#   OS_FAMILY  android (Termux), ubuntu (우분투와 데비안 계열), macos (개발용), other (지원하지 않음)
#   OS_NAME    사람이 읽을 이름 (예: "Ubuntu 24.04.1 LTS", "Android 16 (Termux)")
#   PLATFORM   서비스를 다루는 방법: termux (runit), linux, macos
# 지원하는 것은 android와 ubuntu다. 리눅스는 /etc/os-release의 ID와 ID_LIKE로 가린다.
# (시험할 때는 OS_RELEASE_FILE로 다른 파일을 읽게 한다.)
os_release() { sed -n "s/^$1=//p" "${OS_RELEASE_FILE:-/etc/os-release}" 2>/dev/null | head -1 | tr -d '"'; }
if [ -n "${TERMUX_VERSION:-}" ] || [ -d /data/data/com.termux/files/usr ]; then
  PLATFORM=termux; OS_FAMILY=android
  OS_NAME="Android $(getprop ro.build.version.release 2>/dev/null || echo '?') (Termux)"
elif [ "$(uname -s)" = Darwin ] && [ -z "${OS_RELEASE_FILE:-}" ]; then
  PLATFORM=macos; OS_FAMILY=macos
  OS_NAME="macOS $(sw_vers -productVersion 2>/dev/null || echo '?')"
else
  PLATFORM=linux
  OS_NAME=$(os_release PRETTY_NAME); OS_NAME=${OS_NAME:-$(uname -s)}
  case " $(os_release ID) $(os_release ID_LIKE) " in
    *" ubuntu "*|*" debian "*) OS_FAMILY=ubuntu ;;
    *) OS_FAMILY=other ;;
  esac
fi

CI_HOME=${CLOUDINFRA_HOME:-$HOME/cloudinfra}
CI_BACKUPS=${CLOUDINFRA_BACKUPS:-$CI_HOME/backups}
CI_MARK=$CI_HOME/.foundation
if [ "$PLATFORM" = termux ]; then
  SVDIR=${SVDIR:-${PREFIX:-/data/data/com.termux/files/usr}/var/service}
  export SVDIR
fi

if [ "$OS_FAMILY" = ubuntu ]; then
  # 데비안 계열은 mariadbd가 /usr/sbin에 있는데, 보통 사용자의 PATH에 없을 수 있다
  PATH=$PATH:/usr/sbin:/sbin; export PATH
fi
SUDO=""; [ "$(id -u)" = 0 ] || SUDO="sudo "
SYSTEMD_DIR=${SYSTEMD_DIR:-/etc/systemd/system}

# ── 서비스 다루기 ──────────────────────────────────────────
# 서비스 관리자가 운영체제마다 다르다. 안드로이드(Termux)는 runit, 우분투 계열은 systemd다.
# 다른 스크립트는 sv나 systemctl을 직접 부르지 않고 아래 함수들을 쓴다.

# 이 기기의 서비스 관리자: runit, systemd, none
svc_kind() {
  if [ "$PLATFORM" = termux ] && have sv; then echo runit
  elif [ "$OS_FAMILY" = ubuntu ] && have systemctl; then echo systemd
  else echo none; fi
}

# 서비스가 등록돼 있는가: has_service [이름]
has_service() {
  case "$(svc_kind)" in
    runit) [ -d "$SVDIR/${1:-cloudinfra}" ] ;;
    systemd) [ -f "$SYSTEMD_DIR/${1:-cloudinfra}.service" ] ;;
    *) return 1 ;;
  esac
}

# 내리기 (다 내려갈 때까지 기다린다), 올리기
svc_down() {
  case "$(svc_kind)" in
    runit) sv -w 90 down cloudinfra ;;
    systemd) ${SUDO}systemctl stop cloudinfra ;;
    *) return 1 ;;
  esac
}
svc_up() {
  case "$(svc_kind)" in
    runit) sv up cloudinfra ;;
    systemd) ${SUDO}systemctl start cloudinfra ;;
    *) return 1 ;;
  esac
}

# 다시 띄우기 (새로 뜰 때까지 기다린다). 내려 두지 않으므로, 부른 쪽이 도중에 죽어도 서비스는 올라온다.
svc_restart() {
  case "$(svc_kind)" in
    runit) sv -w 90 restart cloudinfra ;;
    systemd) ${SUDO}systemctl restart cloudinfra ;;
    *) return 1 ;;
  esac
}

# 서비스 관리자가 보는 상태를 한 줄로 낸다. 돌고 있으면 0.
svc_status() {
  case "$(svc_kind)" in
    runit) st=$(sv status cloudinfra 2>&1); echo "$st"; case "$st" in run:*) return 0 ;; *) return 1 ;; esac ;;
    systemd) st=$(systemctl is-active cloudinfra 2>&1); echo "systemd: $st"; [ "$st" = active ] ;;
    *) echo "서비스로 등록돼 있지 않음"; return 1 ;;
  esac
}

# 폴더가 있는 저장 공간에 남은 MB. 모르면 빈 값.
# (df -m은 안드로이드의 df가 받지 않는다. -k는 어디서나 된다.)
free_mb() { df -Pk "$1" 2>/dev/null | awk 'NR==2 && $4 ~ /^[0-9]+$/ {print int($4 / 1024)}'; }

# 사람에게 알려 줄 명령: svc_cmd restart → "sv restart cloudinfra" 또는 "sudo systemctl restart cloudinfra"
svc_cmd() {
  case "$(svc_kind)" in
    runit) case "$1" in stop) echo "sv down ${2:-cloudinfra}" ;; start) echo "sv up ${2:-cloudinfra}" ;; *) echo "sv $1 ${2:-cloudinfra}" ;; esac ;;
    systemd) echo "${SUDO}systemctl $1 ${2:-cloudinfra}" ;;
    *) echo "(서비스 관리자 없음)" ;;
  esac
}

# systemd의 설정 파일 하나를 놓는다 (루트 권한이 필요하다): put_unit <이름> ← 표준 입력
put_unit() {
  tmp=$(mktemp)
  cat > "$tmp"
  ${SUDO}install -m 644 "$tmp" "$SYSTEMD_DIR/$1"
  rc=$?
  rm -f "$tmp"
  return $rc
}

# cloudinfra를 서비스로 등록하고 띄운다. 죽으면 다시 켜지고, 기기를 켜면 올라온다.
svc_register() {
  case "$(svc_kind)" in
    runit)
      mkdir -p "$SVDIR/cloudinfra"
      cat > "$SVDIR/cloudinfra/run" <<RUN
#!$(command -v sh)
# cloudinfra 서비스. runit(termux-services)이 지키고, 죽으면 다시 켠다.
# 다시 켜기: sv restart cloudinfra   멈추기: sv down cloudinfra   상태: sv status cloudinfra
cd "$CI_HOME" || exit 1
set -a
. ./env
set +a
USER=\$(id -un); export USER
exec ./cloudinfra >> "$CI_HOME/cloudinfra.log" 2>&1
RUN
      chmod 700 "$SVDIR/cloudinfra/run"
      n=0; until sv up cloudinfra 2>/dev/null || [ $n -ge 10 ]; do n=$((n + 1)); sleep 1; done ;;
    systemd)
      # KillMode=mixed: 멈출 때 cloudinfra에만 신호를 보낸다. 전용 MariaDB는 cloudinfra가 차례로 내린다.
      put_unit cloudinfra.service <<UNIT || return 1
[Unit]
Description=cloudinfra
After=network-online.target
Wants=network-online.target

[Service]
User=$(id -un)
WorkingDirectory=$CI_HOME
EnvironmentFile=$CI_HOME/env
Environment=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
ExecStart=$CI_HOME/cloudinfra
StandardOutput=append:$CI_HOME/cloudinfra.log
StandardError=append:$CI_HOME/cloudinfra.log
Restart=always
RestartSec=3
KillMode=mixed
TimeoutStopSec=90

[Install]
WantedBy=multi-user.target
UNIT
      ${SUDO}systemctl daemon-reload && ${SUDO}systemctl enable --now cloudinfra ;;
    *) return 1 ;;
  esac
}

# 매일 백업을 등록한다 (새벽 4시대): backup_register <backup.sh의 경로> <남길 개수>
backup_register() {
  case "$(svc_kind)" in
    runit)
      mkdir -p "$SVDIR/cloudinfra-backup"
      cat > "$SVDIR/cloudinfra-backup/run" <<RUN
#!$(command -v sh)
# cloudinfra의 매일 백업. 한 시간마다 깨어 새벽 4시대에 오늘 백업이 없으면 만든다.
# 기록: $CI_BACKUPS/backup.log   멈추기: sv down cloudinfra-backup   바로 해 보기: sh $1
export SVDIR="$SVDIR"
export CLOUDINFRA_HOME="$CI_HOME" CLOUDINFRA_BACKUPS="$CI_BACKUPS" KEEP="$2"
while true; do
  if [ "\$(date +%H)" = 04 ] && ! ls "$CI_BACKUPS"/cloudinfra-\$(date +%Y%m%d)-*.sql.gz >/dev/null 2>&1; then
    sh "$1" >> "$CI_BACKUPS/backup.log" 2>&1
  fi
  sleep 3600
done
RUN
      chmod 700 "$SVDIR/cloudinfra-backup/run" ;;
    systemd)
      put_unit cloudinfra-backup.service <<UNIT || return 1
[Unit]
Description=cloudinfra daily backup

[Service]
Type=oneshot
User=$(id -un)
Environment=CLOUDINFRA_HOME=$CI_HOME CLOUDINFRA_BACKUPS=$CI_BACKUPS KEEP=$2
Environment=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
ExecStart=/bin/sh $1
StandardOutput=append:$CI_BACKUPS/backup.log
StandardError=append:$CI_BACKUPS/backup.log
UNIT
      # Persistent: 그 시각에 기기가 꺼져 있었으면 켜진 뒤에 한다
      put_unit cloudinfra-backup.timer <<UNIT || return 1
[Unit]
Description=cloudinfra daily backup (04:00)

[Timer]
OnCalendar=*-*-* 04:00:00
Persistent=true

[Install]
WantedBy=timers.target
UNIT
      ${SUDO}systemctl daemon-reload && ${SUDO}systemctl enable --now cloudinfra-backup.timer ;;
    *) return 1 ;;
  esac
}
backup_unregister() {
  case "$(svc_kind)" in
    runit) sv down cloudinfra-backup 2>/dev/null || true; rm -rf "$SVDIR/cloudinfra-backup" ;;
    systemd)
      ${SUDO}systemctl disable --now cloudinfra-backup.timer 2>/dev/null || true
      ${SUDO}rm -f "$SYSTEMD_DIR/cloudinfra-backup.timer" "$SYSTEMD_DIR/cloudinfra-backup.service"
      ${SUDO}systemctl daemon-reload ;;
  esac
}
# 매일 백업이 등록돼 있는가
backup_registered() {
  case "$(svc_kind)" in
    runit) [ -d "$SVDIR/cloudinfra-backup" ] ;;
    systemd) [ -f "$SYSTEMD_DIR/cloudinfra-backup.timer" ] ;;
    *) return 1 ;;
  esac
}

# env에서 값 하나 읽기: env_get PORT 7300
env_get() {
  v=$(sed -n "s/^$1=//p" "$CI_HOME/env" 2>/dev/null | tail -1)
  printf '%s' "${v:-$2}"
}

# 서비스가 답하는가. 답하면 health의 본문을 낸다.
# 이 노드가 요청을 받는 주소. HOST가 비었거나 0.0.0.0이면 127.0.0.1로 묻는다.
# (HOST에 특정 주소를 적은 노드는 127.0.0.1에서 받지 않는다.)
self_host() {
  h=$(env_get HOST 127.0.0.1)
  case "$h" in ""|0.0.0.0) h=127.0.0.1 ;; esac
  printf '%s' "$h"
}
health() {
  curl -s -m "${1:-3}" "http://$(self_host):$(env_get PORT 7300)/v1/health" 2>/dev/null | grep '"ok":true'
}

# env의 값을 바꾼다 (없으면 더한다): env_set KEY VALUE. 파일의 권한은 600으로 둔다.
env_set() {
  tmp=$CI_HOME/env.tmp.$$
  ( umask 077; grep -v "^$1=" "$CI_HOME/env" > "$tmp" || true; printf '%s=%s\n' "$1" "$2" >> "$tmp" )
  mv "$tmp" "$CI_HOME/env"
}

# 서비스가 답할 때까지 기다린다: wait_health 60
wait_health() {
  n=0
  while [ "$n" -lt "${1:-60}" ]; do
    health 2 >/dev/null && return 0
    n=$((n + 1)); sleep 1
  done
  return 1
}

# 이 노드의 이중화 역할 (primary, standby). 묶이지 않았거나 답하지 않으면 빈 값.
pair_role() { health 3 2>/dev/null | sed -n 's/.*"pair":"\([a-z]*\)".*/\1/p'; }

# 전용 MariaDB의 소켓. 서비스가 뜰 때마다 바뀌므로 그때그때 읽는다.
maria_socket() {
  dir=$(env_get DATA_DIR "$CI_HOME/data")
  case "$dir" in '$HOME'*) dir="$HOME${dir#\$HOME}" ;; esac
  sed -n 's/^socket *= *//p' "$dir/mariadb/my.cnf" 2>/dev/null | head -1
}

# 이 노드의 MariaDB가 다른 노드를 따라가고 있는가 (복제가 붙어 있는가)
maria_following() {
  sock=$(maria_socket); [ -n "$sock" ] || return 1
  mariadb --no-defaults -S "$sock" -e 'show slave status\G' 2>/dev/null | grep -q 'Slave_IO_Running: Yes'
}

# 서비스를 내린 뒤 전용 MariaDB까지 완전히 내려갔는지 기다린다. 도는 중에 데이터 폴더를 복사하면 깨진 사본이 된다.
wait_maria_down() {
  dir=$(env_get DATA_DIR "$CI_HOME/data")
  case "$dir" in '$HOME'*) dir="$HOME${dir#\$HOME}" ;; esac
  n=0
  while [ "$n" -lt 60 ]; do
    pid=$(cat "$dir/mariadb/mariadbd.pid" 2>/dev/null || true)
    [ -z "$pid" ] && return 0
    kill -0 "$pid" 2>/dev/null || return 0
    n=$((n + 1)); sleep 1
  done
  return 1
}

# 이 기기의 포트를 누가 쓰고 있는가: busy, free, unknown
port_state() {
  if have nc; then
    if nc -z 127.0.0.1 "$1" >/dev/null 2>&1; then echo busy; else echo free; fi
  elif have bash; then
    if bash -c "exec 3<>/dev/tcp/127.0.0.1/$1" 2>/dev/null; then echo busy; else echo free; fi
  else
    echo unknown
  fi
}

# 운영 스크립트(foundation)를 설치 폴더에 놓는다: put_foundation <foundation 폴더>
put_foundation() {
  [ "$1" = "$CI_HOME/foundation" ] && return 0
  mkdir -p "$CI_HOME/foundation"
  cp "$1"/*.sh "$1/VERSION" "$CI_HOME/foundation/" && chmod 700 "$CI_HOME/foundation"/*.sh
}

# 묶음에 든 스크립트를 모두 설치 폴더에 놓는다: put_scripts <install.sh 등이 있는 폴더> <foundation 폴더>
# 설치(install.sh)와 새 버전으로 바꾸기(update.sh)가 같이 쓴다. 그래서 설치 폴더의 스크립트는 늘 프로그램과 같은 묶음의 것이다.
put_scripts() {
  for f in install.sh set-operator-password.sh pair_setup.sh pair_reset.sh; do
    if [ -f "$1/$f" ] && [ "$1" != "$CI_HOME" ]; then cp "$1/$f" "$CI_HOME/$f" && chmod 700 "$CI_HOME/$f"; fi
  done
  put_foundation "$2"
}

# 파운데이션의 버전 (VERSION 파일). foundation_version <이 스크립트들이 있는 폴더>
foundation_version() { cat "$1/VERSION" 2>/dev/null || echo '알 수 없음'; }

stamp() { date +%Y%m%d-%H%M%S; }
