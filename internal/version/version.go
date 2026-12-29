// Package version은 이 프로그램의 버전을 알려 준다.
//
// 번호는 같은 폴더의 VERSION 파일에 있고 실행 파일에 들어간다. 릴리스할 때 release 브랜치에서 이 파일을 고치고,
// main에 합친 커밋에 같은 번호로 태그(vX.Y.Z)를 붙인다.
// 태그가 붙은 커밋을 수정 없이 빌드하면 "0.1.0"이고, 그 밖의 빌드는 커밋을 붙여 "0.1.0+aff7622"로 보인다
// (수정 중인 파일이 있었으면 "0.1.0+aff7622.dirty"). 그래서 개발 중인 빌드를 릴리스로 오해하지 않는다.
package version

import (
	_ "embed"
	"runtime/debug"
	"strings"
)

//go:embed VERSION
var file string

// Number는 VERSION 파일의 번호다.
func Number() string { return strings.TrimSpace(file) }

// String은 이 실행 파일의 버전이다.
func String() string {
	info, _ := debug.ReadBuildInfo()
	return format(Number(), info)
}

// format은 번호에 빌드한 커밋을 붙인다. 커밋을 모르면(git 저장소 밖에서 빌드) 번호만 준다.
func format(number string, info *debug.BuildInfo) string {
	if info == nil {
		return number
	}
	var rev string
	var dirty bool
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		return number
	}
	// Go는 태그가 붙은 커밋을 수정 없이 빌드하면 모듈 버전을 그 태그로 둔다.
	if info.Main.Version == "v"+number && !dirty {
		return number
	}
	if len(rev) > 7 {
		rev = rev[:7]
	}
	out := number + "+" + rev
	if dirty {
		out += ".dirty"
	}
	return out
}
