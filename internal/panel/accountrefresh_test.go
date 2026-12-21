package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/upstream"
)

// newRefreshTestPanel 搭一个只认 /api/web/auth/v1/refresh 的假上游，并挂好路由，
// 走 p.ServeHTTP 进真实 mux——顺带锁住「/refresh 路由已注册」。
func newRefreshTestPanel(t *testing.T, h http.HandlerFunc, persist func(*auth.Auth) error, accounts ...*auth.Auth) *Panel {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/auth/v1/refresh", h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	up.SetPersistHook(func(a *auth.Auth) error {
		if persist != nil {
			return persist(a)
		}
		return nil
	})
	pl := pool.New(pool.Config{})
	for _, a := range accounts {
		pl.Add(a)
	}
	return New(Config{Pool: pl, Upstream: up, DataDir: t.TempDir()})
}

func postRefresh(t *testing.T, p *Panel, uid string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/accounts/"+uid+"/refresh", nil)
	p.ServeHTTP(rec, req)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是 JSON: %s (%v)", rec.Body.String(), err)
	}
	return rec.Code, body
}

// 手动刷新不看临期窗口：到期还剩 20 天的健康票也必须真的打上游，并把轮换后的
// access/refresh token 写回内存、落盘、回给前端新的到期时刻。
func TestAccountRefreshTokenRotatesHealthyToken(t *testing.T) {
	newExp := time.Now().Add(30 * 24 * time.Hour).UnixMilli()
	var calls int32
	var sentRefresh atomic.Value // 上游 handler 在另一个 goroutine 里跑，用原子变量避免竞态
	var persisted auth.Data
	persistCalls := 0

	a := &auth.Auth{Data: auth.Data{
		UID: "u1", AccessToken: "old-access", RefreshToken: "old-refresh",
		ExpiresAt: time.Now().Add(20 * 24 * time.Hour).UnixMilli(),
	}}
	p := newRefreshTestPanel(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if r.Method != http.MethodPost {
			t.Errorf("上游方法 = %s，期望 POST", r.Method)
		}
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		sentRefresh.Store(in["refresh_token"])
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"code":0,"data":{"access_token":"new-access","refresh_token":"new-refresh","expires_at":%d}}`, newExp)
	}, func(a *auth.Auth) error {
		persistCalls++
		persisted = a.Snapshot()
		return nil
	}, a)
	p.cfg.Pool.Update("u1", func(st *pool.State) { st.SessionDead = 2 })

	code, body := postRefresh(t, p, "u1")
	if code != http.StatusOK {
		t.Fatalf("HTTP %d: %v", code, body)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("健康票也应立即续期一次，上游调用次数 = %d", got)
	}
	if got, _ := sentRefresh.Load().(string); got != "old-refresh" {
		t.Fatalf("上游收到的 refresh_token = %q，期望 old-refresh", got)
	}
	snap := a.Snapshot()
	if snap.AccessToken != "new-access" || snap.RefreshToken != "new-refresh" {
		t.Fatalf("新票没写回内存: access=%q refresh=%q", snap.AccessToken, snap.RefreshToken)
	}
	if persistCalls != 1 || persisted.RefreshToken != "new-refresh" {
		t.Fatalf("新票没落盘: calls=%d persisted.refresh=%q", persistCalls, persisted.RefreshToken)
	}
	if snap.ExpiresAt != newExp {
		t.Fatalf("ExpiresAt = %d，期望 %d", snap.ExpiresAt, newExp)
	}
	if snap.RefreshedAt == "" {
		t.Fatal("续期成功没有记录 refreshed_at")
	}
	if body["uid"] != "u1" {
		t.Fatalf("uid = %v", body["uid"])
	}
	if got, _ := body["expires_at"].(float64); int64(got) != newExp {
		t.Fatalf("响应 expires_at = %v，期望 %d", body["expires_at"], newExp)
	}
	if got, _ := body["refreshed_at"].(string); got == "" || got != snap.RefreshedAt {
		t.Fatalf("响应 refreshed_at = %q，期望 %q", got, snap.RefreshedAt)
	}
	if capped, _ := body["session_capped"].(bool); capped {
		t.Fatal("正常续期不应回 session_capped=true")
	}
	if st, _ := p.cfg.Pool.Get("u1"); st.SessionDead != 0 {
		t.Fatalf("续期成功后应清掉连续失效计数，得到 SessionDead=%d", st.SessionDead)
	}
}

// 没有 refresh_token（裸 token / 客户端目录导入）的号：400 明确告知，绝不打上游。
func TestAccountRefreshTokenWithoutRefreshToken(t *testing.T) {
	var calls int32
	a := &auth.Auth{Data: auth.Data{UID: "u2", AccessToken: "tok"}}
	p := newRefreshTestPanel(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
	}, nil, a)

	code, body := postRefresh(t, p, "u2")
	if code != http.StatusBadRequest {
		t.Fatalf("HTTP %d: %v，期望 400", code, body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "没有 refresh_token") {
		t.Fatalf("error = %q，期望点明没有 refresh_token", msg)
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("没有 refresh_token 仍打了上游 %d 次", got)
	}
}

// 会话已到顶（残票）：再续也只会拿到一两分钟的票，直接 400，不打上游。
func TestAccountRefreshTokenSessionCappedSkipsUpstream(t *testing.T) {
	var calls int32
	a := &auth.Auth{Data: auth.Data{
		UID: "u3", AccessToken: "tok", RefreshToken: "ref", SessionCapped: true,
	}}
	p := newRefreshTestPanel(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
	}, nil, a)

	code, body := postRefresh(t, p, "u3")
	if code != http.StatusBadRequest {
		t.Fatalf("HTTP %d: %v，期望 400", code, body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "会话已到顶") {
		t.Fatalf("error = %q，期望点明会话已到顶", msg)
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("残票账号仍打了上游 %d 次", got)
	}
}

// 续期换回一张 90 秒的残票：上游这是 200，但必须按会话到顶处理——502 + 打上
// SessionCapped，且不能落成「刷新成功」。
func TestAccountRefreshTokenCappedResponse(t *testing.T) {
	soon := time.Now().Add(90 * time.Second).UnixMilli()
	a := &auth.Auth{Data: auth.Data{UID: "u4", AccessToken: "old", RefreshToken: "ref"}}
	p := newRefreshTestPanel(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"code":0,"data":{"access_token":"cap-token","refresh_token":"cap-refresh","expires_at":%d}}`, soon)
	}, nil, a)

	code, body := postRefresh(t, p, "u4")
	if code != http.StatusBadGateway {
		t.Fatalf("HTTP %d: %v，期望 502", code, body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "会话已到上限") {
		t.Fatalf("error = %q，期望点明会话已到上限", msg)
	}
	if !a.Snapshot().SessionCapped {
		t.Fatal("续出 90 秒的票必须给账号打上 SessionCapped")
	}
}

