// 이 파일은 서비스 전용 MariaDB의 주 노드가 죽었을 때 복제본이 이어받는 부분이다 (역할 맞추기는 mariadb_repl.go).

package database

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/control"
)

// watch는 복제본일 때 주기적으로 한다: 복제가 깨졌으면 다시 받고, 주 노드가 죽었으면 이어받기를 시도한다.
func (c *mariaCtl) watch(ctx context.Context, rec *control.MariaPrimary, rev int64) {
	st, err := c.slaveStatus(ctx)
	if err != nil {
		return
	}
	// 주 노드가 죽었다고 보는 경우는 둘이다: 서비스의 "살아 있음"이 없거나, 주 노드가 자기 MariaDB가 죽었다고 적었다
	alive := c.opt.Peers.Alive(ctx, rec.Node) && !rec.Down
	if alive && (!st.configured || st.ioErr == 1236 || st.sqlErr != 0) {
		// 1236: 이 노드에 주 노드가 모르는 쓰기가 있다 (주 노드였다가 돌아왔다). 그 밖의 적용 오류도 내용이 어긋났다는 뜻이다.
		log.Printf("mariadb: 복제가 어긋났습니다 (받기 오류 %d, 적용 오류 %d). %s에서 통째로 다시 받습니다.", st.ioErr, st.sqlErr, rec.Node)
		if err := c.rebuild(ctx, rec); err != nil {
			log.Printf("mariadb: 다시 받지 못했습니다: %v", err)
		}
		return
	}
	c.mu.Lock()
	switch {
	case alive:
		c.missed = 0
	case rec.Down:
		c.missed = 3 // 주 노드가 스스로 알린 것이라 더 기다리지 않는다
	default:
		c.missed++
	}
	missed := c.missed
	c.mu.Unlock()
	if missed >= 3 && c.opt.Pair != pairStandby {
		c.tryPromote(ctx, rec, rev)
	}
}

