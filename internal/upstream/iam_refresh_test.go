package upstream

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

// testJWTWithIss 造一个 payload 带 iss/exp 的假 JWT（不需要合法签名）。
func testJWTWithIss(t *testing.T, iss string, exp time.Time) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"iss": iss, "sub": "pu-1", "exp": exp.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return "eyJhbGciOiJIUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

// 旧版把 IAM access 抄进 refresh_token 字段当占位（两串相同）：手动刷新必须 400
// 明确告知，不打上游、不改票、不记「最后续期」——否则 200 原样返回会被界面记成一次成功续期。
func TestRefreshPlaceholderTokenRejectedWithoutUpstreamCall(t *testing.T) {
	var calls int32
	c, _ := fakeUpstream(t, map[string]http.HandlerFunc{
		"/auth/refresh": func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&calls, 1)
			fmt.Fprint(w, `{"code":0,"data":{"access_token":"should-not-happen"}}`)
		},
	})
	iam := testJWTWithIss(t, "https://xiaohuanxiong.com/iam", time.Now().Add(20*24*time.Hour))
	a := &auth.Auth{Data: auth.Data{UID: "u", AccessToken: iam, RefreshToken: iam}}

	err := c.RefreshToken(context.Background(), a)
	if err == nil {
		t.Fatal("占位串刷新应当报错，实际成功")
	}
	var ue *Error
	if !errors.As(err, &ue) || ue.Kind != ErrClient || ue.Status != http.StatusBadRequest {
		t.Fatalf("错误分类 = %v，期望 ErrClient/400", err)
	}
	if !strings.Contains(ue.Msg, "没有独立的 refresh_token") || !strings.Contains(ue.Msg, "到期需重新登录") {
		t.Fatalf("错误文案 = %q，期望点明没有独立 refresh_token 且到期需重新登录", ue.Msg)
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("占位串仍打了上游 %d 次 /refresh", got)
	}
	snap := a.Snapshot()
	if snap.AccessToken != iam || snap.RefreshToken != iam {
		t.Fatal("被拒的刷新不应改写凭证")
	}
	if snap.RefreshedAt != "" {
		t.Fatalf("被拒的刷新不应记录 RefreshedAt，得到 %q", snap.RefreshedAt)
	}
}

// 临期窗口内的不可续期号（IAM 占位串 / 没有 refresh_token）直接跳过：不报错、不打上游。
func TestRefreshTokenIfNeededSkipsNonRefreshable(t *testing.T) {
	var calls int32
	c, _ := fakeUpstream(t, map[string]http.HandlerFunc{
		"/auth/refresh": func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&calls, 1)
		},
	})
	soon := time.Now().Add(time.Minute)
	iam := testJWTWithIss(t, "https://xiaohuanxiong.com/iam", soon)
	cases := []struct {
		name string
		data auth.Data
	}{
		{"IAM 占位串", auth.Data{UID: "u-iam", AccessToken: iam, RefreshToken: iam, ExpiresAt: soon.UnixMilli()}},
		{"无 refresh_token 的不透明票", auth.Data{UID: "u-bare", AccessToken: "opaque", ExpiresAt: soon.UnixMilli()}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := &auth.Auth{Data: tc.data}
			if !a.NeedsRefresh(time.Hour) {
				t.Fatal("测试前提不成立：票应在临期窗口内")
			}
			refreshed, err := c.RefreshTokenIfNeeded(context.Background(), a, time.Hour)
			if err != nil {
				t.Fatalf("不可续期号不应报错，得到 %v", err)
			}
			if refreshed {
				t.Fatal("不可续期号不应报告已续期")
			}
			if a.Snapshot().SessionCapped {
				t.Fatal("不可续期号不应被打上会话到顶标记")
			}
		})
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("不可续期号仍打了上游 %d 次 /refresh", got)
	}
}

