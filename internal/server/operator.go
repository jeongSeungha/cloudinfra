package server

import (
	"bufio"
	"crypto/subtle"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/jeongSeungha/cloudinfra/internal/apierr"
	"github.com/jeongSeungha/cloudinfra/internal/control"
	"github.com/jeongSeungha/cloudinfra/internal/database"
	"github.com/jeongSeungha/cloudinfra/internal/redundancy/replica"
	"github.com/jeongSeungha/cloudinfra/internal/secrets"
	"github.com/jeongSeungha/cloudinfra/internal/version"
)

// 운영자 계정.
//
// 운영자는 서비스를 관리하는 사람이다 (계정, 한도, 막은 주소, 서비스의 상태). 고객 계정과 달리
// 데이터베이스와 파일 저장소를 갖지 않고 API 키도 없다. 웹 화면에 로그인해서만 일한다.
//
// 운영자 계정은 가입으로 만들 수 없다. 서버가 도는 기기에서 `cloudinfra operator <이름>`으로 만든다.
// 그 명령은 DATA_DIR의 파일에 있는 값(LocalTokenFile)을 읽어 이 서버에 보낸다. 그 파일을 읽을 수 있다는 것,
// 곧 서버의 데이터를 만질 수 있는 사람이라는 것이 운영자라는 증명이다.

// errOperatorOnly는 운영자 계정이 고객의 기능을 부를 때 준다.
var errOperatorOnly = apierr.New(403, "operator_only", "운영자 계정은 서비스를 관리하기만 합니다. 데이터베이스와 파일 저장소는 고객 계정으로 씁니다.")

const (
	// LocalTokenFile은 DATA_DIR 안의 파일 이름이다. 서버가 뜰 때마다 새 값을 적는다.
	LocalTokenFile = "local-token"
	// LocalTokenHeader로 그 값을 보낸다.
	LocalTokenHeader  = "X-Cloudinfra-Local"
	localOperatorPath = "/internal/operator"
	// LocalOperatorPath는 `cloudinfra operator`가 부르는 주소다.
	LocalOperatorPath = localOperatorPath
)

// writeLocalToken은 이 기기에서 온 명령을 알아볼 값을 새로 만들어 DATA_DIR에 적는다 (본인만 읽는다).
func (a *App) writeLocalToken() {
	token := secrets.NewSession()
	path := filepath.Join(a.opt.DataDir, LocalTokenFile)
	_ = os.Remove(path) // 권한이 느슨한 옛 파일에 덮어쓰지 않는다
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		log.Printf("운영자 명령용 파일을 만들지 못했습니다 (cloudinfra operator를 쓸 수 없습니다): %v", err)
		return
	}
	a.localToken = token
}

// localOperator는 운영자 계정을 만들거나, 이미 있으면 비밀번호를 다시 정한다.
// 값이 맞지 않으면 없는 주소처럼 답한다. 앞단(Caddy)을 거쳐 온 요청은 값이 맞아도 받지 않는다.
func (a *App) localOperator(q *request) {
	got := q.r.Header.Get(LocalTokenHeader)
	if q.r.Method != "POST" || a.localToken == "" || got == "" || q.r.Header.Get("X-Forwarded-For") != "" ||
		subtle.ConstantTimeCompare([]byte(got), []byte(a.localToken)) != 1 {
		q.w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		q.w.WriteHeader(404)
		return
	}
	if err := a.makeOperator(q); err != nil {
		a.fail(q, err)
	}
}

func (a *App) makeOperator(q *request) error {
	var body struct{ Name, Password string }
	if err := a.readJSON(q, &body); err != nil {
		return err
	}
	if !accountNameRe.MatchString(body.Name) {
		return apierr.New(400, "bad_name", "아이디는 영문, 숫자, -, _ 로 3~30자여야 합니다.")
	}
	if !a.operatorName(body.Name, true) {
		return apierr.New(400, "not_operator_name", "%s은(는) ADMIN_NAMES에 없습니다. 운영자의 이름을 ADMIN_NAMES에 글자 그대로 넣고 서버를 다시 띄우세요 (대소문자를 가립니다).", body.Name)
	}
	if len(body.Password) < 8 || len(body.Password) > 200 {
		return apierr.New(400, "bad_password", "비밀번호는 8자 이상이어야 합니다.")
	}
	existing, err := a.store.AccountByName(body.Name)
	if err != nil {
		return err
	}
	hash := secrets.HashPassword(body.Password)
	if existing == nil {
		account := control.Account{ID: secrets.ID(8), Name: body.Name, PwHash: hash, CreatedAt: a.opt.Now().UnixMilli(), Operator: true}
		if err := a.store.CreateAccount(account); err != nil {
			return err
		}
		log.Printf("운영자 계정 %s을(를) 만들었습니다", account.Name)
		writeJSON(q.w, 201, map[string]any{"name": account.Name, "created": true})
		return nil
	}
	if !existing.Operator {
		return apierr.New(409, "exists", "%s은(는) 고객 계정이 이미 쓰는 아이디입니다 (대소문자만 달라도 같은 아이디입니다). 운영자의 이름을 다른 것으로 정하세요.", existing.Name)
	}
	// 이미 있는 운영자 계정: 비밀번호를 다시 정한다 (잊었을 때의 길이다). 이름의 대소문자도 지금 준 것으로 맞춘다.
	if _, err := a.store.ChangeAccount(existing.ID, func(t *control.Account) { t.Name, t.PwHash = body.Name, hash }); err != nil {
		return err
	}
	if err := a.store.DeleteSessions(existing.ID); err != nil {
		return err
	}
	log.Printf("운영자 계정 %s의 비밀번호를 다시 정했습니다", body.Name)
	writeJSON(q.w, 200, map[string]any{"name": body.Name, "created": false})
	return nil
}

