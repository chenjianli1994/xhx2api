package panel

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/upstream"
)

// newPasswordRefreshPanel 搭一个真实 HTTP 假上游（catch-all handler），走
// p.ServeHTTP → accountRefreshToken → upstream.LoginWithPassword 全链路。
func newPasswordRefreshPanel(t *testing.T, h http.HandlerFunc, accounts ...*auth.Auth) *Panel {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL, srv.URL)
	pl := pool.New(pool.Config{})
	for _, a := range accounts {
		pl.Add(a)
	}
	dir := t.TempDir()
	return New(Config{Pool: pl, Upstream: up, DataDir: dir, AuthDir: filepath.Join(dir, "auths")})
}

func passwordRefreshFakeJWT(t *testing.T, expSec int64) string {
	t.Helper()
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"sub":"pu-old","exp":%d}`, expSec)))
	return "eyJhbGciOiJIUzI1NiJ9." + payload + ".sig"
}

// 账号密码登录的号点「续期凭证」：用保存的账号密码重新登录一次换新票（不打
// /refresh），清掉会话到顶、旧 refresh_token 与连续失效计数，新票与密码一起
// 落盘；响应标明 method=password 供前端提示。
func TestAccountRefreshViaPasswordRelogin(t *testing.T) {
	newExpSec := time.Now().Add(30 * 24 * time.Hour).Unix()
	newExpMs := newExpSec * 1000
	jwt := passwordRefreshFakeJWT(t, newExpSec)

	var mu sync.Mutex
	var paths []string
	var sent map[string]string
	handler := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/iam/v1/auth/login/password/phone":
			raw, _ := io.ReadAll(r.Body)
			var body map[string]string
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			sent = body
			mu.Unlock()
			fmt.Fprintf(w, `{"code":"OK","message":"success","data":{"access_token":%q}}`, jwt)
		case "/api/web/auth/v1/iam/confirm":
			fmt.Fprint(w, `{"code":0,"message":"success"}`)
		case "/api/web/auth/v1/user_info":
			fmt.Fprint(w, `{"code":0,"message":"success","data":{"id":"u1","name":"NewNick","phone":"13800000000"}}`)
		case "/api/web/auth/v1/refresh":
			t.Errorf("账号密码账号不该走 /refresh：%s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		default:
			fmt.Fprint(w, `{"code":0,"message":"success","data":{}}`)
		}
	}
	a := &auth.Auth{Data: auth.Data{
		UID: "u1", AccessToken: "old-token", RefreshToken: "stale-refresh",
		ExpiresAt: time.Now().Add(-time.Hour).UnixMilli(), SessionCapped: true,
		Phone: "13800000000", NationCode: "86", Password: "old-password",
		Credit: 120, Note: "备注", CheckedIn: "2026-12-20", Nickname: "OldNick",
	}}
	p := newPasswordRefreshPanel(t, handler, a)
	p.cfg.Pool.Update("u1", func(st *pool.State) { st.SessionDead = 2 })

	code, body := postRefresh(t, p, "u1")
	if code != http.StatusOK {
		t.Fatalf("HTTP %d: %v", code, body)
	}
	if body["method"] != "password" {
		t.Fatalf("method = %v，期望 password", body["method"])
	}
	if got, _ := body["expires_at"].(float64); int64(got) != newExpMs {
		t.Fatalf("响应 expires_at = %v，期望 %d", body["expires_at"], newExpMs)
	}
	if got, _ := body["refreshed_at"].(string); got == "" {
		t.Fatal("响应缺少 refreshed_at")
	}
	if capped, _ := body["session_capped"].(bool); capped {
		t.Fatal("密码重新登录后不应再是会话到顶")
	}

	mu.Lock()
	gotPaths := append([]string(nil), paths...)
	gotSent := map[string]string{}
	for k, v := range sent {
		gotSent[k] = v
	}
	mu.Unlock()
	if gotSent["nation_code"] != "86" {
		t.Fatalf("重登发送的 nation_code = %q，期望 86", gotSent["nation_code"])
	}
	if gotSent["phone"] == "" || gotSent["phone"] == "13800000000" {
		t.Fatalf("手机号应加密提交，实际 %q", gotSent["phone"])
	}
	if gotSent["password"] == "" || gotSent["password"] == "old-password" {
		t.Fatalf("密码应加密提交且不回显明文，实际 %q", gotSent["password"])
	}
	for _, path := range gotPaths {
		if path == "/api/web/auth/v1/refresh" {
			t.Fatal("账号密码账号应走重登而不是 /refresh")
		}
	}

	snap := a.Snapshot()
	if snap.AccessToken != jwt || snap.ExpiresAt != newExpMs {
		t.Fatalf("新票未写回内存: access=%q exp=%d", snap.AccessToken, snap.ExpiresAt)
	}
	if snap.RefreshToken != "" {
		t.Fatalf("旧 refresh_token 不应被新票继承，实际 %q", snap.RefreshToken)
	}
	if snap.SessionCapped {
		t.Fatal("成功重新登录后应清掉 SessionCapped")
	}
	if snap.Password != "old-password" || snap.NationCode != "86" || snap.Phone != "13800000000" {
		t.Fatalf("续期后保存的登录凭据丢失: pwd=%q nation=%q phone=%q", snap.Password, snap.NationCode, snap.Phone)
	}
	if snap.Credit != 120 || snap.Note != "备注" || snap.CheckedIn != "2026-12-20" {
		t.Fatalf("续期不应抹掉快照/备注: credit=%d note=%q checked=%q", snap.Credit, snap.Note, snap.CheckedIn)
	}
	if snap.RefreshedAt == "" {
		t.Fatal("续期成功应记录 refreshed_at")
	}
	if st, _ := p.cfg.Pool.Get("u1"); st.SessionDead != 0 {
		t.Fatalf("续期成功应清连续失效计数，实际 %d", st.SessionDead)
	}

	// 落盘后再从磁盘读回：新票、新有效期与保存的密码都要在。
	loaded, err := auth.LoadDir(p.cfg.AuthDir)
	if err != nil || len(loaded) != 1 {
		t.Fatalf("落盘读取失败: n=%d err=%v", len(loaded), err)
	}
	disk := loaded[0].Snapshot()
	if disk.AccessToken != jwt || disk.ExpiresAt != newExpMs || disk.Password != "old-password" || disk.NationCode != "86" {
		t.Fatalf("磁盘账号未更新: access=%q exp=%d pwd=%q nation=%q", disk.AccessToken, disk.ExpiresAt, disk.Password, disk.NationCode)
	}
}

// 保存的密码已错（上游拒绝）：400 告知去重新登录更新密码，旧凭证/计数不动。
func TestAccountRefreshViaPasswordRejected(t *testing.T) {
	var hits int
	handler := func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"code":"COMMON_INVALID_ARGUMENT","message":"password incorrect"}`)
	}
	a := &auth.Auth{Data: auth.Data{
		UID: "u2", AccessToken: "old-token", Phone: "13800000000", NationCode: "86", Password: "wrong",
		Credit: 9, Note: "留存",
	}}
	p := newPasswordRefreshPanel(t, handler, a)
	p.cfg.Pool.Update("u2", func(st *pool.State) { st.SessionDead = 2 })

	code, body := postRefresh(t, p, "u2")
	if code != http.StatusBadRequest {
		t.Fatalf("HTTP %d: %v，期望 400", code, body)
	}
	msg, _ := body["error"].(string)
	if !strings.Contains(msg, "重新登录失败") || !strings.Contains(msg, "密码可能已更改") {
		t.Fatalf("error = %q，期望提示密码可能已更改并重新登录更新", msg)
	}
	if hits != 1 {
		t.Fatalf("应只尝试一次密码登录，实际 %d 次", hits)
	}
	snap := a.Snapshot()
	if snap.AccessToken != "old-token" || snap.Password != "wrong" || snap.Credit != 9 || snap.Note != "留存" {
		t.Fatalf("失败不应改动旧账号: access=%q pwd=%q credit=%d note=%q", snap.AccessToken, snap.Password, snap.Credit, snap.Note)
	}
	if st, _ := p.cfg.Pool.Get("u2"); st.SessionDead != 2 {
		t.Fatalf("失败不应改动连续失效计数，实际 %d", st.SessionDead)
	}
}