// drain은 받아 둔 복제 기록을 끝까지 적용할 때까지 잠깐 기다린다. 주 노드가 죽은 뒤 이어받기 전에 한다:
// 성공으로 답한 쓰기는 복제본이 "받은" 것까지만 보장되므로, 적용하지 않고 이어받으면 그 쓰기를 잃는다.
func (c *mariaCtl) drain(ctx context.Context) {
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		st, err := c.slaveStatus(ctx)
		if err != nil || !st.configured || !st.sqlRunning || st.appliedAll {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// takeOver는 이중화에서 투표하는 노드가 MariaDB의 주 노드 기록을 가져온다.
// 이 노드의 내용이 온전하지 않으면 (한 번도 다 받지 못했으면) 가져오지 않는다. 빈 내용으로 주 노드가 되면 안 된다.
func (c *mariaCtl) takeOver(ctx context.Context, rec *control.MariaPrimary, rev int64) {
	if !c.synced() {
		c.mu.Lock()
		first := c.role != "blocked"
		c.role, c.primary, c.epoch = "blocked", rec.Node, rec.Epoch
		c.mu.Unlock()
		if first {
			log.Printf("mariadb: 이 노드의 내용이 온전하지 않아 주 노드가 되지 않습니다 (%s에서 다 받지 못한 채로 이어받았습니다). MariaDB 엔진의 DB는 %s가 돌아와야 쓸 수 있습니다.", rec.Node, rec.Node)
		}
		return
	}
	c.drain(ctx)
	next := control.MariaPrimary{Node: c.opt.Store.Node(), Host: c.opt.Host, Port: c.srv.Port(), Epoch: rec.Epoch + 1}
	won, err := c.opt.Store.SetMariaPrimary(rev, next)
	if err != nil || !won {
		return
	}
	log.Printf("mariadb: 이중화의 주 노드로서 %s에게서 이어받습니다", rec.Node)
	if err := c.becomePrimary(ctx, &next); err != nil {
		log.Printf("mariadb: 주 노드가 되지 못했습니다: %v", err)
	}
}

// SetSolo는 이중화에서 대기 노드가 꺼졌는지(참)를 알려 준다. 참이면 복제본 없이도 쓰기를 받는다.
func (m *Maria) SetSolo(on bool) {
	if m.ctl == nil {
		return
	}
	m.ctl.mu.Lock()
	m.ctl.soloWant = on
	m.ctl.mu.Unlock()
}

// settleSolo는 주 노드일 때 주기마다 한다: 혼자 돌아야 하면 복제본의 답을 기다리지 않게 하고,
// 대기 노드가 복제본으로 다시 붙었으면 기다리게 되돌린다.
func (c *mariaCtl) settleSolo(ctx context.Context) {
	c.mu.Lock()
	want, now := c.soloWant, c.solo
	c.mu.Unlock()
	switch {
	case want && !now:
		if c.m.exec(ctx, "SET GLOBAL rpl_semi_sync_master_timeout = "+semiWaitSolo) != nil {
			return
		}
		log.Printf("mariadb: 대기 노드가 응답하지 않아 복제 없이 쓰기를 받습니다")
	case !want && now:
		if c.replicas(ctx) == 0 {
			return // 아직 복제본으로 붙지 않았다 (다시 받는 중일 수 있다)
		}
		if c.m.exec(ctx, "SET GLOBAL rpl_semi_sync_master_timeout = "+semiWaitForever) != nil {
			return
		}
		log.Printf("mariadb: 대기 노드가 복제본으로 붙어 다시 복제를 기다립니다")
	default:
		return
	}
	c.mu.Lock()
	c.solo = want
	c.mu.Unlock()
}

func (c *mariaCtl) alone() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.solo
}

// Drain은 받아 둔 복제 기록을 끝까지 적용할 때까지 잠깐 기다린다. 이어받으려고 서비스를 내리기 전에 부른다.
func (m *Maria) Drain(ctx context.Context) {
	if m.ctl != nil {
		m.ctl.drain(ctx)
	}
}

// Healthy는 복제본인 이 노드가 주 노드를 온전히 따라가고 있는지다. 이어받아도 되는지 판단할 때 쓴다.
func (m *Maria) Healthy(ctx context.Context) bool {
	c := m.ctl
	if c == nil || !c.synced() {
		return false
	}
	if role, _, _ := c.state(); role != "replica" {
		return false
	}
	st, err := c.slaveStatus(ctx)
	return err == nil && st.configured && st.sqlRunning && st.sqlErr == 0 && st.ioErr == 0 && st.ioRunningState == "Yes"
}

// Pos는 이 노드의 MariaDB가 어디까지 적용했는지 돌려준다. wait가 참이면 받은 기록을 끝까지 적용할 때까지 잠깐 기다린다.
// healthy는 이 노드의 내용을 믿어도 되는지다 (한 번도 온전히 받지 못했거나 적용이 멈췄으면 거짓).
func (m *Maria) Pos(ctx context.Context, wait bool) (seq uint64, healthy bool) {
	c := m.ctl
	if c == nil {
		return 0, false
	}
	role, _, _ := c.state()
	// 역할이 정해지기 전(막 떴다)에는 이 노드의 내용을 믿을 수 없다. 주 노드였다가 돌아온 노드는
	// 새 주 노드에 없는 쓰기를 갖고 있을 수 있고, 그것은 따라가기 시작할 때 가려낸다.
	healthy = c.synced() && (role == "primary" || role == "replica")
	if role == "replica" {
		deadline := time.Now().Add(5 * time.Second)
		for {
			st, err := c.slaveStatus(ctx)
			if err != nil || st.sqlErr != 0 || !st.sqlRunning {
				healthy = false
				break
			}
			if st.appliedAll || !wait {
				break
			}
			if time.Now().After(deadline) {
				healthy = false // 다 적용하지 못한 채로는 최신이라고 말할 수 없다
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	var pos string
	if err := m.admin.QueryRowContext(ctx, "SELECT @@gtid_current_pos").Scan(&pos); err != nil {
		return 0, false
	}
	return gtidSeq(pos), healthy
}

// gtidSeq는 "0-3-128" 같은 위치에서 순번(128)을 꺼낸다. 순번은 주 노드가 바뀌어도 이어서 커진다.
func gtidSeq(pos string) uint64 {
	var top uint64
	for _, one := range strings.Split(pos, ",") {
		parts := strings.Split(strings.TrimSpace(one), "-")
		if len(parts) == 3 {
			if n, err := strconv.ParseUint(parts[2], 10, 64); err == nil && n > top {
				top = n
			}
		}
	}
	return top
}

func (c *mariaCtl) peerPos(ctx context.Context, node string, wait bool) (seq uint64, healthy, ok bool) {
	path := "/internal/maria/pos"
	if wait {
		path += "?wait=1"
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	body, err := c.opt.Peers.Get(ctx, node, path)
	if err != nil {
		return 0, false, false
	}
	defer body.Close()
	var h int
	if _, err := fmt.Fscan(body, &seq, &h); err != nil {
		return 0, false, false
	}
	return seq, h == 1, true
}

// tryPromote는 주 노드가 죽었을 때 이 노드가 이어받아도 되는지 보고, 되면 합의 저장소의 기록을 바꾼다.
//
// 반동기 복제는 "복제본 하나가 받았다"까지만 보장한다. 그래서 (1) 받은 기록을 끝까지 적용한 뒤의 위치로 견주고,
// (2) 살아 있는 복제본 가운데 가장 앞선 노드만 이어받는다. 다른 복제본이 답하지 않으면 누가 앞섰는지 알 수 없으므로 기다린다.
func (c *mariaCtl) tryPromote(ctx context.Context, rec *control.MariaPrimary, rev int64) {
	mine, healthy := c.m.Pos(ctx, true)
	if !healthy {
		return
	}
	others, err := c.opt.Peers.Others(ctx)
	if err != nil {
		return
	}
	self := c.opt.Store.Node()
	for _, node := range others {
		if node == rec.Node {
			continue
		}
		seq, ok, answered := c.peerPos(ctx, node, true)
		if !answered {
			return
		}
		if ok && (seq > mine || (seq == mine && node < self)) {
			return // 그 노드가 이어받는다
		}
	}
	won, err := c.opt.Store.SetMariaPrimary(rev, control.MariaPrimary{Node: self, Host: c.opt.Host, Port: c.srv.Port(), Epoch: rec.Epoch + 1})
	if err != nil || !won {
		return
	}
	log.Printf("mariadb: %s가 응답하지 않아 이 노드가 이어받습니다 (순번 %d)", rec.Node, mine)
	rec2 := control.MariaPrimary{Node: self, Epoch: rec.Epoch + 1}
	if err := c.becomePrimary(ctx, &rec2); err != nil {
		log.Printf("mariadb: 주 노드가 되지 못했습니다: %v", err)
	}
}
