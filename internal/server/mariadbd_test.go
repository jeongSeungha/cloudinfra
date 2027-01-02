package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jeongSeungha/cloudinfra/internal/database/mariadbd"
)

// TestMariaKeepsOtherServersTempTables는 같은 기기에서 도는 다른 MariaDB의 임시 표를 건드리지 않는지 본다.
// MariaDB는 뜰 때 임시 폴더에 남은 임시 표를 지우는데, 그것이 다른 MariaDB가 쓰고 있는 것인지는 가리지 않는다.
func TestMariaKeepsOtherServersTempTables(t *testing.T) {
	bin := mariaBin(t)
	shared := t.TempDir()
	t.Setenv("TMPDIR", shared)
	theirs := filepath.Join(shared, "#sql-temptable-1-1-1.MAI")
	if err := os.WriteFile(theirs, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := mariadbd.Start(mariadbd.Options{Dir: t.TempDir(), Bin: bin, Bind: "127.0.0.1", Port: freePort(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()

	if _, err := os.Stat(theirs); err != nil {
		t.Fatalf("다른 MariaDB의 임시 표가 지워졌습니다: %v", err)
	}
}
