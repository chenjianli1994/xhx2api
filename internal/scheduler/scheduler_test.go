package scheduler

import (
	"context"
	"encoding/json"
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

// fakeOpts 控制桩的行为。三个维度都是实测里出现过的真实形态：
// 今天注册（没到发放时点）、已绑设备（有资格）、未绑设备（永远没分）、
// 以及 user_info 打不通（连状态都问不到）。
type fakeOpts struct {
	// created 按 uid 给 user_info.created_at；缺省用固定老号时间。
	created map[string]string
	// bound 按 uid 给 trusted_device.bound；nil 表示响应里不带 trusted_device。
	bound map[string]bool
	// breakUserInfo 让 user_info 返回 500，模拟「设备态查不到」。
	breakUserInfo bool
}

// fakeUpstream 造一个「只有注册礼包流水、从未发过 daily_grant」的上游。
func fakeUpstream(t *testing.T, opts fakeOpts) *upstream.Client {
	t.Helper()
	mux := http.NewServeMux()
	writeJSON := func(w http.ResponseWriter, body any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}
	mux.HandleFunc("/api/web/points/v1/balance", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{
			"available_points": 9000, "daily_points": 0, "monthly_points": 0,
			"reward_points": 9000, "topup_points": 0,
		}})
	})
	mux.HandleFunc("/api/web/points/v1/bills", func(w http.ResponseWriter, r *http.Request) {
		// 只有 reward_grant：没有 daily_grant
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{
			"items": []any{map[string]any{"biz_type": "reward_grant", "created_at": "2026-10-29T17:07:31+08:00"}},
		}})
	})
	mux.HandleFunc("/api/web/desktop/v1/login/points/grant", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"code": 0, "data": map[string]any{"granted": false}})
	})
	mux.HandleFunc("/api/web/auth/v1/user_info", func(w http.ResponseWriter, r *http.Request) {
		if opts.breakUserInfo {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		uid := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer tok-")
		at, ok := opts.created[uid]
		if !ok {
			at = "2026-10-26T09:42:45.92469+08:00"
		}
		data := map[string]any{"id": uid, "name": "号-" + uid, "created_at": at}
		if opts.bound != nil {
			if b, ok := opts.bound[uid]; ok {
				state := map[bool]string{true: "bound", false: "unbound"}[b]
				data["trusted_device"] = map[string]any{
					"bound": b, "device_bind_state": state,
					"reason": map[bool]string{true: "", false: "session_without_bound_device"}[b],
				}
			}
		}
		writeJSON(w, map[string]any{"code": 0, "data": data})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	up.SetPersistHook(func(a *auth.Auth) error { return nil })
	return up
}

// fakeUpstreamCounting 在 fakeUpstream 之上数 user_info 命中次数，用来验证缓存。
func fakeUpstreamCounting(t *testing.T, opts fakeOpts, hits *atomic.Int64) *upstream.Client {
	t.Helper()
	up := fakeUpstream(t, opts)
	// 直接包一层 Transport：比复制整个桩干净，也不会让两边行为漂移。
	inner := up.HTTP.Transport
	up.HTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/user_info") {
			hits.Add(1)
		}
		return inner.RoundTrip(r)
	})
	up.StreamHTTP.Transport = up.HTTP.Transport
	return up
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// fakeUpstream 的旧签名（只有 created）保留成薄封装，避免改一堆调用点。
func fakeUpstreamCreated(t *testing.T, created map[string]string) *upstream.Client {
	return fakeUpstream(t, fakeOpts{created: created})
}

func newScheduler(t *testing.T, up *upstream.Client, uids ...string) (*Scheduler, *pool.Pool) {
	t.Helper()
	p := pool.New(pool.Config{StateFile: ""})
	dir := t.TempDir()
	auths := make([]*auth.Auth, 0, len(uids))
	for _, uid := range uids {
		a := &auth.Auth{Data: auth.Data{
			UID: uid, Nickname: "号-" + uid, AccessToken: "tok-" + uid,
			ExpiresAt: time.Now().Add(24 * time.Hour).UnixMilli(),
		}}
		a.FilePath = dir + "/" + auth.FileNameFor(uid)
		auths = append(auths, a)
	}
	p.SyncToDir(auths)
	return New(p, up, Config{}), p
}

