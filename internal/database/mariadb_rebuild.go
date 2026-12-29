// 이 파일은 복제본이 주 노드와 어긋났는지 견주고, 어긋났으면 통째로 다시 받는 부분이다 (역할 맞추기는 mariadb_repl.go).

package database

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/control"
)

// diverged는 이 노드의 위치가 주 노드의 복제 기록에 들어 있는지 본다. 들어 있지 않은 것이 있으면 그 위치를 돌려준다.
// 위치는 "영역-서버-순번"이고, 주 노드의 기록 상태에는 영역과 서버마다 마지막 순번이 있다.
// 이 노드의 위치가 가리키는 서버의 순번이 주 노드가 아는 것보다 크면, 주 노드가 받지 못한 쓰기다.
func (c *mariaCtl) diverged(ctx context.Context, rec *control.MariaPrimary) (string, error) {
	var own string
	if err := c.m.admin.QueryRowContext(ctx, "SELECT @@gtid_current_pos").Scan(&own); err != nil {
		return "", err
	}
	if own == "" {
		return "", nil
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	body, err := c.opt.Peers.Get(cctx, rec.Node, "/internal/maria/state")
	if err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(body, 1<<16))
	body.Close()
	if err != nil {
		return "", err
	}
	known := map[string]uint64{} // "영역-서버" → 주 노드가 아는 마지막 순번
	for _, g := range strings.Split(strings.TrimSpace(string(raw)), ",") {
		if key, seq, ok := splitGTID(g); ok && seq > known[key] {
			known[key] = seq
		}
	}
	for _, g := range strings.Split(own, ",") {
		if key, seq, ok := splitGTID(g); ok && seq > known[key] {
			return strings.TrimSpace(g), nil
		}
	}
	return "", nil
}

func splitGTID(g string) (key string, seq uint64, ok bool) {
	g = strings.TrimSpace(g)
	i := strings.LastIndexByte(g, '-')
	if i <= 0 {
		return "", 0, false
	}
	seq, err := strconv.ParseUint(g[i+1:], 10, 64)
	return g[:i], seq, err == nil
}

// State는 이 노드의 복제 기록에 있는 쓰기를 영역과 서버별 마지막 순번으로 돌려준다. 복제본이 붙기 전에 자기 위치와 견준다.
func (m *Maria) State(ctx context.Context) (string, error) {
	var state string
	err := m.admin.QueryRowContext(ctx, "SELECT @@gtid_binlog_state").Scan(&state)
	return state, err
}

// keepStale은 이 노드의 사용자 DB와 전용 계정을 <데이터 폴더>/stale/mariadb-<시각>.sql에 내보낸다. 최근 3개만 둔다.
func (c *mariaCtl) keepStale(ctx context.Context, schemas []string) error {
	dir := filepath.Join(filepath.Dir(filepath.Dir(c.srv.DataDir())), "stale")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file := filepath.Join(dir, "mariadb-"+time.Now().Format("20060102-150405.000")+".sql")
	f, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := c.dump(ctx, f, schemas); err != nil {
		f.Close()
		os.Remove(file)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	log.Printf("mariadb: 다시 받기 전의 내용을 %s에 남겼습니다", file)
	old, _ := filepath.Glob(filepath.Join(dir, "mariadb-*.sql"))
	sort.Strings(old)
	for len(old) > 3 {
		os.Remove(old[0])
		old = old[1:]
	}
	return nil
}

// tenantNames는 이 MariaDB에 있는 사용자 DB(t_…)나 전용 계정(u_…)의 이름들이다.
func (c *mariaCtl) tenantNames(ctx context.Context, query string) ([]string, error) {
	rows, err := c.m.admin.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		if idRe.MatchString(n[2:]) {
			out = append(out, n)
		}
	}
	return out, rows.Err()
}

// tenantUsers는 이 MariaDB에 있는 사용자 쪽 계정의 이름들이다: 내부 계정과 직접 접속 계정.
func (c *mariaCtl) tenantUsers(ctx context.Context) ([]string, error) {
	rows, err := c.m.admin.QueryContext(ctx, listUsers)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		if loginRe.MatchString(n) && n != replUser {
			out = append(out, n)
		}
	}
	return out, rows.Err()
}

// DumpTo는 주 노드에서 사용자 DB와 전용 계정을 모두 SQL로 내보낸다. 복제본이 통째로 다시 받을 때 쓴다.
// 내보내는 동안에는 DB를 만들고 지우는 일을 막는다 (내보낸 목록과 위치가 어긋나지 않게).
func (m *Maria) DumpTo(ctx context.Context, w io.Writer) error {
	c := m.ctl
	if c == nil {
		return errors.New("not managed")
	}
	if role, _, _ := c.state(); role != "primary" {
		return errors.New("not primary")
	}
	c.createMu.Lock()
	defer c.createMu.Unlock()
	schemas, err := c.tenantNames(ctx, listSchemas)
	if err != nil {
		return err
	}
	return c.dump(ctx, w, schemas)
}

