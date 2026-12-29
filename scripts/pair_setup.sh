#!/bin/sh
# 혼자 돌던 노드 두 대를 이중화로 묶는다. 두 기기에서 한 번씩 돌린다.
#   sh pair_setup.sh <상대 기기의 주소>[:포트]
#
# 먼저 돌린 기기가 n1(주 노드)이 되고, 나중에 돌린 기기가 n2(대기 노드)가 된다.
#   1) 데이터를 지킬 기기(운영하던 기기)에서 먼저 돌린다. 이 기기의 데이터는 그대로 남는다.
#   2) 그다음 다른 기기에서 돌린다. 그 기기의 데이터는 옆으로 치우고 n1의 것을 받아 온다.
# 세 번째 기기는 받지 않는다 (이중화는 두 대다. 세 대 이상은 docs/implementation.md 5.1.1).
#
# 하는 일: 이 기기의 주소를 찾아 env에 넣고, 상대의 주소를 넣고, 서비스를 다시 띄우고, 묶였는지 확인한다.
# 받는 주소는 모든 주소로 넓힌다 (HOST=0.0.0.0). 그래서 127.0.0.1로 넘기던 앞단(Caddy)이나 같은 기기의 다른
# 프로그램은 고치지 않아도 된다. 상대 노드에게는 이 기기의 주소를 따로 알려 준다 (NODE_URL).
# 상대에 닿지 않으면 아무것도 바꾸지 않는다. 다시 띄운 뒤 묶이지 않으면 원래 env로 되돌린다.
# 두 노드가 서로를 확인하는 값(CLUSTER_SECRET)은 n1에서 만들고, n2가 SSH로 n1에서 읽어 온다. 화면에 보이지 않는다.
# 푸는 것은 pair_reset.sh.
#
# 순서를 지키게 하는 확인 (SSH로 상대의 상태를 읽어 견준다. 그래서 두 기기 모두에서 상대의 SSH 계정을 묻는다):
#   - 먼저 돌리는 기기가 비어 있는데 상대에 데이터가 있으면 그만둔다 (순서가 바뀐 것이다).
#   - 두 기기가 전에 서로 묶였던 사이면 세대와 MariaDB의 GTID를 견줘, 상대가 앞서 있으면 그만둔다.
#   - n2가 될 기기에 데이터가 있으면 그만둔다. 그래도 버리려면 --discard-local을 준다. 묶이면 그 데이터는 지운다
#     (묶는 동안에는 옆에 두었다가, 묶이지 않으면 되돌린다).
#   혼자 도는 노드는 GTID를 남기지 않는다. 그래서 GTID가 같다고 버려도 된다고 보지는 않는다.
#
# 옵션과 환경 변수:
#   --yes                    묻지 않고 진행한다 (지연 경고)
#   --discard-local          n2가 될 이 기기에 데이터가 있어도 진행한다. 묶이면 그 데이터는 지워진다
#   --skip-peer-check        n1이 될 때 상대의 상태를 SSH로 읽지 않는다 (상대에 SSH 서버가 없을 때)
#   --state                  이 노드의 상태를 낸다 (상대가 SSH로 부른다. 비밀 값은 내지 않는다)
#   PAIR_SELF_ADDR           이 기기의 주소를 찾지 않고 이 값을 쓴다
#   PAIR_SSH_USER, PAIR_SSH_PORT   상대에 SSH로 들어갈 계정과 포트
#   PAIR_PEER_CONSENSUS_PORT 상대의 합의 저장소 포트가 이 기기와 다를 때 (기본: 이 기기와 같다)
set -eu
here=$(cd "$(dirname "$0")" && pwd)
for f in "$here/foundation" "$here/../foundation"; do [ -f "$f/lib.sh" ] && foundation=$(cd "$f" && pwd) && break; done
[ -n "${foundation:-}" ] || { echo "foundation 폴더를 찾지 못했습니다." >&2; exit 1; }
. "$foundation/lib.sh"

peer=""; discard=0; skipcheck=0; state_only=0
while [ $# -gt 0 ]; do
  case "$1" in
    --yes|-y) ASSUME_YES=1 ;;
    --discard-local) discard=1 ;;
    --skip-peer-check) skipcheck=1 ;;
    --state) state_only=1 ;;
    -*) die "모르는 옵션: $1" ;;
    *) peer=$1 ;;
  esac
  shift
