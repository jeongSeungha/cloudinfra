package server

import (
	"crypto/subtle"
	"errors"
	"regexp"
	"time"

	"github.com/jeongSeungha/cloudinfra/internal/apierr"
	"github.com/jeongSeungha/cloudinfra/internal/control"
	"github.com/jeongSeungha/cloudinfra/internal/secrets"
)

var accountNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{2,29}$`)

func (a *App) signup(q *request) error {
	var body struct{ Name, Password, Invite string }
	if err := a.readJSON(q, &body); err != nil {
		return err
	}
	if ok, _ := a.signups.allow(a.clientIP(q.r)); !ok {
		return apierr.New(429, "rate_limited", "가입 시도가 너무 많습니다. 잠시 후 다시 시도하세요.")
	}
	// 초대 코드가 설정되지 않은 서버는 가입을 받지 않는다
	if a.opt.InviteCode == "" || subtle.ConstantTimeCompare([]byte(body.Invite), []byte(a.opt.InviteCode)) != 1 {
		return apierr.New(403, "invite_required", "초대 코드가 필요합니다.")
	}
	if !accountNameRe.MatchString(body.Name) {
		return apierr.New(400, "bad_name", "아이디는 영문, 숫자, -, _ 로 3~30자여야 합니다.")
	}
	if len(body.Password) < 8 || len(body.Password) > 200 {
		return apierr.New(400, "bad_password", "비밀번호는 8자 이상이어야 합니다.")
	}
	if existing, err := a.store.AccountByName(body.Name); err != nil {
		return err
	} else if existing != nil {
		return apierr.New(409, "exists", "이미 쓰는 아이디입니다.")
	}
	// 운영자의 이름으로는 가입할 수 없다 (대소문자만 다른 것도). 운영자 계정은 가입이 아니라
	// 서버가 도는 기기에서 `cloudinfra operator`로 만든다.
	if a.operatorName(body.Name, false) {
		return apierr.New(409, "exists", "이미 쓰는 아이디입니다.")
	}
	account := control.Account{ID: secrets.ID(8), Name: body.Name, PwHash: secrets.HashPassword(body.Password), CreatedAt: a.opt.Now().UnixMilli()}
	if err := a.store.CreateAccount(account); err != nil {
		if errors.Is(err, control.ErrExists) { // 다른 노드에서 같은 아이디가 먼저 만들어졌다
			return apierr.New(409, "exists", "이미 쓰는 아이디입니다.")
		}
		return err
	}
	key, err := a.issueKey(&account, "default")
	if err != nil {
		return err
	}
	writeJSON(q.w, 201, map[string]any{"name": account.Name, "key": key["key"], "key_id": key["id"]})
	return nil
}

// sessionTTL은 웹 화면의 로그인이 유지되는 시간이다.
const sessionTTL = 12 * time.Hour

// checkLogin은 아이디와 비밀번호를 확인한다. 실패 횟수는 IP별로 센다.
func (a *App) checkLogin(q *request, name, password string) (*control.Account, error) {
	account, err := a.store.AccountByName(name)
	if err != nil {
		return nil, err
	}
	// 운영자 계정은 이름을 글자 그대로 넣어야 한다 (대소문자를 가린다). ADMIN_NAMES에서 빠진 운영자 계정은 들어올 수 없다.
	// 어느 쪽이든 없는 계정과 똑같이 답한다.
	if account != nil && account.Operator && (account.Name != name || !a.isAdmin(account)) {
		account = nil
	}
	ok := false
	if account != nil {
		ok = secrets.CheckPassword(password, account.PwHash)
	} else {
		secrets.BurnPassword(password)
	}
	if !ok {
		a.guard.note("login_failed", a.clientIP(q.r), name)
		if allowed, _ := a.logins.allow(a.clientIP(q.r)); !allowed {
			return nil, apierr.New(429, "rate_limited", "로그인 실패가 너무 많습니다. 잠시 후 다시 시도하세요.")
		}
		return nil, apierr.New(401, "bad_credentials", "아이디 또는 비밀번호가 맞지 않습니다.")
	}
	if account.Suspended { // 비밀번호가 맞을 때만 알려 준다
		return nil, suspended()
	}
	return account, nil
}

// login은 웹 화면이 쓸 토큰을 준다. API 키와 같은 방식으로 쓰지만 12시간 뒤에 저절로 없어지고,
// 키 목록과 키 개수 한도에 들어가지 않는다.
func (a *App) login(q *request) error {
	var body struct{ Name, Password string }
	if err := a.readJSON(q, &body); err != nil {
		return err
	}
	account, err := a.checkLogin(q, body.Name, body.Password)
	if err != nil {
		return err
	}
	now := a.opt.Now()
	token, expires := secrets.NewSession(), now.Add(sessionTTL).UnixMilli()
	k := control.Key{ID: secrets.ID(6), AccountID: account.ID, Label: "session", CreatedAt: now.UnixMilli(), ExpiresAt: expires}
	if err := a.store.CreateSession(k, secrets.HashKey(token), sessionTTL); err != nil {
		return err
	}
	q.account = account
	writeJSON(q.w, 201, map[string]any{"token": token, "expires_at": expires, "name": account.Name})
	return nil
}

// changePassword는 지금 비밀번호를 확인한 뒤 바꾸고, 모든 로그인 세션을 끝낸다. API 키는 그대로다.
func (a *App) changePassword(q *request) error {
	var body struct {
		Password    string `json:"password"`
		NewPassword string `json:"new_password"`
	}
	if err := a.readJSON(q, &body); err != nil {
		return err
	}
	if !secrets.CheckPassword(body.Password, q.account.PwHash) {
		if allowed, _ := a.logins.allow(a.clientIP(q.r)); !allowed {
			return apierr.New(429, "rate_limited", "로그인 실패가 너무 많습니다. 잠시 후 다시 시도하세요.")
		}
		return apierr.New(401, "bad_credentials", "지금 비밀번호가 맞지 않습니다.")
	}
	if len(body.NewPassword) < 8 || len(body.NewPassword) > 200 {
		return apierr.New(400, "bad_password", "비밀번호는 8자 이상이어야 합니다.")
	}
	if err := a.store.SetPassword(q.account.ID, secrets.HashPassword(body.NewPassword)); err != nil {
		return err
	}
	if err := a.store.DeleteSessions(q.account.ID); err != nil {
		return err
	}
	q.w.WriteHeader(204)
	return nil
}

// newKey는 비밀번호로 본인을 확인하고 키를 발급한다.
func (a *App) newKey(q *request) error {
	var body struct{ Name, Password, Label string }
	if err := a.readJSON(q, &body); err != nil {
		return err
	}
	// 새 키는 비밀번호를 아는 쪽만 만든다: 아이디와 비밀번호를 보내거나, 비밀번호로 로그인해 받은 세션으로 부른다.
	// API 키만으로는 만들 수 없다. 키 하나가 새면 그 키만 폐기하면 되도록 하기 위해서다.
	var account *control.Account
	if body.Name == "" && body.Password == "" && q.r.Header.Get("Authorization") != "" {
		if err := a.authenticate(q); err != nil {
			return err
		}
		if !q.key.Session {
			return apierr.New(401, "bad_credentials", "새 키를 만들려면 아이디와 비밀번호를 보내거나 웹 화면에서 로그인해야 합니다.")
		}
		account = q.account
	} else {
		var err error
		if account, err = a.checkLogin(q, body.Name, body.Password); err != nil {
			return err
		}
	}
	if account.Operator {
		return errOperatorOnly
	}
	key, err := a.issueKey(account, body.Label)
	if err != nil {
		return err
	}
	q.account = account
	writeJSON(q.w, 201, key)
	return nil
}

func (a *App) listKeys(q *request) error {
	keys, err := a.store.ListKeys(q.account.ID)
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{"id": k.ID, "label": k.Label, "created_at": k.CreatedAt, "last_used_at": k.LastUsedAt, "current": k.ID == q.key.ID})
	}
	writeJSON(q.w, 200, map[string]any{"keys": out})
	return nil
}

func (a *App) usage(q *request) error {
	acct, l := q.account.ID, a.limitsFor(q.account)
	dbCount, err := a.store.CountDatabases(acct)
	if err != nil {
		return err
	}
	list, err := a.databaseList(q)
	if err != nil {
		return err
	}
	var dbBytes int64
	for _, d := range list {
		if b, ok := d["bytes"].(int64); ok {
			dbBytes += b
		}
	}
	stored, err := a.objects.Bytes(acct)
	if err != nil {
		return err
	}
	days, err := a.store.ListUsage(acct, 30)
	if err != nil {
		return err
	}
	daily := make([]map[string]any, 0, len(days))
	for _, d := range days {
		daily = append(daily, map[string]any{"day": d.Day, "requests": d.Requests, "bytes_in": d.BytesIn, "bytes_out": d.BytesOut})
	}
	writeJSON(q.w, 200, map[string]any{
		"databases": map[string]any{"count": dbCount, "bytes": dbBytes, "limit_count": l.DatabasesPerAccount, "limit_bytes_each": l.DatabaseBytes},
		"storage":   map[string]any{"bytes": stored, "limit_bytes": l.StorageBytes},
		"requests":  map[string]any{"limit_per_minute": l.RequestsPerMinute},
		"daily":     daily,
	})
	return nil
}
