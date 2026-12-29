#!/bin/sh
# cloudinfra를 이 기기에 설치한다. 파운데이션(foundation/setup.sh)을 먼저 돌린 뒤에 쓴다.
#   sh install.sh [실행 파일]      실행 파일을 빼면 이 스크립트 옆의 cloudinfra를 쓴다
#   sh install.sh --domain cloud.example.com   앞에 둘 Caddy의 설정 예시도 보여 준다
#
# 하는 일: 실행 파일을 설치 폴더에 놓고, 설정 파일(env)을 물어 가며 만들고, 서비스로 등록해 띄우고
# (안드로이드는 runit, 우분투는 systemd. 우분투에서는 sudo가 필요하다),
# 운영자 계정의 비밀번호를 정한다. 노드 하나짜리 구성을 만든다. 여러 노드로 묶는 것은
# docs/implementation.md 5.1.1을 따라 env를 고친다.
# 이미 설치된 곳에서는 아무것도 덮어쓰지 않는다. 새 버전으로 바꾸려면 새 묶음의 foundation/update.sh를 쓴다.
# 묻지 않고 설치하려면 값을 환경 변수로 준다: NODE_NAME, PORT, ADMIN_NAME, RELAY_PORT, BEHIND_PROXY=1
set -eu
here=$(cd "$(dirname "$0")" && pwd)
for f in "$here/foundation" "$here/../foundation"; do [ -f "$f/lib.sh" ] && foundation=$(cd "$f" && pwd) && break; done
[ -n "${foundation:-}" ] || { echo "foundation 폴더를 찾지 못했습니다." >&2; exit 1; }
. "$foundation/lib.sh"

bin=""; domain=""
while [ $# -gt 0 ]; do
  case "$1" in
    --domain) domain=${2:?--domain 뒤에 주소를 적습니다}; shift ;;
    -*) die "모르는 옵션: $1" ;;
    *) bin=$1 ;;
  esac
  shift
done
[ -n "$bin" ] || bin=$here/cloudinfra

[ -f "$CI_MARK" ] || die "파운데이션을 먼저 돌려야 합니다: sh $foundation/setup.sh"
[ -x "$CI_HOME/cloudinfra" ] && die "$CI_HOME 에 이미 설치돼 있습니다. 새 버전으로 바꾸려면 새 묶음을 풀고: sh <푼 폴더>/foundation/update.sh"
[ -f "$bin" ] || die "실행 파일 $bin 이(가) 없습니다."
chmod 700 "$bin"
ver=$("$bin" version 2>/dev/null) || die "$bin 이(가) 이 기기에서 실행되지 않습니다. 폰용은 GOOS=android GOARCH=arm64로 빌드합니다."
say "cloudinfra $ver 을(를) $CI_HOME 에 설치합니다."

# prompt <변수> <질문> <기본값>: 환경 변수로 이미 주었으면 묻지 않는다. 터미널이 아니면 기본값을 쓴다.
prompt() {
  eval "cur=\${$1:-}"
  if [ -z "$cur" ] && [ -t 0 ]; then
    printf '%s [%s]: ' "$2" "$3"
    read -r cur || cur=""
  fi
  eval "$1=\${cur:-\$3}"
}

if [ -f "$CI_HOME/env" ]; then
  say "설정 파일이 이미 있습니다. 그대로 씁니다: $CI_HOME/env"