done
E=$CI_HOME/env
# 데이터 폴더 (env의 DATA_DIR. 없으면 설치 폴더의 data)
D=$(env_get DATA_DIR "$CI_HOME/data"); case "$D" in '$HOME'*) D="$HOME${D#\$HOME}" ;; esac
[ -x "$CI_HOME/cloudinfra" ] && [ -f "$E" ] || die "$CI_HOME 에 cloudinfra가 설치돼 있지 않습니다. 먼저 install.sh로 설치합니다."

# ── 이 노드의 상태 ─────────────────────────────────────────
# 순서가 맞는지 견주는 데 쓴다. "이름=값" 줄로 낸다. 비밀 값은 없다.
#   pair_id     이 데이터가 속했던 이중화의 표 (설치 폴더의 .pair-id. 데이터를 옮길 때 같이 옮긴다). 같으면 서로 묶였던 사이다
#   generation  주 노드가 바뀔 때마다 1씩 커지는 수 (pair.json)
#   gtid        MariaDB가 아는 쓰기: "영역-서버-순번"을 쉼표로 이은 것 (복제 기록, 지금 위치, 받은 위치를 합친다)
#   tables, files  고객 데이터베이스의 표 수, SQLite DB(data/dbs)와 저장된 파일(data/blobs)의 수
node_state() {
  echo "pair_id=$(cat "$CI_HOME/.pair-id" 2>/dev/null || true)"
  echo "generation=$(sed -n 's/.*"generation":\([0-9]*\).*/\1/p' "$D/pair.json" 2>/dev/null | head -1)"
  g=""; t=0
  if sock=$(maria_socket) && [ -n "$sock" ]; then
    g=$(mariadb --no-defaults -S "$sock" -N -e "select concat_ws(',', nullif(@@gtid_binlog_state,''), nullif(@@gtid_current_pos,''), nullif(@@gtid_slave_pos,''))" 2>/dev/null | tr -d ' \n' || true)
    t=$(mariadb --no-defaults -S "$sock" -N -e "select count(*) from information_schema.tables where table_schema like 't\\_%'" 2>/dev/null || echo 0)
  fi
  echo "gtid=$g"
  echo "tables=${t:-0}"
  echo "files=$(find "$D/dbs" "$D/blobs" -type f 2>/dev/null | wc -l | tr -d ' ')"
}
if [ "$state_only" = 1 ]; then node_state; exit 0; fi
# val <상태> <이름>
val() { printf '%s\n' "$1" | sed -n "s/^$2=//p" | tail -1; }
has_data() { [ "$(val "$1" tables)" != 0 ] || [ "$(val "$1" files)" != 0 ]; }
# ahead <a의 상태> <b의 상태>: 묶였던 사이에서 a가 b보다 앞서 있으면 까닭을 낸다 (아니면 빈 값).
ahead() {
  [ -n "$(val "$1" pair_id)" ] && [ "$(val "$1" pair_id)" = "$(val "$2" pair_id)" ] || return 0
  ga=$(val "$1" generation); gb=$(val "$2" generation)
  if [ "${ga:-0}" -gt "${gb:-0}" ]; then echo "세대 ${ga:-0} > ${gb:-0}: 더 나중에 주 노드였습니다"; return 0; fi
  # 세대가 같으면 가리지 않는다. 풀린 뒤 혼자 도는 노드는 변경 기록(GTID)을 남기지 않아 견줄 수 없다.
  # 그때는 먼저 돌린 쪽이 주 노드가 되고, 다른 쪽은 --discard-local로 자기 데이터를 버린다.
  return 0
}

has_service || die "서비스로 등록된 설치에서만 씁니다 (서비스를 다시 띄워야 합니다)."
[ -z "$(env_get CLUSTER "")" ] || die "이 노드는 이미 다른 노드와 묶여 있습니다 (env에 CLUSTER가 있습니다). 풀려면: sh $here/pair_reset.sh"
health 3 >/dev/null || die "이 노드가 답하지 않습니다. 먼저 돌고 있어야 합니다: sh $foundation/status.sh"
[ -n "$peer" ] || { [ -t 0 ] && { printf '상대 기기의 주소: '; read -r peer; }; }
[ -n "$peer" ] || die "상대 기기의 주소를 줍니다: sh pair_setup.sh <주소>"

