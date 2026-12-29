#!/bin/sh
# 폰에 올릴 묶음을 만든다 (개발하는 컴퓨터에서 돌린다. Go가 있어야 한다).
#   sh scripts/package.sh [출력 폴더]
# 지금 체크아웃한 소스를 폰용(GOOS=android GOARCH=arm64)으로 빌드해
# cloudinfra-<버전>-android-arm64.tgz 를 만든다. 안에는 실행 파일, foundation/, install.sh,
# set-operator-password.sh, pair_setup.sh, pair_reset.sh 가 들어 있다. 폰에서는 풀고 나서:
#   sh foundation/setup.sh    (처음 한 번)
#   sh install.sh             (처음 설치)   또는   sh foundation/update.sh   (새 버전으로. 실행 파일과 스크립트를 함께 바꾼다)
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
out=$(mkdir -p "${1:-$root/dist}" && cd "${1:-$root/dist}" && pwd)
ver=$(cd "$root" && go run ./cmd/cloudinfra version)
name=cloudinfra-$ver-android-arm64
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/$name/foundation"
(cd "$root" && CGO_ENABLED=0 GOOS=android GOARCH=arm64 go build -o "$work/$name/cloudinfra" ./cmd/cloudinfra)
cp "$root"/foundation/*.sh "$root/foundation/VERSION" "$work/$name/foundation/"
cp "$root/scripts/install.sh" "$root/scripts/set-operator-password.sh" "$root/scripts/pair_setup.sh" "$root/scripts/pair_reset.sh" "$work/$name/"
COPYFILE_DISABLE=1 tar -czf "$out/$name.tgz" -C "$work" "$name"
echo "$out/$name.tgz"
