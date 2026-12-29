package version

import (
	"regexp"
	"runtime/debug"
	"testing"
)

func build(mainVersion, rev, modified string) *debug.BuildInfo {
	info := &debug.BuildInfo{Main: debug.Module{Version: mainVersion}}
	if rev != "" {
		info.Settings = append(info.Settings, debug.BuildSetting{Key: "vcs.revision", Value: rev})
	}
	if modified != "" {
		info.Settings = append(info.Settings, debug.BuildSetting{Key: "vcs.modified", Value: modified})
	}
	return info
}

func TestFormat(t *testing.T) {
	const rev = "aff7622b44201234567890abcdef1234567890ab"
	cases := []struct {
		name string
		info *debug.BuildInfo
		want string
	}{
		{"tagged release", build("v0.1.0", rev, "false"), "0.1.0"},
		{"after the tag", build("v0.1.1-0.20261210085925-aff7622b4420", rev, "false"), "0.1.0+aff7622"},
		{"tagged but modified", build("v0.1.0+dirty", rev, "true"), "0.1.0+aff7622.dirty"},
		{"tag does not match the file", build("v0.2.0", rev, "false"), "0.1.0+aff7622"},
		{"no tags fetched", build("v0.0.0-20261210085925-aff7622b4420", rev, "false"), "0.1.0+aff7622"},
		{"built outside git", build("(devel)", "", ""), "0.1.0"},
		{"no build info", nil, "0.1.0"},
	}
	for _, c := range cases {
		if got := format("0.1.0", c.info); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// VERSION 파일은 SemVer의 MAJOR.MINOR.PATCH여야 한다. 태그 vX.Y.Z와 짝을 맞추기 때문이다.
func TestNumberIsSemVer(t *testing.T) {
	if !regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$`).MatchString(Number()) {
		t.Fatalf("VERSION %q is not MAJOR.MINOR.PATCH", Number())
	}
}