port=$(env_get PORT 7300)
cport=$(env_get PEER_URL http://127.0.0.1:7301); cport=${cport##*:}
case "$peer" in *:*) peer_port=${peer##*:}; peer=${peer%%:*} ;; *) peer_port=$port ;; esac
peer_cport=${PAIR_PEER_CONSENSUS_PORT:-$cport}

# ── 이 기기의 주소 ─────────────────────────────────────────
# 상대가 이 기기에 닿는 주소다. 상대 쪽으로 나가는 길에 잡힌 주소를 찾고, 못 찾으면 Wi-Fi(wlan0)의 주소를 본다.
find_addr() {
  a=$(ip -4 route get "$1" 2>/dev/null | sed -n 's/.* src \([0-9.]*\).*/\1/p' | head -1)
  [ -n "$a" ] || a=$(ifconfig wlan0 2>/dev/null | sed -n 's/.*inet \(addr:\)\{0,1\}\([0-9.]*\).*/\2/p' | head -1)
  [ -n "$a" ] || a=$(ifconfig 2>/dev/null | sed -n 's/.*inet \(addr:\)\{0,1\}\([0-9.]*\).*/\2/p' | grep -v '^127\.' | head -1)
  printf '%s' "$a"
}
self=${PAIR_SELF_ADDR:-$(find_addr "$peer")}
[ -n "$self" ] || die "이 기기의 주소를 찾지 못했습니다. 직접 줍니다: PAIR_SELF_ADDR=<주소> sh pair_setup.sh $peer"
say "이 기기: $self (포트 $port)   상대: $peer (포트 $peer_port)"
# 네트워크가 여럿인 기기에서는 다른 연결의 주소를 고를 수 있다. 찾은 주소는 한 번 확인받는다.
if [ -z "${PAIR_SELF_ADDR:-}" ] && [ -t 0 ]; then
  ask "상대가 이 기기에 닿는 주소가 $self 이(가) 맞습니까?" || die "그만둡니다. 맞는 주소를 직접 줍니다: PAIR_SELF_ADDR=<주소> sh pair_setup.sh $peer"
fi

# ── 상대에 닿는가 ──────────────────────────────────────────
out=$(ping -c 5 "$peer" 2>&1) || die "상대($peer)에 닿지 않습니다. 같은 공유기에 붙어 있는지, 주소가 맞는지 봅니다. 아무것도 바꾸지 않았습니다."
avg=$(printf '%s\n' "$out" | sed -n 's|.*= *[0-9.]*/\([0-9]*\)[0-9.]*/.*|\1|p' | tail -1)
ok "상대에 닿습니다 (ping 평균 ${avg:-?}ms)"
if [ "${avg:-0}" -ge 100 ]; then
  warn "두 기기 사이가 느립니다 (평균 ${avg}ms). 묶으면 쓰기 하나하나가 상대의 확인을 기다리므로 그만큼 느려집니다."
  ask "그래도 계속할까요?" || die "그만둡니다. 아무것도 바꾸지 않았습니다."
fi

# ── 상대에 SSH로 들어가는 방법 ─────────────────────────────
sshport_default=22; [ "$PLATFORM" = termux ] && sshport_default=8022
sshuser=${PAIR_SSH_USER:-}; sshport=${PAIR_SSH_PORT:-}
ask_ssh() {
  if [ -t 0 ]; then
    [ -n "$sshuser" ] || { printf '상대 기기의 SSH 계정 (그 기기에서 whoami): '; read -r sshuser; }
    [ -n "$sshport" ] || { printf '상대 기기의 SSH 포트 [%s]: ' "$sshport_default"; read -r sshport; }
  fi
  sshport=${sshport:-$sshport_default}
  [ -n "$sshuser" ] || die "상대 기기의 SSH 계정을 줍니다: PAIR_SSH_USER=<계정> sh pair_setup.sh $peer"
}
# 상대에서 명령을 돌린다. 상대의 설치 폴더는 이 기기와 같은 자리(~/cloudinfra)로 본다.
on_peer() { ssh -p "$sshport" -o ConnectTimeout=15 "$sshuser@$peer" "$1"; }
peer_home='${CLOUDINFRA_HOME:-$HOME/cloudinfra}'
mine_state=$(node_state)

# ── 이 기기가 n1인가 n2인가 ────────────────────────────────
# 상대가 이미 주 노드로 떠 있으면 이 기기가 n2다. 아니면 이 기기가 먼저이므로 n1이다.
peer_health=$(curl -s -m 5 "http://$peer:$peer_port/v1/health" 2>/dev/null || true)
case "$peer_health" in
  *'"pair":"primary"'*) role=n2 ;;
  *'"pair":'*) die "상대는 이미 묶여 있고 주 노드가 아닙니다 ($peer_health). 아무것도 바꾸지 않았습니다." ;;
  *) role=n1 ;;
