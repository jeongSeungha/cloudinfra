#!/bin/sh
# 파운데이션의 버전과 cloudinfra 프로그램의 버전을 보여 준다.
#   sh foundation/version.sh
# 파운데이션의 버전은 이 폴더의 VERSION 파일에 있고, 프로그램의 버전과 따로 움직인다.
# 프로그램은 설치된 실행 파일의 버전과 지금 돌고 있는 서비스의 버전을 둘 다 보여 준다
# (실행 파일을 바꾸고 서비스를 다시 띄우지 않았으면 둘이 다르다).
set -u
here=$(cd "$(dirname "$0")" && pwd)
. "$here/lib.sh"

say "파운데이션  $(foundation_version "$here")"
if [ -x "$CI_HOME/cloudinfra" ]; then
  installed=$("$CI_HOME/cloudinfra" version 2>/dev/null || echo '알 수 없음')
  say "프로그램    $installed  ($CI_HOME/cloudinfra)"
  running=$(health 3 | sed -n 's/.*"version":"\([^"]*\)".*/\1/p')
  if [ -z "$running" ]; then say "돌고 있는 것  없음 (서비스가 답하지 않습니다)"
  elif [ "$running" = "$installed" ]; then say "돌고 있는 것  $running"
  else say "돌고 있는 것  $running  (설치된 실행 파일과 다릅니다. $(svc_cmd restart) 로 맞춥니다)"
  fi
else
  say "프로그램    설치돼 있지 않음 ($CI_HOME)"
fi