// 保存了密码但缺手机号：本地直接 400，不打上游。
func TestAccountRefreshViaPasswordMissingPhone(t *testing.T) {
	var hits int
	handler := func(w http.ResponseWriter, r *http.Request) { hits++ }
	a := &auth.Auth{Data: auth.Data{UID: "u3", AccessToken: "tok", Password: "pw", Phone: ""}}
	p := newPasswordRefreshPanel(t, handler, a)

	code, body := postRefresh(t, p, "u3")
	if code != http.StatusBadRequest {
		t.Fatalf("HTTP %d: %v，期望 400", code, body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "缺少手机号") {
		t.Fatalf("error = %q，期望说明缺少手机号", msg)
	}
	if hits != 0 {
		t.Fatalf("缺手机号不应请求上游，实际 %d 次", hits)
	}
}

// 覆盖导入 / 重新登录拿到的新凭证没有密码时，不能丢掉已保存密码；新密码则覆盖。
func TestMergeExistingPreservesPasswordCredential(t *testing.T) {
	existing := &auth.Auth{Data: auth.Data{
		UID: "u4", AccessToken: "old", Password: "saved-pw", NationCode: "86", Phone: "13800000000", Note: "备注",
	}}
	incoming := &auth.Auth{Data: auth.Data{UID: "u4", AccessToken: "new"}}
	mergeExisting(incoming, existing)
	if incoming.Password != "saved-pw" || incoming.NationCode != "86" {
		t.Fatalf("覆盖导入丢了保存的密码凭据: pwd=%q nation=%q", incoming.Password, incoming.NationCode)
	}
	if incoming.Note != "备注" {
		t.Fatalf("覆盖导入丢了备注: %q", incoming.Note)
	}

	relogin := &auth.Auth{Data: auth.Data{UID: "u4", AccessToken: "newer", Password: "new-pw"}}
	mergeExisting(relogin, existing)
	if relogin.Password != "new-pw" {
		t.Fatalf("新登录带来的密码应覆盖旧值，实际 %q", relogin.Password)
	}
}

// 账号密码登录成功就把密码/区号/手机号保存在本机账号文件，响应只回
// has_password 布尔值（不回密码），之后该账号才能走「续期凭证」重登。
func TestPasswordLoginSavesCredentialForRenewal(t *testing.T) {
	newExpSec := time.Now().Add(30 * 24 * time.Hour).Unix()
	jwt := passwordRefreshFakeJWT(t, newExpSec)
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/iam/v1/auth/login/password/phone":
			fmt.Fprintf(w, `{"code":"OK","message":"success","data":{"access_token":%q}}`, jwt)
		case "/api/web/auth/v1/iam/confirm":
			fmt.Fprint(w, `{"code":0,"message":"success"}`)
		case "/api/web/auth/v1/user_info":
			fmt.Fprint(w, `{"code":0,"message":"success","data":{"id":"u1","name":"NewNick","phone":"13800000000"}}`)
		default:
			fmt.Fprint(w, `{"code":0,"message":"success","data":{}}`)
		}
	}
	p := newPasswordRefreshPanel(t, handler)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/login/password",
		strings.NewReader(`{"phone":"13800000000","nation_code":"86","password":"pw-1"}`))
	req.Header.Set("Content-Type", "application/json")
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "pw-1") {
		t.Fatalf("登录响应回显了密码: %s", rec.Body.String())
	}
	var body struct {
		OK      bool `json:"ok"`
		Account struct {
			UID         string `json:"uid"`
			HasPassword bool   `json:"has_password"`
		} `json:"account"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if !body.OK || body.Account.UID != "u1" || !body.Account.HasPassword {
		t.Fatalf("登录响应异常: %s", rec.Body.String())
	}
	a := p.cfg.Pool.AuthByUID("u1")
	if a == nil {
		t.Fatal("登录成功后账号未入池")
	}
	snap := a.Snapshot()
	if snap.Password != "pw-1" || snap.NationCode != "86" || snap.Phone != "13800000000" {
		t.Fatalf("账号密码登录凭据未保存: pwd=%q nation=%q phone=%q", snap.Password, snap.NationCode, snap.Phone)
	}
	loaded, err := auth.LoadDir(p.cfg.AuthDir)
	if err != nil || len(loaded) != 1 {
		t.Fatalf("落盘读取失败: n=%d err=%v", len(loaded), err)
	}
	if disk := loaded[0].Snapshot(); disk.Password != "pw-1" || disk.NationCode != "86" {
		t.Fatalf("磁盘账号未保存密码凭据: pwd=%q nation=%q", disk.Password, disk.NationCode)
	}
}

// overview 的账号行只下发 has_password 布尔值，绝对不漏出密码/国家码原文。
func TestAccountViewShowsHasPasswordButNeverLeaksSecret(t *testing.T) {
	dir := t.TempDir()
	pl := pool.New(pool.Config{})
	pl.Add(&auth.Auth{Data: auth.Data{
		UID: "u5", AccessToken: "tok", Phone: "13800000000", NationCode: "86",
		Password: "super-secret-pw", RefreshToken: "rt",
	}})
	pl.Add(&auth.Auth{Data: auth.Data{UID: "u6", AccessToken: "tok2"}})
	p := New(Config{Pool: pl, DataDir: dir, AuthDir: filepath.Join(dir, "auths")})
	views := p.accountViews(pl.List())
	if len(views) != 2 {
		t.Fatalf("账号数 = %d", len(views))
	}
	byUID := map[string]accountView{}
	for _, v := range views {
		byUID[v.UID] = v
	}
	if !byUID["u5"].HasPassword {
		t.Fatal("保存了账号密码的号 has_password 应为 true")
	}
	if byUID["u6"].HasPassword {
		t.Fatal("没有保存密码的号 has_password 应为 false")
	}
	raw, err := json.Marshal(views)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	for _, secret := range []string{"super-secret-pw", `"password"`, `"nation_code"`} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("overview JSON 不应包含 %s: %s", secret, raw)
		}
	}
	if !strings.Contains(string(raw), `"has_password":true`) {
		t.Fatalf("overview JSON 缺 has_password=true: %s", raw)
	}
}