// 上游拒绝续期（401）：面板回 502 而不是 401——前端把 401 当「面板密钥失效」
// 弹登录框，不能拿上游的登录态失效去触发面板重新登录。
func TestAccountRefreshTokenUpstreamRejectedIsNot401(t *testing.T) {
	a := &auth.Auth{Data: auth.Data{UID: "u5", AccessToken: "old", RefreshToken: "ref"}}
	p := newRefreshTestPanel(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"code":401,"message":"refresh token expired"}`)
	}, nil, a)
	p.cfg.Pool.Update("u5", func(st *pool.State) { st.SessionDead = 2 })

	code, body := postRefresh(t, p, "u5")
	if code != http.StatusBadGateway {
		t.Fatalf("HTTP %d: %v，期望 502（不能透成 401）", code, body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "续期被上游拒绝") {
		t.Fatalf("error = %q，期望点明续期被上游拒绝", msg)
	}
	snap := a.Snapshot()
	if snap.AccessToken != "old" || snap.RefreshToken != "ref" {
		t.Fatalf("续期失败不应覆盖旧凭证: access=%q refresh=%q", snap.AccessToken, snap.RefreshToken)
	}
	if st, _ := p.cfg.Pool.Get("u5"); st.SessionDead != 2 {
		t.Fatalf("续期失败不应改动连续失效计数，得到 SessionDead=%d", st.SessionDead)
	}
}

// 未知 uid：404，不打上游。
func TestAccountRefreshTokenUnknownUID(t *testing.T) {
	var calls int32
	p := newRefreshTestPanel(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
	}, nil)

	code, body := postRefresh(t, p, "no-such-uid")
	if code != http.StatusNotFound {
		t.Fatalf("HTTP %d: %v，期望 404", code, body)
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("未知账号仍打了上游 %d 次", got)
	}
}
