package panel

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/pool"
)

// panelIAMJWT 造一张 iss 以 /iam 结尾的假 IAM 票（不需要合法签名）。
func panelIAMJWT(t *testing.T) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"iss": "https://xiaohuanxiong.com/iam",
		"sub": "pu-01a25b4d",
		"exp": time.Now().Add(20 * 24 * time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return "eyJhbGciOiJIUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

// 同串占位串（refresh_token 字段就是 access 同串——旧版占位与 2026-12-21 实测的
// 浏览器授权换票都是这种）点手动刷新：面板必须直接 400 并说明没有独立续期凭证，
// 不打上游、不清 SessionDead、不落盘。
func TestAccountRefreshTokenIAMRejectedWithoutUpstreamCall(t *testing.T) {
	iam := panelIAMJWT(t)
	var calls int32
	var persistCalls int
	a := &auth.Auth{Data: auth.Data{
		UID: "u-iam", AccessToken: iam, RefreshToken: iam,
		ExpiresAt: time.Now().Add(20 * 24 * time.Hour).UnixMilli(),
	}}
	p := newRefreshTestPanel(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
	}, func(*auth.Auth) error { persistCalls++; return nil }, a)
	p.cfg.Pool.Update("u-iam", func(st *pool.State) { st.SessionDead = 2 })

	code, body := postRefresh(t, p, "u-iam")
	if code != http.StatusBadRequest {
		t.Fatalf("HTTP %d: %v，期望 400", code, body)
	}
	msg, _ := body["error"].(string)
	if !strings.Contains(msg, "不是独立续期凭证") || !strings.Contains(msg, "到期需重新登录") {
		t.Fatalf("error = %q，期望点明不是独立续期凭证且到期需重新登录", msg)
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("IAM 票仍打了上游 %d 次 /refresh", got)
	}
	if snap := a.Snapshot(); snap.AccessToken != iam || snap.RefreshToken != iam || snap.RefreshedAt != "" {
		t.Fatalf("IAM 票刷新被拒后凭证不应变化: access=%q refresh=%q refreshed_at=%q", snap.AccessToken, snap.RefreshToken, snap.RefreshedAt)
	}
	if persistCalls != 0 {
		t.Fatalf("被拒的刷新不应落盘，persistCalls=%d", persistCalls)
	}
	if st, _ := p.cfg.Pool.Get("u-iam"); st.SessionDead != 2 {
		t.Fatalf("被拒的刷新不应改动连续失效计数，SessionDead=%d", st.SessionDead)
	}
}

// 账号视图的 has_refresh 对 IAM 占位串必须是 false：界面据此显示「不可续期」。
func TestAccountScanHasRefreshFalseForIAMPlaceholder(t *testing.T) {
	iam := panelIAMJWT(t)
	a := &auth.Auth{Data: auth.Data{UID: "u-iam", AccessToken: iam, RefreshToken: iam}}
	if a.CanRefresh() {
		t.Fatal("IAM 占位串的 CanRefresh() 应为 false")
	}
}

// 浏览器授权换票下发的独立 refresh_token：access 虽仍是 IAM 票，手动刷新必须真的
// 打上游换票、写回新 access/refresh、落盘并清除连续失效计数。
func TestAccountRefreshTokenIAMAccessWithIndependentRefreshWorks(t *testing.T) {
	iam := panelIAMJWT(t)
	newExp := time.Now().Add(30 * 24 * time.Hour).UnixMilli()
	var calls int32
	var sent atomic.Value
	var persistCalls int
	var persisted auth.Data
	a := &auth.Auth{Data: auth.Data{
		UID: "u-iam-browser", AccessToken: iam, RefreshToken: "browser-refresh",
		ExpiresAt: time.Now().Add(20 * 24 * time.Hour).UnixMilli(),
	}}
	p := newRefreshTestPanel(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		sent.Store(in["refresh_token"])
		fmt.Fprintf(w, `{"code":0,"data":{"access_token":"new-access","refresh_token":"new-refresh","expires_at":%d}}`, newExp)
	}, func(a *auth.Auth) error {
		persistCalls++
		persisted = a.Snapshot()
		return nil
	}, a)
	p.cfg.Pool.Update("u-iam-browser", func(st *pool.State) { st.SessionDead = 2 })

	code, body := postRefresh(t, p, "u-iam-browser")
	if code != http.StatusOK {
		t.Fatalf("HTTP %d: %v，期望 200", code, body)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("上游调用次数 = %d，期望 1", got)
	}
	if got, _ := sent.Load().(string); got != "browser-refresh" {
		t.Fatalf("上游收到的 refresh_token = %q，期望 browser-refresh", got)
	}
	snap := a.Snapshot()
	if snap.AccessToken != "new-access" || snap.RefreshToken != "new-refresh" {
		t.Fatalf("新票没写回内存: access=%q refresh=%q", snap.AccessToken, snap.RefreshToken)
	}
	if snap.ExpiresAt != newExp || snap.RefreshedAt == "" {
		t.Fatalf("到期/续期时刻没更新: expires_at=%d refreshed_at=%q", snap.ExpiresAt, snap.RefreshedAt)
	}
	if persistCalls != 1 || persisted.RefreshToken != "new-refresh" {
		t.Fatalf("新票没落盘: calls=%d persisted.refresh=%q", persistCalls, persisted.RefreshToken)
	}
	if st, _ := p.cfg.Pool.Get("u-iam-browser"); st.SessionDead != 0 {
		t.Fatalf("续期成功后应清掉连续失效计数，得到 SessionDead=%d", st.SessionDead)
	}
}
