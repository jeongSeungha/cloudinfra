package replica

import (
	"context"
	"log"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/control"
)

// 이 파일은 주 노드를 정하는 부분이다. SQLite 엔진의 DB는 MariaDB 엔진과 같은 규칙을 따른다:
// 주 노드는 클러스터에 하나이고, 모든 DB가 그 노드에 있다. 주 노드가 죽으면 다른 노드가 스스로 주 노드가 되어 DB를 가져온다.
//
// 주 노드가 누구인지는 서비스 전용 MariaDB를 쓰면 MariaDB의 주 노드 기록이(Options.Leader), 아니면 여기서 관리하는 기록이 정한다.
// DB를 가져오는 부분은 takeover.go에 있다.

const (
	pairPrimary = "primary"
	pairStandby = "standby"
)

// Primary는 주 노드의 이름이다. 아직 정해지지 않았으면 ""다.
func (r *Replicator) Primary() string {
	if r == nil {
		return ""
	}
	if !r.Enabled() {
		return r.opt.Self
	}
	if r.opt.Leader != nil {
		return r.opt.Leader()
	}
	rec, _, err := r.opt.Store.GetPrimary()
	if err != nil || rec == nil {
		return ""
	}
	return rec.Node
}

func (r *Replicator) peer(ctx context.Context, name string) *Peer {
	peers, err := r.opt.Peers(ctx)
	if err != nil {
		return nil
	}
	for _, p := range peers {
		if p.Name == name {
			return &p
		}
	}
	return nil
}

// lead는 주 노드 기록을 맞추고, 이 노드가 주 노드면 다른 노드에 있는 DB를 가져온다.
func (r *Replicator) lead() {
	defer close(r.led)
	if !r.Enabled() {
		<-r.stop
		return
	}
	t := time.NewTicker(r.opt.PrimaryTick)
	defer t.Stop()
	var was bool
	var next time.Time
	for first := true; ; first = false {
		if !first { // 뜨자마자 한 번 하고, 그 뒤로는 주기마다 한다
			select {
			case <-r.stop:
				return
			case <-t.C:
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		if r.opt.Leader == nil {
			r.elect(ctx)
		}
		is := r.Primary() == r.opt.Self
		if is && (!was || !time.Now().Before(next)) {
			if r.gather(ctx) {
				next = time.Now().Add(r.opt.Interval)
			} else {
				next = time.Time{} // 가져오지 못한 DB가 있다. 다음에 다시 한다
			}
		}
		was = is
		cancel()
	}
}

// elect는 주 노드 기록을 만든다. 주 노드의 "살아 있음"이 3번 연속 보이지 않으면 이 노드가 주 노드가 되겠다고 적는다.
// 기록은 읽은 뒤로 바뀌지 않았을 때만 바뀌므로 여러 노드가 동시에 나서도 하나만 된다.
func (r *Replicator) elect(ctx context.Context) {
	rec, rev, err := r.opt.Store.GetPrimary()
	if err != nil {
		return
	}
	self := r.opt.Self
	switch {
	case rec == nil:
		if r.opt.Pair != pairStandby {
			_, _ = r.opt.Store.SetPrimary(0, control.Primary{Node: self, Epoch: 1})
		}
	case rec.Node == self:
		r.missed = 0
	case r.opt.Pair == pairStandby:
	case r.opt.Pair == pairPrimary:
		// 이중화에서는 투표하는 노드가 주 노드다
		_, _ = r.opt.Store.SetPrimary(rev, control.Primary{Node: self, Epoch: rec.Epoch + 1})
	default:
		if p := r.peer(ctx, rec.Node); p != nil && p.Alive {
			r.missed = 0
			return
		}
		if r.missed++; r.missed < 3 {
			return
		}
		if won, err := r.opt.Store.SetPrimary(rev, control.Primary{Node: self, Epoch: rec.Epoch + 1}); err == nil && won {
			log.Printf("replica: %s가 응답하지 않아 이 노드가 주 노드가 됩니다 (세대 %d)", rec.Node, rec.Epoch+1)
			r.missed = 0
		}
	}
}

// gather는 다른 노드에 있는 SQLite 엔진의 DB를 모두 이 노드로 가져온다. 남은 것이 없으면 참이다.
func (r *Replicator) gather(ctx context.Context) bool {
	all, err := r.opt.Store.AllDatabases()
	if err != nil {
		return false
	}
	done := true
	for i := range all {
		d := &all[i]
		if (d.Engine != "" && d.Engine != "sqlite") || d.Node == r.opt.Self {
			continue
		}
		if r.stopping() {
			return false
		}
		if err := r.TakeOver(ctx, d); err != nil {
			done = false
		}
	}
	return done
}