else
  prompt NODE_NAME "노드 이름" n1
  prompt PORT "웹 화면과 API의 포트 (이 기기 안쪽)" 7300
  prompt ADMIN_NAME "운영자 아이디 (대소문자를 가립니다. 비우면 운영자 없음)" ""
  relay_default=3306
  [ "$(port_state 3306)" = busy ] && relay_default=3308
  prompt RELAY_PORT "MariaDB 클라이언트가 직접 붙는 포트" "$relay_default"
  if [ -z "${BEHIND_PROXY:-}" ]; then
    if [ -n "$domain" ] || ask "앞에 Caddy 같은 프록시를 두고 HTTPS로 받습니까?"; then BEHIND_PROXY=1; else BEHIND_PROXY=0; fi
  fi
  invite=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')
  umask 077
  {
    echo "# cloudinfra 설정 (노드 하나). 서비스가 읽는다. 고친 뒤에는 서비스를 다시 띄운다: $(svc_cmd restart)"
    echo "HOST=127.0.0.1"
    echo "PORT=$PORT"
    echo "NODE_NAME=$NODE_NAME"
    echo "DATA_DIR=$CI_HOME/data"
    echo "DB_ENGINE=mariadb"
    echo "MARIADB_PORT=$((RELAY_PORT == 3307 ? 3309 : 3307))"
    echo "# 직접 접속(MariaDB 클라이언트)의 중계. 같은 기기에서만 받는다. 이것이 없으면 MariaDB 데이터베이스를 만들 수 없다"
    echo "MARIADB_RELAY_BIND=127.0.0.1"
    echo "MARIADB_RELAY_PORT=$RELAY_PORT"
    [ "$BEHIND_PROXY" = 1 ] && echo "# 앞단 프록시(같은 기기)가 넘겨준 실제 접속 IP를 쓴다" && echo "TRUST_PROXY=1"
    echo "# 가입에 필요한 초대 코드. 가입할 사람에게만 알려 준다"
    echo "INVITE_CODE=$invite"
    [ -n "$ADMIN_NAME" ] && echo "ADMIN_NAMES=$ADMIN_NAME"
  } > "$CI_HOME/env"
  say "설정 파일을 만들었습니다: $CI_HOME/env (초대 코드는 이 파일의 INVITE_CODE에 있습니다)"
fi

cp "$bin" "$CI_HOME/cloudinfra" && chmod 700 "$CI_HOME/cloudinfra"
put_scripts "$here" "$foundation"

if [ "$(svc_kind)" != none ]; then
  [ "$(svc_kind)" = systemd ] && [ -n "$SUDO" ] && say "서비스를 등록하려면 관리자 권한이 필요합니다 (sudo가 비밀번호를 물을 수 있습니다)."
  svc_register || die "서비스로 등록하지 못했습니다."
  say "서비스로 등록했습니다 ($(svc_kind)). 뜨기를 기다립니다…"
  wait_health 120 || die "서비스가 답하지 않습니다. 로그를 보세요: $CI_HOME/cloudinfra.log"
  say "돌고 있습니다: $(health 3)"
  admin=$(env_get ADMIN_NAMES "")
  if [ -n "$admin" ] && [ -t 0 ] && [ -f "$CI_HOME/set-operator-password.sh" ]; then
    say ""
    say "운영자 $admin 의 비밀번호를 정합니다."
    sh "$CI_HOME/set-operator-password.sh" || say "비밀번호를 정하지 못했습니다. 나중에: sh $CI_HOME/set-operator-password.sh"
  fi
else
  say "이 환경에는 서비스 등록이 없습니다. 이렇게 띄웁니다:"
  say "  cd $CI_HOME && set -a && . ./env && set +a && ./cloudinfra"
fi

say ""
say "설치가 끝났습니다."
say "  상태 보기:    sh $CI_HOME/foundation/status.sh"
say "  백업:         sh $CI_HOME/foundation/backup.sh   (매일 하려면 --schedule)"
say "  새 버전으로:  새 묶음을 풀고  sh <푼 폴더>/foundation/update.sh"
say "  이중화로 묶기: sh $CI_HOME/pair_setup.sh <상대 기기의 주소>"
say "  운영자 비밀번호: sh $CI_HOME/set-operator-password.sh"
[ "$(svc_kind)" != none ] && say "  서비스:       $(svc_cmd status) / $(svc_cmd restart) / $(svc_cmd stop)"
if [ -n "$domain" ]; then
  say ""
  say "Caddy의 설정 파일(Caddyfile)에 이것을 더하고 caddy reload 합니다. 80과 443 포트가 이 기기로 와야 합니다."
  say "  $domain {"
  say "      reverse_proxy 127.0.0.1:$(env_get PORT 7300)"
  say "  }"
fi
