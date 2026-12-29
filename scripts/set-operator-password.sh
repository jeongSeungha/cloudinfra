#!/bin/sh
# 운영자 계정의 비밀번호 정하기. 계정이 없으면 만들고, 있으면 비밀번호를 다시 정한다.
#   sh set-operator-password.sh [이름]
# 서버가 도는 기기에서, 서버가 떠 있을 때 실행한다. 비밀번호는 화면에 보이지 않게 두 번 묻는다.
# 서버를 다시 띄우지 않아도 다음 로그인부터 새 비밀번호가 쓰인다. 그 운영자의 로그인은 모두 풀린다.
#
# 서버의 설정 파일(env)을 읽어 `cloudinfra operator`를 부른다. 설치 폴더는 이 순서로 찾는다:
#   1) 환경 변수 CLOUDINFRA_HOME   2) 이 스크립트가 있는 폴더   3) 그 위 폴더   4) ~/cloudinfra
# 설치 폴더에는 실행 파일 cloudinfra와 설정 파일 env가 있어야 한다.
# 이름을 빼면 env의 ADMIN_NAMES에 적힌 이름을 쓴다 (하나뿐일 때). 이름은 대소문자를 가린다.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
home=""
for dir in "${CLOUDINFRA_HOME:-}" "$here" "$here/.." "$HOME/cloudinfra"; do
  if [ -n "$dir" ] && [ -x "$dir/cloudinfra" ] && [ -f "$dir/env" ]; then
    home=$(cd "$dir" && pwd)
    break
  fi
done
if [ -z "$home" ]; then
  echo "cloudinfra의 설치 폴더를 찾지 못했습니다 (실행 파일 cloudinfra와 설정 파일 env가 있는 폴더)." >&2
  echo "CLOUDINFRA_HOME=<폴더> sh $0 처럼 알려 주세요." >&2
  exit 1
fi

cd "$home"
set -a
. ./env
set +a
exec ./cloudinfra operator "$@"