esac

# 받는 주소를 넓히고, 상대가 쓸 이 노드의 주소를 적는다.
# 직접 접속의 중계는 받는 주소를 따로 주지 않았으면 HOST를 따라가므로, 넓어지지 않게 지금의 값으로 묶어 둔다.
set_listen() {
  if [ -n "$(env_get MARIADB_RELAY_PORT "")" ] && [ -z "$(env_get MARIADB_RELAY_BIND "")" ]; then
    env_set MARIADB_RELAY_BIND "$(env_get HOST 127.0.0.1)"
  fi
  env_set HOST 0.0.0.0
  env_set NODE_URL "http://$self:$port"
}
# 되돌릴 때 쓸 원래 env. pair_reset.sh도 이것을 쓴다.
keep_env() { cp -p "$E" "$CI_HOME/env.pre-pair"; chmod 600 "$CI_HOME/env.pre-pair"; }
restart() { svc_down || return 1; wait_maria_down 60 || return 1; svc_up; }
wait_role() { # wait_role <역할> <초>
  n=0
  while [ "$n" -lt "$2" ]; do
    [ "$(pair_role)" = "$1" ] && return 0
    n=$((n + 2)); sleep 2
  done
  return 1
}

if [ "$role" = n1 ]; then
  # ── n1: 주 노드 ──────────────────────────────────────────
  say ""
  say "이 기기가 먼저입니다. 주 노드가 됩니다. 이 기기의 데이터는 그대로 남습니다."
  if [ "$skipcheck" = 1 ]; then
    warn "상대의 상태를 확인하지 않습니다 (--skip-peer-check). 상대에 지켜야 할 데이터가 없는지 직접 봅니다."
  else
    ask_ssh
    say "상대에 SSH로 들어가 상태를 읽습니다 (비밀번호를 물을 수 있습니다)…"
    peer_state=$(on_peer "sh \"$peer_home/pair_setup.sh\" --state") \
      || die "상대의 상태를 읽지 못했습니다 (SSH, 또는 상대에 pair_setup.sh가 없습니다). 아무것도 바꾸지 않았습니다.
상대에 SSH 서버가 없으면 --skip-peer-check를 줍니다."
    why=$(ahead "$peer_state" "$mine_state")
    [ -z "$why" ] || die "상대 기기가 이 기기보다 앞서 있습니다 ($why). 상대 기기에서 먼저 돌려야 합니다. 아무것도 바꾸지 않았습니다."
    if has_data "$peer_state" && ! has_data "$mine_state"; then
      die "상대 기기에는 데이터가 있고 (표 $(val "$peer_state" tables)개, 파일 $(val "$peer_state" files)개) 이 기기는 비어 있습니다.