// adminStatus는 서비스 전체의 상태를 돌려준다: 이 노드, 노드들, 전용 MariaDB, 직접 접속, 쓰는 양.
func (a *App) adminStatus(q *request) error {
	ctx := q.r.Context()
	accounts, err := a.store.ListAccounts()
	if err != nil {
		return err
	}
	dbs, err := a.store.AllDatabases()
	if err != nil {
		return err
	}
	members, err := a.node.Members(ctx)
	if err != nil {
		return control.ErrUnavailable
	}
	now := a.opt.Now()
	today := now.UTC().Format("2006-01-02")
	var customers, operators, suspendedN int
	var stored, requestsToday, requests30 int64
	for _, t := range accounts {
		if t.Operator {
			operators++
			continue
		}
		customers++
		if t.Suspended {
			suspendedN++
		}
		if b, err := a.store.StorageBytes(t.ID); err == nil {
			stored += b
		}
		if days, err := a.store.ListUsage(t.ID, 30); err == nil {
			for _, d := range days {
				requests30 += d.Requests
				if d.Day == today {
					requestsToday += d.Requests
				}
			}
		}
	}
	byEngine := map[string]int{}
	for i := range dbs {
		byEngine[database.EngineOf(&dbs[i])]++
	}

	maria := map[string]any{"used": false}
	if m := a.dbs.Maria(); m != nil {
		maria = map[string]any{"used": true, "managed": m.Managed()}
		if m.Managed() {
			maria["primary"] = m.Primary()
			maria["process_alive"] = a.maria != nil && a.maria.Alive()
			var copies []replica.CopyStatus
			if m.Primary() == a.node.Name() {
				maria["position"], copies = m.Copies(ctx)
				maria["copies"] = copies
			}
			maria["healthy"] = m.ReplicationOK(ctx, copies)
		}
	}
	relay := map[string]any{"on": false}
	if a.relay != nil {
		relay = map[string]any{"on": true, "addr": a.relay.Addr().String(), "connections": a.relay.Conns(), "max": relayMax, "tls": a.opt.MariaTLSCert != ""}
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	host := map[string]any{"go_memory_bytes": int64(mem.Sys), "goroutines": runtime.NumGoroutine()}
	if total, free, ok := diskSpace(a.opt.DataDir); ok {
		host["disk_total_bytes"], host["disk_free_bytes"] = total, free
	}
	if total, avail, ok := memInfo(); ok {
		host["memory_total_bytes"], host["memory_available_bytes"] = total, avail
	}
	writeJSON(q.w, 200, map[string]any{
		"service": map[string]any{
			"version": version.String(), "node": a.node.Name(), "started_at": a.started.UnixMilli(), "now": now.UnixMilli(),
			"pair": a.opt.PairRole, "engines": a.dbs.Engines(), "signup_open": a.opt.InviteCode != "",
		},
		"counts": map[string]any{
			"accounts": customers, "suspended": suspendedN, "operators": operators,
			"databases": len(dbs), "databases_by_engine": byEngine, "storage_bytes": stored,
			"requests_today": requestsToday, "requests_30d": requests30,
		},
		"nodes": members, "mariadb": maria, "relay": relay, "host": host,
	})
	return nil
}

// adminDatabases는 모든 고객의 데이터베이스를 돌려준다. 안의 내용은 보지 않는다.
// 크기는 이 노드가 아는 만큼만 넣는다 (다른 노드에만 있는 SQLite 엔진의 DB는 0이다).
func (a *App) adminDatabases(q *request) error {
	accounts, err := a.store.ListAccounts()
	if err != nil {
		return err
	}
	out := []map[string]any{}
	for _, t := range accounts {
		list, err := a.dbs.List(t.ID)
		if err != nil {
			return err
		}
		limit := a.limitsFor(&t).DatabaseBytes
		for _, d := range list {
			out = append(out, map[string]any{
				"id": d.ID, "name": d.Name, "account": t.Name, "account_id": t.ID, "engine": d.Engine, "node": d.Node,
				"created_at": d.CreatedAt, "bytes": d.Bytes, "limit_bytes": limit, "direct_login": d.Login != "",
			})
		}
	}
	writeJSON(q.w, 200, map[string]any{"databases": out, "node": a.node.Name()})
	return nil
}

// diskSpace는 dir이 있는 저장 장치의 전체 크기와 남은 크기다.
func diskSpace(dir string) (total, free int64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, false
	}
	return int64(st.Blocks) * int64(st.Bsize), int64(st.Bavail) * int64(st.Bsize), true
}

// memInfo는 기기의 전체 메모리와 쓸 수 있는 메모리다 (Linux와 Android에서만 안다).
func memInfo() (total, available int64, ok bool) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		var kb int64
		for _, c := range fields[1] {
			if c < '0' || c > '9' {
				kb = -1
				break
			}
			kb = kb*10 + int64(c-'0')
		}
		switch fields[0] {
		case "MemTotal:":
			total = kb * 1024
		case "MemAvailable:":
			available = kb * 1024
		}
	}
	return total, available, total > 0 && available > 0
}
