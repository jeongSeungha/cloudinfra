#!/bin/sh
# cloudinfra를 새 버전으로 바꾼다. 배포는 이 스크립트 하나로 한다 (서비스를 손으로 내리고 올리지 않는다).
#   sh <푼 묶음>/foundation/update.sh        묶음 전체로 바꾼다: 실행 파일과 스크립트(foundation, install, pair_*)
#   sh foundation/update.sh <새 실행 파일>    그 실행 파일로 바꾼다
#   sh foundation/update.sh --rollback        바로 전 실행 파일로 되돌린다 (스크립트는 되돌리지 않는다)
#   --force                                   이중화의 확인(순서, 상대가 답하는지)을 건너뛴다
#
# 하는 순서: 새 파일이 이 기기에서 도는지 확인 → 이중화면 순서 확인 → 백업(backup.sh) → 파일 바꾸기 → 서비스 다시 띄우기
#   → 새 버전이 답하는지 확인 → 이중화면 다시 붙었는지 확인 → 스크립트 바꾸기.
# 새 것이 답하지 않으면 이전 것으로 되돌린다. 이전 실행 파일은 설치 폴더에 cloudinfra.prev로 하나만 남는다.
#
# - 서비스는 내려 두지 않고 다시 띄우기만 한다. 그래서 도중에 이 스크립트가 죽어도 서비스는 올라온다.
# - 접속(SSH)이 끊겨도 끝까지 돈다. 한 일은 설치 폴더의 update.log에 남는다.
# - 이중화로 묶인 두 대는 대기 노드부터 바꾼다. 주 노드에서 먼저 돌리면 그만둔다
#   (대기 노드가 답하지 않을 때는 알리고 진행한다). 주 노드가 오래 멈추면 대기 노드가 이어받아 역할이 바뀔 수 있다.
#   주 노드가 답하지 않을 때는 대기 노드를 바꾸지 않는다 (다시 뜬 대기 노드는 주 노드 없이 요청을 받지 않는다).
# - 이 스크립트가 설치 폴더 밖(푼 묶음)에서 돌면, 끝에 그 묶음의 스크립트를 설치 폴더에 놓는다.
# - 서비스가 멈추는 시간은 보통 5~15초다. 노드가 하나면 그동안 붙어 있는 프로그램의 DB도 끊긴다.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
. "$here/lib.sh"

# 접속이 끊겨 화면에 쓰지 못해도 멈추지 않는다. 화면에 내는 것은 기록에도 남긴다.
# (화면에 쓰는 것은 따로 떼어 돌린다. 쓰지 못한 글이 셸에 남았다가 기록 파일로 섞여 들어가지 않게 한다.)
trap '' HUP PIPE
log=$CI_HOME/update.log
say() {
  ( printf '%s\n' "$*" ) 2>/dev/null || :
  printf '%s %s\n' "$(date '+%Y-%m-%d %H:%M:%S')" "$*" >> "$log" 2>/dev/null || :
}
die() { say "$*"; exit 1; }

rollback=0; force=0; new=""
while [ $# -gt 0 ]; do
  case "$1" in
    --rollback) rollback=1 ;;
    --force) force=1 ;;
    -*) die "모르는 옵션: $1 (쓸 수 있는 것: --rollback, --force)" ;;
    *) new=$1 ;;
  esac
  shift
done
cur=$CI_HOME/cloudinfra
prev=$CI_HOME/cloudinfra.prev
[ -x "$cur" ] || die "$CI_HOME 에 cloudinfra가 설치돼 있지 않습니다. 처음 설치는 install.sh로 합니다."
has_service || die "서비스로 등록된 설치에서만 씁니다."

running() { health 3 | sed -n 's/.*"version":"\([^"]*\)".*/\1/p'; }
role_name() { case "$1" in primary) echo "주 노드" ;; standby) echo "대기 노드" ;; *) echo "알 수 없음" ;; esac; }

# swap <넣을 파일> <그 버전>: 파일을 바꾸고 서비스를 다시 띄워, 그 버전이 답하는지 본다 (버전이 빈 값이면 무엇이든 답하면 된다).
# 도는 중인 파일은 덮어쓸 수 없으므로 옆에 놓고 이름을 바꾼다.
swap() {
  cp "$1" "$cur.new" && chmod 700 "$cur.new" && mv "$cur.new" "$cur" || return 1
  svc_restart >/dev/null 2>&1 || :
  n=0
  while [ "$n" -lt "${UPDATE_WAIT:-90}" ]; do
    v=$(running)
    [ -n "$v" ] && { [ -z "$2" ] || [ "$v" = "$2" ]; } && return 0
    n=$((n + 1)); sleep 1
  done
  return 1
}

if [ "$rollback" = 1 ]; then
  [ -x "$prev" ] || die "되돌릴 이전 실행 파일($prev)이 없습니다."
  prevver=$("$prev" version 2>/dev/null) || die "$prev 이(가) 실행되지 않습니다."
  say "$("$cur" version 2>/dev/null || echo '알 수 없음') → $prevver 로 되돌립니다."
  swap "$prev" "$prevver" || die "되돌린 것도 답하지 않습니다. 로그를 보세요: $CI_HOME/cloudinfra.log"
  say "되돌렸습니다: $(health 3)"
  exit 0