순서가 바뀌었습니다. 데이터가 있는 기기에서 먼저 돌려야 합니다. 아무것도 바꾸지 않았습니다."
    fi
    if has_data "$peer_state"; then
      warn "상대 기기에도 데이터가 있습니다 (표 $(val "$peer_state" tables)개, 파일 $(val "$peer_state" files)개). 묶으면 그것은 쓰지 않게 됩니다. 상대에서 돌릴 때 --discard-local이 필요합니다."
    else
      ok "상대 기기는 비어 있습니다. 순서가 맞습니다."
    fi
  fi
  # 이름은 데이터에 적혀 있어 바꿀 수 없다. 보통은 n1이다. 전에 n2로 묶였다가 이어받아 주 노드가 된 데이터면 n2인 채로
  # 주 노드가 되고, 상대가 n1이 된다 (그때는 pair.json에 주 노드라고 적혀 있어 이름과 상관없이 주 노드로 뜬다).
  name=$(env_get NODE_NAME n1)
  case "$name" in
    n1) other=n2 ;;
    n2) other=n1
        grep -q '"role":"primary"' "$D/pair.json" 2>/dev/null || die "이 노드의 이름이 n2인데 주 노드였던 적이 없습니다. 주 노드로 만들 수 없습니다. 아무것도 바꾸지 않았습니다." ;;
    *) die "이 노드의 이름이 $name 입니다. 이 스크립트는 이름이 n1이나 n2인 노드만 묶습니다. 아무것도 바꾸지 않았습니다." ;;
  esac
  keep_env
  secret=$(od -An -tx1 -N32 /dev/urandom | tr -d ' \n')
  # 이 데이터가 속한 이중화의 표. 처음 묶을 때 만들고, 다시 묶을 때는 있던 것을 쓴다.
  [ -s "$CI_HOME/.pair-id" ] || od -An -tx1 -N8 /dev/urandom | tr -d ' \n' > "$CI_HOME/.pair-id"
  [ "${#secret}" = 64 ] || die "확인 값을 만들지 못했습니다. 아무것도 바꾸지 않았습니다."
  set_listen
  env_set PEER_URL "http://$self:$cport"
  if [ "$name" = n1 ]; then env_set CLUSTER "n1=http://$self:$cport,n2=http://$peer:$peer_cport"
  else env_set CLUSTER "n1=http://$peer:$peer_cport,n2=http://$self:$cport"; fi
  env_set PAIR_NODE_URL "http://$peer:$peer_port"
  env_set CLUSTER_SECRET "$secret"
  secret=""
  say "설정을 바꿨습니다. 서비스를 다시 띄웁니다 (잠깐 끊깁니다)…"
  if restart && wait_health 120 && wait_role primary 30; then
    printf 'role=primary\nname=%s\nwhen=%s\n' "$name" "$(stamp)" > "$CI_HOME/.pair"
    ok "주 노드로 떴습니다: $(health 3)"
  else
    say "주 노드로 뜨지 않았습니다. 원래 설정으로 되돌립니다…"
    svc_down || true; wait_maria_down 60 || true
    cp -p "$CI_HOME/env.pre-pair" "$E"; rm -f "$CI_HOME/env.pre-pair"
    svc_up || true
    wait_health 120 && die "되돌렸습니다. 원래대로 돌고 있습니다. 까닭은 로그에 있습니다: $CI_HOME/cloudinfra.log"
    die "되돌렸지만 서비스가 답하지 않습니다. 로그를 봅니다: $CI_HOME/cloudinfra.log"
  fi
  sshport=22; [ "$PLATFORM" = termux ] && sshport=8022
  say ""
  say "이제 상대 기기($peer)에서 이것을 돌립니다:"
  say "  sh pair_setup.sh $self$([ "$port" = "$peer_port" ] || printf ':%s' "$port")"
  say "그 기기가 이 기기에 SSH로 들어와 상태와 확인 값을 읽어 갑니다. 물으면 이렇게 답합니다:"
  say "  계정: $(id -un)   포트: $sshport   (SSH 서버가 이 기기에서 돌고 있어야 합니다)"
  say ""
  say "알아 둘 것:"
  say "  - 이 노드는 이제 모든 주소의 $port 포트에서 받습니다 (127.0.0.1도 그대로 됩니다). 같은 공유기의 기기가 이 포트에 직접 닿습니다."
  say "  - 상대가 붙기 전까지는 처음 ${PAIR_FAIL_AFTER:-10}초쯤 쓰기가 거절되고, 그 뒤로는 혼자 쓰기를 받습니다."
  say "  - 두 기기의 주소($self, $peer)가 바뀌면 끊깁니다. 공유기에서 두 주소를 고정해 둡니다."
  exit 0
fi

# ── n2: 대기 노드 ──────────────────────────────────────────
say ""
say "상대가 주 노드로 떠 있습니다. 이 기기는 대기 노드가 됩니다."
ask_ssh
say "주 노드에 SSH로 들어가 상태와 설정을 읽습니다 (비밀번호를 물을 수 있습니다)…"
# 주 노드의 상태와, env에서 필요한 줄만 읽는다. 읽은 값은 화면에 내지 않는다.
got=$(on_peer "sh \"$peer_home/pair_setup.sh\" --state; grep -E '^(CLUSTER|CLUSTER_SECRET|PAIR_NODE_URL|NODE_NAME)=' \"$peer_home/env\"") \
  || die "주 노드의 상태와 설정을 읽지 못했습니다 (SSH). 아무것도 바꾸지 않았습니다."
