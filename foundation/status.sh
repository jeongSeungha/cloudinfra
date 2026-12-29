#!/bin/sh
# cloudinfra가 잘 돌고 있는지 한눈에 본다. 문제가 있으면 끝날 때 1을 돌려준다 (다른 스크립트에서 쓸 수 있다).
#   sh foundation/status.sh
set -u
here=$(cd "$(dirname "$0")" && pwd)
. "$here/lib.sh"

say "cloudinfra 상태 ($(date '+%Y-%m-%d %H:%M'))"
[ -x "$CI_HOME/cloudinfra" ] || die "$CI_HOME 에 cloudinfra가 설치돼 있지 않습니다."

say "서비스"
if has_service; then
  if st=$(svc_status); then ok "$st"; else bad "$st"; fi
else
  warn "서비스로 등록돼 있지 않습니다 (죽어도 다시 켜지지 않습니다)"
fi
if h=$(health 3); then ok "응답함: $h"; else bad "http://$(self_host):$(env_get PORT 7300)/v1/health 가 답하지 않습니다"; fi
ok "설치된 버전: $("$CI_HOME/cloudinfra" version 2>/dev/null || echo '알 수 없음') (파운데이션 $(foundation_version "$here"))"

if [ "$(env_get DB_ENGINE mariadb)" = mariadb ] || [ -n "$(env_get MARIADB_PORT '')" ]; then
  say "MariaDB"
  sock=$(maria_socket)
  if [ -n "$sock" ] && mariadb --no-defaults -S "$sock" -N -e 'select 1' >/dev/null 2>&1; then
    # 복제 상태가 있으면 다른 노드를 따라가는 복제본이다 (읽기 전용 표시만으로는 알 수 없다)
    if mariadb --no-defaults -S "$sock" -e 'show slave status\G' 2>/dev/null | grep -q 'Slave_IO_Running: [YC]'; then role="복제본"; else role="주 노드"; fi
    n=$(mariadb --no-defaults -S "$sock" -N -e "select count(*) from information_schema.schemata where schema_name like 't\\_%'" 2>/dev/null)
    ok "돌고 있음: $role, 고객 데이터베이스 ${n}개"
    lag=$(mariadb --no-defaults -S "$sock" -e 'show slave status\G' 2>/dev/null | sed -n 's/^ *Seconds_Behind_Master: //p')
    case "$lag" in '') ;; NULL) bad "복제가 멈춰 있습니다" ;; 0) ok "복제 지연 없음" ;; *) warn "복제가 ${lag}초 뒤처져 있습니다" ;; esac
  else
    bad "전용 MariaDB에 붙지 못했습니다"
  fi
fi

say "기기"
free=$(free_mb "$CI_HOME")
if [ -z "$free" ]; then warn "남은 저장 공간을 알 수 없습니다"
elif [ "$free" -ge 1024 ]; then ok "남은 저장 공간 $((free / 1024))GB"; else warn "남은 저장 공간 ${free}MB"; fi
ok "데이터 $(du -sh "$CI_HOME/data" 2>/dev/null | cut -f1)"
log=$CI_HOME/cloudinfra.log
if [ -f "$log" ]; then
  crashes=$(grep -c 'SIGSYS\|^panic:\|fatal error' "$log" 2>/dev/null || true)
  [ "${crashes:-0}" -gt 0 ] && warn "로그에 죽은 흔적이 ${crashes}번 있습니다 ($log)" || ok "로그에 죽은 흔적 없음"
  size_mb=$(( $(wc -c < "$log") / 1048576 ))
  [ "$size_mb" -ge 100 ] && warn "로그가 ${size_mb}MB입니다. 서비스를 내린 뒤 지우거나 옮기세요"
fi

say "백업"
last=$(ls -t "$CI_BACKUPS"/cloudinfra-*.tgz "$CI_BACKUPS"/cloudinfra-*.sql.gz 2>/dev/null | head -1)
if [ -z "$last" ]; then
  warn "백업이 없습니다: sh $here/backup.sh"
else
  age_h=$(( ($(date +%s) - $(date -r "$last" +%s)) / 3600 ))
  if [ "$age_h" -le 36 ]; then ok "마지막 백업 ${age_h}시간 전: $(basename "$last")"
  else warn "마지막 백업이 ${age_h}시간 전입니다: $(basename "$last")"; fi
fi
if backup_registered; then ok "매일 백업이 켜져 있습니다"; else warn "매일 백업이 켜져 있지 않습니다: sh $here/backup.sh --schedule"; fi

say ""
if [ "${FAILED:-0}" -gt 0 ]; then say "문제 ${FAILED}개, 주의 ${WARNED:-0}개"; exit 1; fi
say "정상 (주의 ${WARNED:-0}개)"