fi

# 새 실행 파일: 주지 않으면 이 스크립트가 든 묶음의 것
[ -n "$new" ] || new=$here/../cloudinfra
[ -f "$new" ] || die "새 실행 파일이 없습니다 ($new). 쓰는 법: sh <푼 묶음>/foundation/update.sh   또는   sh $0 <새 실행 파일>"
chmod 700 "$new"
# 다른 환경용으로 빌드한 파일(예: 폰에 GOOS=linux)은 여기서 걸러진다
newver=$("$new" version 2>/dev/null) || die "$new 이(가) 이 기기에서 실행되지 않습니다. 폰용은 GOOS=android GOARCH=arm64로 빌드합니다."
oldver=$("$cur" version 2>/dev/null || echo '알 수 없음')
say "cloudinfra $oldver → $newver"

# 이중화의 순서. 대기 노드부터 바꿔야, 새 버전이 잘못됐을 때 운영 중인 쪽이 먼저 멈추지 않는다.
peer=$(env_get PAIR_NODE_URL "")
role=$(pair_role)
if [ -n "$peer" ]; then
  say "이중화: 이 노드는 $(role_name "$role")입니다 (상대 $peer)."
  peerhealth=$(curl -s -m 5 "$peer/v1/health" 2>/dev/null || :)
  peerver=$(printf '%s' "$peerhealth" | sed -n 's/.*"version":"\([^"]*\)".*/\1/p')
  case "$role" in
    primary)
      if [ -z "$peerver" ]; then
        say "  [주의] 대기 노드가 답하지 않습니다. 이 노드가 멈추는 동안 대신 받을 노드가 없습니다."
      elif [ "$peerver" != "$newver" ] && [ "$force" = 0 ]; then
        die "대기 노드는 아직 $peerver 입니다. 대기 노드부터 바꿉니다. 아무것도 바꾸지 않았습니다.
그래도 이 노드부터 바꾸려면 --force를 줍니다."
      fi ;;
    standby)
      # 대기 노드는 다시 뜬 뒤 주 노드가 없으면 요청을 받지 않는다 (끝까지 따라가고 있었는지 알 수 없어 스스로 이어받지 않는다).
      case "$peerhealth" in
        *'"pair":"primary"'*) ;;
        *) [ "$force" = 1 ] || die "주 노드가 답하지 않습니다. 지금 이 노드를 다시 띄우면 주 노드가 돌아올 때까지 요청을 받지 못합니다.
주 노드가 돌아온 뒤에 바꿉니다. 아무것도 바꾸지 않았습니다. 그래도 하려면 --force를 줍니다." ;;
      esac ;;
  esac
fi

say "백업합니다…"
out=$(sh "$here/backup.sh" 2>&1) || die "백업에 실패해서 바꾸지 않았습니다: $out"
say "$out"

cp "$cur" "$prev"
say "바꿉니다 (서비스가 잠깐 멈춥니다)…"
if ! swap "$new" "$newver"; then
  say "새 실행 파일이 답하지 않습니다. 이전 것으로 되돌립니다…"
  say "$(tail -5 "$CI_HOME/cloudinfra.log" 2>/dev/null | cut -c1-200)"
  swap "$prev" "$("$prev" version 2>/dev/null || :)" || die "되돌린 것도 답하지 않습니다. 로그를 보세요: $CI_HOME/cloudinfra.log"
  die "되돌렸습니다 ($oldver). 새 실행 파일은 쓰지 않았습니다."
fi
say "바꿨습니다: $(health 3)"

# 이중화면 다시 붙었는지 본다: 역할이 보이고, 대기 노드면 MariaDB의 복제가 주 노드에 붙어 있다.
if [ -n "$peer" ]; then
  attached() {
    now=$(pair_role)
    [ -n "$now" ] || return 1
    [ "$now" = primary ] || [ -z "$(env_get MARIADB_PORT "")" ] || maria_following
  }
  n=0
  while [ "$n" -lt 60 ] && ! attached; do n=$((n + 3)); sleep 3; done
  if attached; then
    say "이중화: $(role_name "$now")로 돌고 있습니다."
    if [ "$role" = primary ] && [ "$now" = standby ]; then
      say "  [주의] 이 노드가 멈춘 동안 상대가 주 노드를 이어받았습니다. 이 노드는 이제 대기 노드입니다 (데이터는 그대로 이어집니다)."
    fi
  else
    say "  [주의] 새 버전은 답하지만 이중화가 다시 붙지 않았습니다 (역할: $(role_name "$now")). 확인: sh $CI_HOME/foundation/status.sh"
  fi
fi

if [ "$here" != "$CI_HOME/foundation" ]; then
  sdir=$(cd "$here/.." && pwd)
  [ -f "$sdir/install.sh" ] || sdir=$sdir/scripts   # 저장소에서는 scripts/ 아래에 있다
  put_scripts "$sdir" "$here"
  say "스크립트도 바꿨습니다 (파운데이션 $(foundation_version "$here"))."
fi
say "이전 실행 파일은 $prev 에 있습니다. 되돌리기: sh $CI_HOME/foundation/update.sh --rollback"