peer_state=$(printf '%s\n' "$got" | grep -E '^(pair_id|generation|gtid|tables|files)=')
pick() { printf '%s\n' "$got" | sed -n "s/^$1=//p" | tail -1; }
cluster=$(pick CLUSTER); secret=$(pick CLUSTER_SECRET); wants=$(pick PAIR_NODE_URL); peer_name=$(pick NODE_NAME)
got=""
[ -n "$cluster" ] && [ -n "$secret" ] || die "주 노드의 설정에 이중화 값이 없습니다. 주 노드에서 먼저 pair_setup.sh를 돌립니다."
# 주 노드가 기다리는 상대가 이 기기인가. 아니면 이미 다른 기기와 묶인 것이다 (세 번째는 받지 않는다).
[ "$wants" = "http://$self:$port" ] || die "주 노드는 다른 기기($wants)와 묶이게 돼 있습니다. 이 기기($self:$port)는 받지 않습니다. 이중화는 두 대까지입니다. 아무것도 바꾸지 않았습니다."
# 주 노드가 쓰지 않는 이름이 이 노드의 이름이다 (주 노드가 n1이면 n2, n2이면 n1).
case "$peer_name" in n2) newname=n1 ;; *) newname=n2 ;; esac
mine=$(printf '%s' "$cluster" | tr ',' '\n' | sed -n "s/^$newname=//p")
[ -n "$mine" ] || die "주 노드의 CLUSTER에 $newname 이(가) 없습니다. 아무것도 바꾸지 않았습니다."

# 이 기기에 있던 데이터. 대기 노드는 주 노드의 것을 받으므로 비워야 한다.
# 데이터가 있으면 그만둔다. 버려도 되는지는 사람이 정한다 (--discard-local).
# 묶는 동안에는 옆에 둔다 (묶이지 않으면 되돌리는 데 쓴다). 묶인 것을 확인하면 지운다. 보관하지 않는다.
aside="data.pairing-$(stamp)"
why=$(ahead "$mine_state" "$peer_state")
if has_data "$mine_state" || [ -n "$why" ]; then
  say ""
  say "이 기기에 데이터가 있습니다: 표 $(val "$mine_state" tables)개, SQLite DB와 파일 $(val "$mine_state" files)개, $(du -sh "$D" 2>/dev/null | cut -f1)"
  [ -z "$why" ] || say "그리고 이 기기가 주 노드보다 앞서 있습니다 ($why). 이 기기가 n1이 되어야 맞습니다."
  if [ "$discard" != 1 ]; then
    die "대기 노드가 되면 이 데이터는 쓰지 않게 됩니다. 그만둡니다. 아무것도 바꾸지 않았습니다.
  - 이 기기의 데이터를 지켜야 하면: 상대에서 sh pair_reset.sh로 푼 뒤, 이 기기에서 먼저 pair_setup.sh를 돌립니다.
  - 이 기기의 데이터를 버려도 되면: --discard-local을 줍니다 (묶이면 이 기기의 데이터는 지워집니다)."
  fi
  warn "--discard-local: 묶이면 이 기기의 데이터는 지워집니다."
else
  ok "이 기기는 비어 있습니다 (표 0개, 파일 0개)."
fi
peer_pair_id=$(val "$peer_state" pair_id)

