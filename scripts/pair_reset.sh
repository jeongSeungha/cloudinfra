#!/bin/sh
# 이중화를 풀고 이 노드를 혼자 도는 노드로 되돌린다. pair_setup.sh가 남긴 것을 쓴다.
#   sh pair_reset.sh [--yes]
#
# 설정은 묶기 전의 env(env.pre-pair)로 되돌린다.
# 데이터는 건드리지 않는다. 주 노드든 대기 노드든 지금 가지고 있는 데이터를 그대로 가지고 혼자 돈다
# (복제를 끊은 복제본이 그 순간의 데이터로 독립 서버가 되는 것과 같다). 따로 보관하는 사본은 없다.
# 풀고 나면 두 기기가 같은 계정과 데이터를 가진 채 따로 돈다. 다시 묶을 때는 대기 노드가 될 쪽의 데이터를 버린다.
# 두 기기 모두 풀려면 두 기기에서 한 번씩 돌린다. 대기 노드부터 푼다.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
for f in "$here/foundation" "$here/../foundation"; do [ -f "$f/lib.sh" ] && foundation=$(cd "$f" && pwd) && break; done
[ -n "${foundation:-}" ] || { echo "foundation 폴더를 찾지 못했습니다." >&2; exit 1; }
. "$foundation/lib.sh"

while [ $# -gt 0 ]; do
  case "$1" in
    --yes|-y) ASSUME_YES=1 ;;
    *) die "모르는 옵션: $1" ;;
  esac
  shift
done
E=$CI_HOME/env
# 데이터 폴더 (env의 DATA_DIR. 없으면 설치 폴더의 data)
D=$(env_get DATA_DIR "$CI_HOME/data"); case "$D" in '$HOME'*) D="$HOME${D#\$HOME}" ;; esac
[ -f "$E" ] || die "$CI_HOME 에 cloudinfra가 설치돼 있지 않습니다."
has_service || die "서비스로 등록된 설치에서만 씁니다."
[ -n "$(env_get CLUSTER "")" ] || die "이 노드는 묶여 있지 않습니다 (env에 CLUSTER가 없습니다)."
[ -f "$CI_HOME/env.pre-pair" ] || die "묶기 전의 설정($CI_HOME/env.pre-pair)이 없습니다. pair_setup.sh로 묶은 노드에서만 씁니다."

role=$(health 3 2>/dev/null | sed -n 's/.*"pair":"\([a-z]*\)".*/\1/p')
say "이 노드의 지금 역할: ${role:-알 수 없음 (답하지 않습니다)}"
case "$role" in
  primary)
    say "지금의 데이터를 그대로 가지고 혼자 도는 노드로 되돌립니다. 상대 노드는 이 노드를 잃습니다." ;;
  standby)
    say "주 노드에서 받아 온 지금의 데이터를 그대로 가지고 혼자 도는 노드로 되돌립니다." ;;
  *)
    die "이 노드가 답하지 않아 역할을 알 수 없습니다. 먼저 상태를 봅니다: sh $foundation/status.sh" ;;
esac
ask "이중화를 풀까요?" || die "그만둡니다. 아무것도 바꾸지 않았습니다."

svc_down || die "서비스를 내리지 못했습니다. 아무것도 바꾸지 않았습니다."
wait_maria_down 60 || { svc_up; die "MariaDB가 내려가지 않았습니다. 아무것도 바꾸지 않았습니다."; }
ts=$(stamp)
cp -p "$E" "$CI_HOME/env.paired-$ts"; chmod 600 "$CI_HOME/env.paired-$ts"
# 지금의 데이터를 가지고 가므로 지금의 이름도 가지고 간다 (이름은 데이터에 적혀 있어 바꿀 수 없다).
# n2였던 노드는 풀어도 n2다.
name=$(env_get NODE_NAME n1)
cp -p "$CI_HOME/env.pre-pair" "$E"
env_set NODE_NAME "$name"
svc_up || true
if wait_health 120 && [ -z "$(health 3 | sed -n 's/.*"pair":"\([a-z]*\)".*/\1/p')" ]; then
  rm -f "$CI_HOME/.pair" "$CI_HOME/env.pre-pair" "$CI_HOME/env.paired-$ts"
  ok "풀었습니다. 혼자 돌고 있습니다: $(health 3)"
  exit 0
fi
die "설정을 되돌렸지만 혼자 뜨지 않았습니다. 로그를 봅니다: $CI_HOME/cloudinfra.log
묶여 있던 때의 설정은 $CI_HOME/env.paired-$ts 에 있습니다."