// 浏览器授权换票下发的独立 refresh_token（与 access_token 不同）：即使 access 是 IAM 票，
// 也能走 /refresh 换出新票并写回、记录续期时刻。旧实现按 iss 判断 IAM 一律拦截，把这条路堵死了。
func TestRefreshIAMAccessWithIndependentRefreshWorks(t *testing.T) {
	newExp := time.Now().Add(30 * 24 * time.Hour)
	var calls int32
	var gotRefresh string
	c, _ := fakeUpstream(t, map[string]http.HandlerFunc{
		"/auth/refresh": func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&calls, 1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotRefresh, _ = body["refresh_token"].(string)
			fmt.Fprintf(w, `{"code":0,"data":{"access_token":"new-iam-access","refresh_token":"new-refresh","expires_at":%d}}`, newExp.UnixMilli())
		},
	})
	oldExp := time.Now().Add(20 * 24 * time.Hour)
	iam := testJWTWithIss(t, "https://xiaohuanxiong.com/iam", oldExp)
	a := &auth.Auth{Data: auth.Data{UID: "u-browser", AccessToken: iam, RefreshToken: "browser-refresh", ExpiresAt: oldExp.UnixMilli()}}
	if !a.CanRefresh() {
		t.Fatal("带独立 refresh_token 的 IAM 票应可续期")
	}
	refreshed, err := c.RefreshTokenIfNeeded(context.Background(), a, 30*24*time.Hour)
	if err != nil {
		t.Fatalf("带独立 refresh_token 续期报错: %v", err)
	}
	if !refreshed {
		t.Fatal("应报告已续期")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("应打上游 1 次 /refresh，实际 %d", got)
	}
	if gotRefresh != "browser-refresh" {
		t.Fatalf("上游收到的 refresh_token = %q，期望 browser-refresh", gotRefresh)
	}
	snap := a.Snapshot()
	if snap.AccessToken != "new-iam-access" || snap.RefreshToken != "new-refresh" {
		t.Fatalf("新票没写回: access=%q refresh=%q", snap.AccessToken, snap.RefreshToken)
	}
	if snap.ExpiresAt != newExp.UnixMilli() {
		t.Fatalf("ExpiresAt = %d，期望 %d", snap.ExpiresAt, newExp.UnixMilli())
	}
	if snap.RefreshedAt == "" {
		t.Fatal("续期成功应记录 RefreshedAt")
	}
	if snap.SessionCapped {
		t.Fatal("有效新票不应被标成会话到顶")
	}
}

// 上游把原凭证原样退回（access 与 refresh 都没变）不是续期成功：必须报 ErrClient/400，
// 不改票、不记 RefreshedAt——否则界面会把一次空续期记成「刚刚续期」。
func TestRefreshUnchangedCredentialsRejected(t *testing.T) {
	oldExp := time.Now().Add(20 * 24 * time.Hour)
	iam := testJWTWithIss(t, "https://xiaohuanxiong.com/iam", oldExp)
	var calls int32
	c, _ := fakeUpstream(t, map[string]http.HandlerFunc{
		"/auth/refresh": func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&calls, 1)
			fmt.Fprintf(w, `{"code":0,"data":{"access_token":%q,"refresh_token":"browser-refresh"}}`, iam)
		},
	})
	a := &auth.Auth{Data: auth.Data{UID: "u-browser", AccessToken: iam, RefreshToken: "browser-refresh", ExpiresAt: oldExp.UnixMilli()}}
	err := c.RefreshToken(context.Background(), a)
	if err == nil {
		t.Fatal("原样退回的续期应当报错，实际成功")
	}
	var ue *Error
	if !errors.As(err, &ue) || ue.Kind != ErrClient || ue.Status != http.StatusBadRequest {
		t.Fatalf("错误分类 = %v，期望 ErrClient/400", err)
	}
	if !strings.Contains(ue.Msg, "原样") {
		t.Fatalf("错误文案 = %q，期望点明上游原样退回", ue.Msg)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("应打上游 1 次 /refresh，实际 %d", got)
	}
	snap := a.Snapshot()
	if snap.AccessToken != iam || snap.RefreshToken != "browser-refresh" {
		t.Fatal("被拒的刷新不应改写凭证")
	}
	if snap.RefreshedAt != "" {
		t.Fatalf("被拒的刷新不应记录 RefreshedAt，得到 %q", snap.RefreshedAt)
	}
}

// legacy 票（非 IAM）仍走原续期路径：一次性换票并写回。
func TestRefreshLegacyTokenStillWorks(t *testing.T) {
	newExp := time.Now().Add(48 * time.Hour)
	c, _ := fakeUpstream(t, map[string]http.HandlerFunc{
		"/auth/refresh": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"code":0,"data":{"access_token":"new-access","refresh_token":"new-refresh","expires_at":%d}}`, newExp.UnixMilli())
		},
	})
	legacyExp := time.Now().Add(20 * 24 * time.Hour)
	legacy := testJWTWithIss(t, "https://xiaohuanxiong.com", legacyExp)
	a := &auth.Auth{Data: auth.Data{UID: "u-legacy", AccessToken: legacy, RefreshToken: "legacy-refresh", ExpiresAt: legacyExp.UnixMilli()}}
	if !a.CanRefresh() {
		t.Fatal("legacy 票应可续期")
	}
	refreshed, err := c.RefreshTokenIfNeeded(context.Background(), a, 30*24*time.Hour)
	if err != nil {
		t.Fatalf("legacy 续期报错: %v", err)
	}
	if !refreshed {
		t.Fatal("legacy 续期应报告已续期")
	}
	snap := a.Snapshot()
	if snap.AccessToken != "new-access" || snap.RefreshToken != "new-refresh" {
		t.Fatalf("新票没写回: access=%q refresh=%q", snap.AccessToken, snap.RefreshToken)
	}
	if snap.ExpiresAt != newExp.UnixMilli() {
		t.Fatalf("ExpiresAt = %d，期望 %d", snap.ExpiresAt, newExp.UnixMilli())
	}
}