// 保活跳过的两种原因必须分清：没有续期凭证（到期即作废）vs 不在 6 小时窗口内
// （健康）。2026-12-08 用户报「两个号都被跳过」正是这两类的混合：一个号裸 token
// 导入没有 refresh_token，另一个 30 天后才到期。
func TestKeepaliveDistinguishesNoRefreshToken(t *testing.T) {
	s, p := newScheduler(t, upstream.New(), "3001", "3002")
	// 3002 补一张 refresh_token：它属于「有票、但还不需要续」。
	if a := p.AuthByUID("3002"); a != nil {
		a.Apply(func(d *auth.Data) { d.RefreshToken = "rt-3002" })
	}

	res := s.KeepaliveAll(context.Background())
	if res.Skipped != 2 {
		t.Fatalf("两个号都该计入跳过（一个无票、一个未到窗口），实得 skipped=%d", res.Skipped)
	}
	if res.NoRefresh != 1 {
		t.Fatalf("no_refresh = %d，应只有 3001 没有 refresh_token", res.NoRefresh)
	}
	if len(res.Details) != 1 || !strings.Contains(res.Details[0], "3001") {
		t.Fatalf("跳过原因应点名 3001 并说明要重新登录，实得 %v", res.Details)
	}
	if res.Failed != 0 || res.OK != 0 {
		t.Fatalf("无票号不该产生续期请求：ok=%d failed=%d", res.OK, res.Failed)
	}
}

// 今天注册的号：bills 里还没有 daily_grant 是正常的，必须报 pending 而不是 ineligible。
func TestCheckinTodayRegisteredIsPending(t *testing.T) {
	now := time.Now().In(shanghai())
	up := fakeUpstreamCreated(t, map[string]string{"2001": now.Format(time.RFC3339)})
	s, p := newScheduler(t, up, "2001")

	a := p.AuthByUID("2001")
	if a == nil {
		t.Fatal("账号未入池")
	}
	out := s.CheckinAccount(context.Background(), a)
	if out.Status != "pending" {
		t.Fatalf("今天注册的号应报 pending，实得 %q（%s）", out.Status, out.Message)
	}
	// 顺带把上游注册时间落盘，下一轮不必再问。
	if a.RegisterTime().IsZero() {
		t.Fatal("取到的注册时间没有落盘")
	}
}

// 注册已过一天、bills 里从来没有 daily_grant：这个号就是没资格，报 ineligible。
func TestCheckinOldAccountNeverGrantedIsIneligible(t *testing.T) {
	up := fakeUpstream(t, fakeOpts{
		created: map[string]string{"2002": "2026-10-26T09:42:45.92469+08:00"},
		bound:   map[string]bool{"2002": true},
	})
	s, p := newScheduler(t, up, "2002")

	a := p.AuthByUID("2002")
	if a == nil {
		t.Fatal("账号未入池")
	}
	out := s.CheckinAccount(context.Background(), a)
	if out.Status != "ineligible" {
		t.Fatalf("老号且从未发分应报 ineligible，实得 %q（%s）", out.Status, out.Message)
	}
}

// 老号 + 从未发分 + 未绑设备：这是线上 11 个号里 9 个的真实形态，
// 必须报 unbound（说清该做什么），不能报 ineligible（听着像上游故障）。
func TestCheckinUnboundDeviceReportsUnbound(t *testing.T) {
	up := fakeUpstream(t, fakeOpts{
		bound: map[string]bool{"2003": false},
	})
	s, p := newScheduler(t, up, "2003")

	out := s.CheckinAccount(context.Background(), p.AuthByUID("2003"))
	if out.Status != "unbound" {
		t.Fatalf("未绑设备应报 unbound，实得 %q（%s）", out.Status, out.Message)
	}
	if out.DeviceBound != "unbound" {
		t.Fatalf("结果里应带 device_bound=unbound，实得 %q", out.DeviceBound)
	}
	if !strings.Contains(out.Message, "可信设备") {
		t.Fatalf("文案要让用户知道是设备绑定问题：%s", out.Message)
	}
}

