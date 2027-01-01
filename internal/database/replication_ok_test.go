package database

import (
	"testing"

	"github.com/jeongSeungha/cloudinfra/internal/redundancy/replica"
)

func TestAllInSync(t *testing.T) {
	good := replica.CopyStatus{Node: "n2", Alive: true, InSync: true}
	behind := replica.CopyStatus{Node: "n3", Alive: true}
	dead := replica.CopyStatus{Node: "n3"}
	for _, c := range []struct {
		what   string
		copies []replica.CopyStatus
		want   bool
	}{
		{"no copies", nil, true},
		{"one good copy", []replica.CopyStatus{good}, true},
		{"one copy is behind", []replica.CopyStatus{good, behind}, false},
		{"one copy does not answer", []replica.CopyStatus{good, dead}, false},
	} {
		if got := allInSync(c.copies); got != c.want {
			t.Errorf("%s: %v, want %v", c.what, got, c.want)
		}
	}
}
