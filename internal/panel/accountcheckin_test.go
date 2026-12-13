// accountcheckin_test.go 锁住「签到 = 先查今天领没领，没领就走客户端领取」。
//
// 背景（2026-12-09 用户反馈）：每日 300 分必须在官方客户端里点「领取积分」，
// 而面板签到原先走 scheduler.CheckinAccount，前面一串「今天注册/刚补绑/从未发过」
// 的判定会提前返回 pending，用户点了等于没点。这里改成两步：CheckinStatus 查流水，
// 未领就 ClaimDaily（写凭证 → 重启客户端 → 点它自己的领取按钮）。
package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/clientclaim"
	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/upstream"
)

var cstZone = time.FixedZone("CST", 8*3600)

// newCheckinPanel 造一个只带假上游的 Panel：billsToday 决定流水里有没有今天的 daily_grant。
func newCheckinPanel(t *testing.T, billsToday bool) (*Panel, *auth.Auth) {
	t.Helper()
	today := time.Now().In(cstZone).Format("2006-01-02")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/bills" || r.URL.Path == "/api/web/points/v1/bills" {
			items := []any{}
			if billsToday {
				items = append(items, map[string]any{
					"biz_type":   "daily_grant",
					"points":     300,
					"created_at": today + "T00:00:00+08:00",
					"grant_at":   today + "T00:00:00+08:00",
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "data": map[string]any{"items": items},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"available_points": 1000, "daily_points": 300},
		})
	}))
	t.Cleanup(srv.Close)

	up := upstream.New()
	up.SetAPIHosts(srv.URL, srv.URL)
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")

	a := &auth.Auth{Data: auth.Data{UID: "8345326", AccessToken: fakeAccessToken}}
	pl := pool.New(pool.Config{})
	pl.Add(a)

	return &Panel{cfg: Config{Upstream: up, Pool: pl}}, a
}

func doCheckin(t *testing.T, p *Panel, uid string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/accounts/"+uid+"/checkin", nil)
	req.SetPathValue("uid", uid)
	rec := httptest.NewRecorder()
	p.accountCheckin(rec, req)
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body
}

// 今天流水里已有 daily_grant：直接回 already，绝不能去重启客户端。
func TestAccountCheckinAlreadyToday(t *testing.T) {
	var claimCalls int
	old := claimDailyFn
	claimDailyFn = func(context.Context, auth.Data, clientclaim.Options) (clientclaim.Result, error) {
		claimCalls++
		return clientclaim.Result{Status: clientclaim.StatusClaimed}, nil
	}
	defer func() { claimDailyFn = old }()

	p, a := newCheckinPanel(t, true)
	code, body := doCheckin(t, p, a.UID)

	if code != http.StatusOK {
		t.Fatalf("code = %d，期望 200", code)
	}
	if body["status"] != "already" {
		t.Fatalf("status = %v，期望 already", body["status"])
	}
	if claimCalls != 0 {
		t.Fatalf("已领过仍调用了客户端领取 %d 次", claimCalls)
	}
}

// 今天还没领：必须走客户端领取，并记「今天已签」。
func TestAccountCheckinFallsBackToClient(t *testing.T) {
	var calls int
	old := claimDailyFn
	claimDailyFn = func(_ context.Context, d auth.Data, o clientclaim.Options) (clientclaim.Result, error) {
		calls++
		if d.UID != "8345326" {
			t.Errorf("交给客户端的账号不对: %q", d.UID)
		}
		return clientclaim.Result{Status: clientclaim.StatusClaimed, Detail: "已点击领取", Elapsed: 9 * time.Second}, nil
	}
	defer func() { claimDailyFn = old }()

	p, a := newCheckinPanel(t, false)
	code, body := doCheckin(t, p, a.UID)

	if code != http.StatusOK {
		t.Fatalf("code = %d，期望 200", code)
	}
	if body["status"] != clientclaim.StatusClaimed {
		t.Fatalf("status = %v，期望 claimed", body["status"])
	}
	if calls != 1 {
		t.Fatalf("客户端领取调用 %d 次，期望 1", calls)
	}
	if a.CheckedIn == "" {
		t.Fatal("领取成功但没记「今天已签」，面板会一直显示未签")
	}
}

// 客户端点了「什么都没做」（页面上没有领取按钮）：如实透出，不能谎报成功。
func TestAccountCheckinNothingToClaim(t *testing.T) {
	old := claimDailyFn
	claimDailyFn = func(context.Context, auth.Data, clientclaim.Options) (clientclaim.Result, error) {
		return clientclaim.Result{Status: clientclaim.StatusNothing, Detail: "页面上没有「领取积分」按钮"}, nil
	}
	defer func() { claimDailyFn = old }()

	p, a := newCheckinPanel(t, false)
	_, body := doCheckin(t, p, a.UID)

	if body["status"] != clientclaim.StatusNothing {
		t.Fatalf("status = %v，期望 nothing", body["status"])
	}
	if body["message"] != "页面上没有「领取积分」按钮" {
		t.Fatalf("message 没透出客户端返回的 detail: %v", body["message"])
	}
	if a.CheckedIn != "" {
		t.Fatalf("没领到却记了已签: %q", a.CheckedIn)
	}
}