keep_env
svc_down || die "서비스를 내리지 못했습니다. 아무것도 바꾸지 않았습니다."
wait_maria_down 60 || { svc_up; die "MariaDB가 내려가지 않았습니다. 아무것도 바꾸지 않았습니다."; }
mv "$D" "$CI_HOME/$aside" || { svc_up; die "데이터를 옮기지 못했습니다. 아무것도 바꾸지 않았습니다."; }
# env가 가리키는 파일 가운데 데이터 폴더 안에 있던 것(직접 접속의 인증서 등)은 이 기기의 것이다.
# 주 노드에서 받아 오는 것이 아니므로 새 데이터 폴더로 가져온다. 없으면 프로그램이 뜨지 못한다.
sed -n 's/^[A-Za-z0-9_]*=//p' "$CI_HOME/env" | while IFS= read -r val; do
  case "$val" in '$HOME'*) val="$HOME${val#\$HOME}" ;; esac   # env는 $HOME으로 적기도 한다 (DATA_DIR과 같은 풀이)
  case "$val" in "$D"/*) ;; *) continue ;; esac
  rel=${val#"$D"/}
  [ -f "$CI_HOME/$aside/$rel" ] || continue
  ( umask 077; mkdir -p "$(dirname "$D/$rel")" ) && cp -p "$CI_HOME/$aside/$rel" "$D/$rel"
done
mkdir -p "$D"; chmod 700 "$D"
# 표는 데이터를 따라간다: 치운 데이터의 표는 그 옆에 두고, 새로 받을 데이터에는 주 노드의 표를 단다.
[ -f "$CI_HOME/.pair-id" ] && mv "$CI_HOME/.pair-id" "$CI_HOME/$aside.pair-id"
[ -z "$peer_pair_id" ] || printf '%s' "$peer_pair_id" > "$CI_HOME/.pair-id"
set_listen
env_set NODE_NAME "$newname"
env_set PEER_URL "$mine"
env_set CLUSTER "$cluster"
env_set PAIR_NODE_URL "http://$peer:$peer_port"
env_set CLUSTER_SECRET "$secret"
printf 'role=standby\nname=%s\nwhen=%s\n' "$newname" "$(stamp)" > "$CI_HOME/.pair"
say "설정을 바꿨습니다. 대기 노드로 띄우고 주 노드의 데이터를 받습니다…"
svc_up || true

# 두 노드가 서로 보이는가: 이 노드가 대기 노드로 떠서 요청을 받고, 주 노드가 여전히 주 노드로 답한다.
status_of() { curl -s -m 5 -H "X-Cloudinfra-Hop: $secret" "http://$1/internal/pair/status" 2>/dev/null; }
joined() {
  case "$(status_of "$self:$port")" in *'"role":"standby"'*'"serving":true'*) ;; *) return 1 ;; esac
  case "$(status_of "$peer:$peer_port")" in *'"role":"primary"'*'"serving":true'*) ;; *) return 1 ;; esac
  # MariaDB를 쓰면 복제가 실제로 주 노드에 붙었는지도 본다. 역할만 맞고 복제가 붙지 않으면 쓰기가 거절된다.
  if [ -n "$(env_get MARIADB_PORT "")" ]; then maria_following || return 1; fi
}
n=0; good=0
while [ "$n" -lt 180 ]; do
  if joined; then good=1; break; fi
  n=$((n + 3)); sleep 3
done
secret=""
if [ "$good" = 1 ]; then
  # 묶였다. 묶는 동안 옆에 두었던 이 기기의 옛 데이터는 더 쓸 일이 없다.
  case "$aside" in data.pairing-*) rm -rf "$CI_HOME/$aside" "$CI_HOME/$aside.pair-id" ;; esac
  ok "묶였습니다. 이 노드: $(health 3)"
  ok "주 노드: $(curl -s -m 5 "http://$peer:$peer_port/v1/health")"
  say ""
  say "알아 둘 것:"
  say "  - 이 노드는 이제 모든 주소의 $port 포트에서 받습니다 (127.0.0.1도 그대로 됩니다)."
  say "  - 두 기기의 주소($self, $peer)가 바뀌면 끊깁니다. 공유기에서 두 주소를 고정해 둡니다."
  exit 0
fi
say "3분 안에 묶이지 않았습니다. 원래대로 되돌립니다…"
svc_down || true; wait_maria_down 60 || true
failed="data.pair-failed-$(stamp)"
mv "$D" "$CI_HOME/$failed"
mv "$CI_HOME/$aside" "$D"
rm -f "$CI_HOME/.pair-id"; [ -f "$CI_HOME/$aside.pair-id" ] && mv "$CI_HOME/$aside.pair-id" "$CI_HOME/.pair-id"
cp -p "$CI_HOME/env.pre-pair" "$E"
rm -f "$CI_HOME/.pair" "$CI_HOME/env.pre-pair"
svc_up || true
if wait_health 120; then
  die "되돌렸습니다. 원래대로 혼자 돌고 있습니다. 받다 만 것은 $CI_HOME/$failed 에 있습니다. 까닭은 로그에 있습니다: $CI_HOME/cloudinfra.log"
fi
die "되돌렸지만 서비스가 답하지 않습니다. 로그를 봅니다: $CI_HOME/cloudinfra.log"