// unbound 是账号状态、不是本次执行失败：批量签到里必须进 Skipped。
// 否则面板每天一条红字，真正的网络/凭证错误会被淹掉。
func TestCheckinUnboundCountedAsSkipped(t *testing.T) {
	up := fakeUpstream(t, fakeOpts{
		bound: map[string]bool{"2004": false, "2005": true},
	})
	s, p := newScheduler(t, up, "2004", "2005")
	if p.AuthByUID("2004") == nil {
		t.Fatal("账号未入池")
	}

	result := s.CheckinAll(context.Background())
	if result.Failed != 0 {
		t.Fatalf("不该有失败，实得 failed=%d：%v", result.Failed, result.Details)
	}
	if result.Skipped != 2 {
		t.Fatalf("unbound 与 ineligible 都该跳过，实得 skipped=%d：%v", result.Skipped, result.Details)
	}
}

// 禁用只表示不参与选号：签到必须照跑。
//
// 禁用号漏签不能补领（每日分按天发、过了就没了），解禁时额度已经清零，
// 用户还得手动去客户端点一遍。IncludeDisabled 保持 false 是为了验证签到
// 不再依赖这个开关——它只该控制保活/刷余额。
func TestCheckinAllRunsForDisabledAccount(t *testing.T) {
	up := fakeUpstream(t, fakeOpts{bound: map[string]bool{"2008": true}})
	s, p := newScheduler(t, up, "2008")
	if !p.SetDisabled("2008", true) {
		t.Fatal("账号应在池内，SetDisabled 却返回 false")
	}

	result := s.CheckinAll(context.Background())
	if len(result.Details) != 1 || !strings.Contains(result.Details[0], "2008") {
		t.Fatalf("禁用号没进签到轮次：%+v", result)
	}
	// 桩的 bills 里从来没有 daily_grant：老号 + 已绑设备应判 ineligible，
	// 证明真跑到了「查设备态 + 查流水」，不是只数了个跳过。
	if !strings.Contains(result.Details[0], "ineligible") {
		t.Fatalf("禁用号的签到结论应与启用号一致，实得 %q", result.Details[0])
	}
}

// 与签到相反：保活仍按 IncludeDisabled 跳过禁用号。两个口径不能一起改，
// 否则「禁用」会连续期也停掉，解禁时票据已经过期。
func TestKeepaliveSkipsDisabledByDefault(t *testing.T) {
	up := upstream.New()
	s, p := newScheduler(t, up, "2009")
	p.SetDisabled("2009", true)

	res := s.KeepaliveAll(context.Background())
	if res.Skipped != 1 || len(res.Details) != 0 {
		t.Fatalf("默认配置下禁用号应直接跳过保活（不查票据）：%+v", res)
	}
}

// 设备态查不到（user_info 500、本地又没有缓存）：只能报待定。
// 把「问不到」说成「无资格」就是拿猜测当结论——宁可下一轮再试。
func TestCheckinDeviceUnknownStaysPending(t *testing.T) {
	up := fakeUpstream(t, fakeOpts{breakUserInfo: true})
	s, p := newScheduler(t, up, "2006")

	out := s.CheckinAccount(context.Background(), p.AuthByUID("2006"))
	if out.Status != "pending" {
		t.Fatalf("设备态未知应报 pending，实得 %q（%s）", out.Status, out.Message)
	}
	if out.Status == "ineligible" || out.Status == "unbound" {
		t.Fatal("不知道就是不知道，不能编一个结论")
	}
}

// 设备态要落盘并复用：签到是每天跑的，不缓存等于每天给每个号多打一次 user_info。
func TestDeviceStateCachedBetweenRuns(t *testing.T) {
	var hits atomic.Int64
	up := fakeUpstreamCounting(t, fakeOpts{bound: map[string]bool{"2007": false}}, &hits)
	s, p := newScheduler(t, up, "2007")
	a := p.AuthByUID("2007")

	s.CheckinAccount(context.Background(), a)
	first := hits.Load()
	if first == 0 {
		t.Fatal("首轮应当查一次 user_info")
	}
	s.CheckinAccount(context.Background(), a)
	if got := hits.Load(); got != first {
		t.Fatalf("12h 内应复用缓存，user_info 又被打了 %d 次", got-first)
	}
	// 落盘要带上状态，重启后不用重新问。
	if snap := a.Snapshot(); snap.DeviceBound != "unbound" || snap.DeviceCheckedAt == "" {
		t.Fatalf("设备态没落盘：%+v", snap)
	}
}
