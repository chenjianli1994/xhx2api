package upstream

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

func TestRefreshStampsRefreshedAtOnHealthyToken(t *testing.T) {
	cases := []struct {
		name string
		body func() string
	}{
		{
			name: "带到期时间的健康票",
			body: func() string {
				return fmt.Sprintf(`{"code":0,"data":{"access_token":"healthy-token","refresh_token":"new-refresh","expires_at":%d}}`,
					time.Now().Add(48*time.Hour).UnixMilli())
			},
		},
		{
			name: "exp=0 的未知票也要记时",
			body: func() string {
				return `{"code":0,"data":{"access_token":"healthy-token","refresh_token":"new-refresh"}}`
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := fakeUpstream(t, map[string]http.HandlerFunc{
				"/auth/refresh": func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, tc.body())
				},
			})
			var persisted string
			c.SetPersistHook(func(a *auth.Auth) error {
				persisted = a.Snapshot().RefreshedAt
				return nil
			})
			a := &auth.Auth{Data: auth.Data{UID: "u", AccessToken: "old", RefreshToken: "ref"}}
			before := time.Now().Add(-2 * time.Second)
			if err := c.RefreshToken(context.Background(), a); err != nil {
				t.Fatalf("RefreshToken: %v", err)
			}
			after := time.Now().Add(2 * time.Second)
			raw := a.Snapshot().RefreshedAt
			if raw == "" {
				t.Fatal("正常续期成功后没有记录 RefreshedAt")
			}
			parsed, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				t.Fatalf("RefreshedAt 不是 RFC3339: %q (%v)", raw, err)
			}
			if parsed.Before(before) || parsed.After(after) {
				t.Fatalf("RefreshedAt = %v，不在续期时间窗 [%v, %v] 内", parsed, before, after)
			}
			if persisted != raw {
				t.Fatalf("落盘钩子看到的 RefreshedAt = %q, want %q", persisted, raw)
			}
		})
	}
}

func TestRefreshSessionCappedLeavesRefreshedAt(t *testing.T) {
	soon := time.Now().Add(90 * time.Second).UnixMilli()
	c, _ := fakeUpstream(t, map[string]http.HandlerFunc{
		"/auth/refresh": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"code":0,"data":{"access_token":"cap-token","refresh_token":"cap-refresh","expires_at":%d}}`, soon)
		},
	})
	a := &auth.Auth{Data: auth.Data{UID: "u", AccessToken: "old", RefreshToken: "ref"}}
	a.SetRefreshedAt(time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))
	before := a.Snapshot().RefreshedAt
	if err := c.RefreshToken(context.Background(), a); err == nil {
		t.Fatal("续出 90 秒的票必须判成会话到顶，实际没有报错")
	}
	if !a.SessionCappedValue() {
		t.Fatal("没有打上 SessionCapped 标记")
	}
	if got := a.Snapshot().RefreshedAt; got != before {
		t.Fatalf("会话到顶分支不应改写 RefreshedAt: %q → %q", before, got)
	}
}
