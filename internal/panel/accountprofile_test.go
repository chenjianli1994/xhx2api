// accountprofile_test.go 锁住「入池时补一次资料」的行为。
//
// 背景：客户端目录扫描 / 粘贴 token 这两条导入路径手里只有票，手机号只在
// user_info 里。漏了这一步，新导入的号在面板账号列上只剩 uid/nickname，
// 人认不出加的是哪个号（2026-12-09 用户反馈 8344287 不显示手机号）。
package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/upstream"
)

// fakeAccessToken 是形状合法但无签名的 JWT：只有 payload 里的 sub 会被读。
const fakeAccessToken = "eyJhbGciOiJub25lIiwidHlwIjoiSldUIn0.eyJzdWIiOiJwdS0wMWEyNWIwYyJ9."

func TestFillProfileIfMissing(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/user_info") {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); !strings.HasPrefix(got, "Bearer ") {
			t.Errorf("user_info 缺 Authorization: %q", got)
		}
		calls++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"id":         "8344287",
				"name":       "RaccoonEmily",
				"phone":      "15057369915",
				"created_at": "2026-12-09T21:01:21+08:00",
			},
		})
	}))
	defer srv.Close()

	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	p := &Panel{cfg: Config{Upstream: up}}

	a := &auth.Auth{Data: auth.Data{UID: "8344287", AccessToken: fakeAccessToken}}
	p.fillProfileIfMissing(a)
	if a.Phone != "15057369915" {
		t.Fatalf("phone = %q，期望 15057369915", a.Phone)
	}
	if a.RegisterAt == "" {
		t.Fatal("register_at 未补上")
	}
	if calls != 1 {
		t.Fatalf("user_info 调用了 %d 次，期望 1", calls)
	}

	// 已有手机号时不应再打上游：加号是低频操作，但重复打没有意义。
	p.fillProfileIfMissing(a)
	if calls != 1 {
		t.Fatalf("已有手机号仍请求了上游（%d 次）", calls)
	}
}

func TestFillProfileIfMissingSkipsWithoutToken(t *testing.T) {
	p := &Panel{cfg: Config{Upstream: upstream.New()}}
	a := &auth.Auth{Data: auth.Data{UID: "1"}}
	p.fillProfileIfMissing(a) // 没有 token，必须安静返回而不是 panic/超时
	if a.Phone != "" {
		t.Fatalf("无 token 竟然写入了 phone=%q", a.Phone)
	}
}