// dump는 schemas와 전용 계정을 모두 SQL로 쓴다. 호출하는 쪽이 createMu를 잡고 있어야 한다.
func (c *mariaCtl) dump(ctx context.Context, w io.Writer, schemas []string) error {
	m := c.m
	if len(schemas) == 0 {
		var pos string
		if err := m.admin.QueryRowContext(ctx, "SELECT @@gtid_binlog_pos").Scan(&pos); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "-- SET GLOBAL gtid_slave_pos='%s';\n", pos); err != nil {
			return err
		}
	} else if err := c.srv.Dump(ctx, w, schemas); err != nil {
		return err
	}
	users, err := c.tenantUsers(ctx)
	if err != nil {
		return err
	}
	for _, u := range users {
		var create string
		who := m.at(u)
		if err := m.admin.QueryRowContext(ctx, "SHOW CREATE USER "+who).Scan(&create); err != nil {
			// 아직 좁히지 않은 내부 계정이다 (localize가 곧 바꾼다)
			who = "'" + u + "'@'%'"
			if err := m.admin.QueryRowContext(ctx, "SHOW CREATE USER "+who).Scan(&create); err != nil {
				return err
			}
		}
		lines := []string{create}
		rows, err := m.admin.QueryContext(ctx, "SHOW GRANTS FOR "+who)
		if err != nil {
			return err
		}
		for rows.Next() {
			var g string
			if rows.Scan(&g) == nil {
				lines = append(lines, g)
			}
		}
		rows.Close()
		if _, err := io.WriteString(w, strings.Join(lines, ";\n")+";\n"); err != nil {
			return err
		}
	}
	_, err = io.WriteString(w, "-- cloudinfra dump complete\n")
	return err
}

var gtidLine = regexp.MustCompile(`^-- SET GLOBAL gtid_slave_pos='([0-9,\-]*)';`)

// rebuild는 이 노드의 사용자 DB와 전용 계정을 버리고 주 노드에서 통째로 다시 받은 뒤, 받은 위치부터 복제를 잇는다.
func (c *mariaCtl) rebuild(ctx context.Context, rec *control.MariaPrimary) error {
	began := time.Now()
	_ = os.Remove(c.syncedFile())
	body, err := c.opt.Peers.Get(ctx, rec.Node, "/internal/maria/dump")
	if err != nil {
		return err
	}
	defer body.Close()
	file := filepath.Join(filepath.Dir(c.srv.DataDir()), "incoming.sql")
	defer os.Remove(file)
	f, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.Copy(f, body); err != nil {
		return err
	}
	// 위치를 찾고, 끝까지 온전히 받았는지 본다
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	pos, found, complete := "", false, false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 256<<20)
	for sc.Scan() {
		line := sc.Text()
		if m := gtidLine.FindStringSubmatch(line); m != nil && !found {
			pos, found = m[1], true
		}
		complete = line == "-- cloudinfra dump complete"
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if !found || !complete {
		return errors.New("주 노드가 보낸 내용이 온전하지 않습니다")
	}

	if err := c.m.exec(ctx, "STOP SLAVE"); err != nil {
		return err
	}
	if err := c.m.exec(ctx, "RESET SLAVE ALL"); err != nil {
		return err
	}
	schemas, err := c.tenantNames(ctx, listSchemas)
	if err != nil {
		return err
	}
	users, err := c.tenantUsers(ctx)
	if err != nil {
		return err
	}
	if c.opt.Pair != "" && len(schemas) > 0 {
		// 이중화에서는 주 노드였던 노드도 여기로 온다. 이 노드에만 있던 쓰기가 있을 수 있으므로 버리기 전에 파일로 남긴다.
		if err := c.keepStale(ctx, schemas); err != nil {
			return fmt.Errorf("버리기 전에 내보내지 못했습니다: %w", err)
		}
	}
	var drops []string
	for _, s := range schemas {
		drops = append(drops, "DROP DATABASE IF EXISTS `"+s+"`")
	}
	for _, u := range users {
		drops = append(drops, c.m.dropUser(u))
	}
	if err := c.quiet(ctx, drops...); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := c.srv.Load(ctx, f); err != nil {
		return err
	}
	// 이 노드의 변경 기록을 비운다. 남아 있으면 주 노드가 모르는 기록을 가진 노드로 보여 붙지 못한다.
	for _, q := range []string{"RESET MASTER", "SET GLOBAL gtid_slave_pos = '" + pos + "'", "SET GLOBAL rpl_semi_sync_slave_enabled = ON"} {
		if err := c.m.exec(ctx, q); err != nil {
			return err
		}
	}
	if err := c.changeMaster(ctx, rec, "slave_pos"); err != nil {
		return err
	}
	c.m.mu.Lock()
	c.m.narrow = map[string]bool{}
	c.m.mu.Unlock()
	if err := os.WriteFile(c.syncedFile(), nil, 0o600); err != nil {
		return err
	}
	log.Printf("mariadb: %s에서 통째로 다시 받았습니다 (%s, 위치 %q)", rec.Node, time.Since(began).Round(time.Millisecond), pos)
	return nil
}
