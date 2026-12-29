#!/bin/sh
# cloudinfra의 데이터를 백업한다.
#   sh foundation/backup.sh              서비스를 내리지 않고: 전용 MariaDB 전체를 내보내고 설정(env)을 복사한다
#   sh foundation/backup.sh --full       서비스를 잠깐 내리고 데이터 폴더 전체를 묶는다 (계정, API 키, 파일 저장소, SQLite 포함)
#   sh foundation/backup.sh --schedule   매일 새벽 4시쯤 백업하도록 등록한다 (안드로이드는 runit 서비스, 우분투는 systemd 타이머)
#   sh foundation/backup.sh --unschedule 그 등록을 지운다
#
# 무엇이 들어가는가.
#   기본: MariaDB 엔진의 데이터베이스(고객의 표와 데이터)와 env. 계정과 API 키, 파일 저장소, SQLite 엔진의 DB는 들어가지 않는다.
#         그것들은 합의 저장소와 파일에 있어서, 서비스가 도는 동안에는 온전히 복사할 수 없다.
#   --full: 전부. 대신 묶는 동안(보통 몇 초) 서비스가 멈춘다. 노드가 하나면 그동안 붙어 있는 프로그램의 DB도 끊긴다.
# 되살리기는 docs/implementation.md의 "백업과 되살리기"에 있다.
# 백업은 CLOUDINFRA_BACKUPS(기본 설치 폴더의 backups/)에 쌓이고, 종류마다 최근 KEEP개(기본 14)만 남긴다.
# 백업은 같은 기기에 있다. 기기를 잃으면 함께 사라지므로 다른 곳으로도 옮겨 두어야 한다.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
. "$here/lib.sh"
KEEP=${KEEP:-14}
mode=${1:-online}

prune() { # prune '<패턴>': 최근 KEEP개만 남긴다
  ls -t $1 2>/dev/null | awk -v keep="$KEEP" 'NR > keep' | while read -r f; do rm -f -- "$f"; done
}

case "$mode" in
  --schedule)
    [ "$(svc_kind)" != none ] || die "이 환경에는 서비스 관리자가 없습니다. cron에 'sh $here/backup.sh'를 넣으세요."
    backup_register "$here/backup.sh" "$KEEP" || die "매일 백업을 등록하지 못했습니다."
    say "매일 백업을 등록했습니다 (새벽 4시대). 기록: $CI_BACKUPS/backup.log"
    exit 0 ;;
  --unschedule)
    backup_registered || die "등록된 매일 백업이 없습니다."
    backup_unregister
    say "매일 백업 등록을 지웠습니다. 이미 만든 백업은 그대로 있습니다."
    exit 0 ;;
  online|--full) ;;
  *) die "모르는 옵션: $mode (쓸 수 있는 것: --full, --schedule, --unschedule)" ;;
esac

[ -f "$CI_HOME/env" ] || die "$CI_HOME/env 가 없습니다. cloudinfra가 설치돼 있지 않습니다."
mkdir -p "$CI_BACKUPS" && chmod 700 "$CI_BACKUPS"
ts=$(stamp)
umask 077

if [ "$mode" = --full ]; then
  has_service || die "--full은 서비스로 등록된 설치에서만 씁니다 (서비스를 내렸다 올려야 합니다)."
  out=$CI_BACKUPS/cloudinfra-full-$ts.tgz
  say "서비스를 내립니다…"
  svc_down || die "서비스를 내리지 못했습니다. 백업하지 않았습니다."
  rc=0
  wait_maria_down || rc=1
  [ "$rc" = 0 ] && { tar -czf "$out" -C "$CI_HOME" data env || rc=$?; }
  svc_up
  [ "$rc" = 0 ] || { rm -f "$out"; die "묶지 못했습니다. 서비스는 다시 올렸습니다."; }
  wait_health 90 || die "백업은 만들었지만 서비스가 다시 답하지 않습니다: $out"
  prune "$CI_BACKUPS/cloudinfra-full-*.tgz"
  say "백업했습니다: $out ($(du -h "$out" | cut -f1)). 서비스는 다시 돌고 있습니다."
  exit 0
fi

sock=$(maria_socket)
[ -n "$sock" ] || die "전용 MariaDB의 소켓을 찾지 못했습니다. MariaDB 엔진을 쓰지 않는 설치라면 --full로 백업하세요."
out=$CI_BACKUPS/cloudinfra-$ts.sql.gz
# 내보내다 실패한 파일을 온전한 백업으로 남기지 않는다
if mariadb-dump --no-defaults -S "$sock" --single-transaction --routines --triggers --skip-add-locks --all-databases > "$out.sql.tmp" \
   && tail -1 "$out.sql.tmp" | grep -q 'Dump completed'; then
  gzip -c "$out.sql.tmp" > "$out" && rm -f "$out.sql.tmp"
else
  rm -f "$out.sql.tmp"
  die "MariaDB를 내보내지 못했습니다. 백업을 만들지 않았습니다."
fi
cp "$CI_HOME/env" "$CI_BACKUPS/cloudinfra-$ts.env"
prune "$CI_BACKUPS/cloudinfra-2*.sql.gz"
prune "$CI_BACKUPS/cloudinfra-2*.env"
say "$(date '+%Y-%m-%d %H:%M') 백업했습니다: $out ($(du -h "$out" | cut -f1))"
