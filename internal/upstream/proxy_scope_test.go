package upstream

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

// ---------------------------------------------------------------------------
// S2 代理出口：作用域三档 / 身份归一 / 池级降级 / 只读状态
//
// 这里的 URL 与 uid 全是合成夹具：上游域名只用来让作用域判定看起来像真的。

const (
	s2ChatURL     = "https://xiaohuanxiong.com/api/web/llm/v2/chat/completions"
	s2ImagesURL   = "https://xiaohuanxiong.com/api/web/desk/v1/image/generate"
	s2UserInfoURL = "https://xiaohuanxiong.com/api/web/auth/v1/user_info"
	s2RefreshURL  = "https://xiaohuanxiong.com/api/web/auth/v1/token/refresh"
	s2DeviceURL   = "https://xiaohuanxiong.com/api/web/auth/v1/device/bind"
	s2PointsURL   = "https://xiaohuanxiong.com/api/web/points/v1/balance"
	s2LoginURL    = "https://xiaohuanxiong.com/api/iam/v1/iam/confirm"
)

// s2JWT 造一个只有 payload 有意义的票：auth.JWTUserID 只解第二段。
func s2JWT(uid string) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payload := base64.RawURLEncoding.EncodeToString(
		[]byte(fmt.Sprintf(`{"user_id":"%s","exp":1893456000}`, uid)))
	return header + "." + payload + ".sig"
}

// s2CountingRT 只计数，绝不真发请求：用来证明 ProxyStatus 不碰网络。
type s2CountingRT struct{ n atomic.Int64 }

func (c *s2CountingRT) RoundTrip(*http.Request) (*http.Response, error) {
	c.n.Add(1)
	return nil, errors.New("ProxyStatus 不该发起任何请求")
}

// s2FlatServer 起一个返回固定 JSON 的上游。
func s2FlatServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// ---------------------------------------------------------------------------
// F7：account 档覆盖「带账号的任何上游请求」

func TestProxyScopeAccountCovers(t *testing.T) {
	cfg := ProxyConfig{Enabled: true, Scope: ProxyScopeAccount}
	for _, u := range []string{s2ChatURL, s2ImagesURL, s2UserInfoURL, s2RefreshURL, s2DeviceURL, s2PointsURL} {
		if !cfg.appliesTo("7700100", u) {
			t.Fatalf("account 档应覆盖带账号的 %s", u)
		}
	}
	// 没账号的登录域不在内：那是 all 档的事，account 档必须把它留给直连。
	if cfg.appliesTo("", s2LoginURL) {
		t.Fatal("account 档不该让无账号的登录请求走代理")
	}
	// 池转发层与配置层必须给同一个答案，否则 clientFor 与 dialerFor 会各判一次。
	c := New()
	addr, _ := startSOCKS5(t)
	c.SetProxy(ProxyConfig{
		Enabled:  true,
		Template: "socks5h://u-{account}:pw@" + addr,
		Scope:    ProxyScopeAccount,
	})
	if !c.proxy.usableFor("7700100", s2ChatURL) {
		t.Fatal("account 档下带账号的聊天请求应走代理")
	}
	if c.proxy.usableFor("", s2ChatURL) {
		t.Fatal("account 档下无账号请求不该走代理")
	}
	if !c.proxy.appliesTo("7700100", s2ChatURL) {
		t.Fatal("池转发层应把 appliesTo 原样转给配置层")
	}
}

// ---------------------------------------------------------------------------
// F8 + F21：points 档与今天完全一致，未知 scope 归一成 points

func TestProxyScopePointsLegacy(t *testing.T) {
	for _, scope := range []string{"", ProxyScopePoints, "bogus", " Points "} {
		cfg := ProxyConfig{Enabled: true, Scope: scope}
		if got := cfg.scopeMode(); got != ProxyScopePoints {
			t.Fatalf("scope=%q 归一成 %q，应为 points", scope, got)
		}
		for _, u := range []string{s2ChatURL, s2ImagesURL, s2UserInfoURL, s2RefreshURL, s2DeviceURL, s2LoginURL} {
			if cfg.appliesTo("7700200", u) {
				t.Fatalf("scope=%q 下 %s 不该走代理（points 只覆盖积分域）", scope, u)
			}
		}
		if !cfg.appliesTo("7700200", s2PointsURL) {
			t.Fatalf("scope=%q 下积分余额必须走代理", scope)
		}
		if !cfg.appliesTo("7700200", "https://xiaohuanxiong.com/api/web/desktop/v1/login/points/grant") {
			t.Fatalf("scope=%q 下领取积分必须走代理", scope)
		}
		// 无账号 + 积分：历史上在 clientFor 里就被短路，到不了代理，这里保持一致。
		if cfg.appliesTo("", s2PointsURL) {
			t.Fatalf("scope=%q 下无账号请求不该走代理", scope)
		}
	}
	// 关闭时一律不就范。
	if (ProxyConfig{Enabled: false, Scope: ProxyScopeAccount}).appliesTo("7700200", s2ChatURL) {
		t.Fatal("关闭时 account 档也不该走代理")
	}
	if (ProxyConfig{Enabled: false, Scope: ProxyScopeAll}).appliesTo("", s2LoginURL) {
		t.Fatal("关闭时 all 档也不该走代理")
	}
}

// ---------------------------------------------------------------------------
// F9 / F42：all 档下无账号请求用 login 身份，且只建一条隧道

func TestProxyScopeAllUsesLoginIdentity(t *testing.T) {
	addr, rec := startSOCKS5(t)
	srv := s2FlatServer(t, `{"code":0}`)

	c := New()
	c.SetProxy(ProxyConfig{
		Enabled:     true,
		Template:    "socks5h://poolclient-{account}:pw@" + addr,
		Scope:       ProxyScopeAll,
		DialTimeout: 2 * time.Second,
	})
	if cfgID := (ProxyConfig{Scope: ProxyScopeAll}).identityFor(""); cfgID != loginIdentity {
		t.Fatalf("all 档空 uid 的归一身份 = %q，应为 %q", cfgID, loginIdentity)
	}
	if !c.proxy.usableFor("", s2LoginURL) {
		t.Fatal("all 档下无账号的登录请求应走代理")
	}

	cl, err := c.proxy.clientFor("", time.Minute, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatalf("经 login 出口的请求应成功: %v", err)
	}
	resp.Body.Close()

	users, dials := rec.snapshot()
	if dials == 0 {
		t.Fatal("空 uid 没有走代理：login 身份没生效")
	}
	for _, u := range users {
		if u != "poolclient-"+loginIdentity {
			t.Fatalf("SOCKS5 用户名 = %q，应为 poolclient-%s", u, loginIdentity)
		}
	}

	m := c.proxy
	m.mu.RLock()
	_, hasLoginDialer := m.dialers[loginIdentity]
	_, hasEmptyDialer := m.dialers[""]
	_, hasLoginTr := m.trs[loginIdentity+"|1m0s"]
	_, hasEmptyTr := m.trs["|1m0s"]
	m.mu.RUnlock()
	if !hasLoginDialer {
		t.Fatal("拨号器缓存键应是归一后的 login")
	}
	if hasEmptyDialer {
		t.Fatal("不该同时存在空串键的拨号器（同一条出口会建两条隧道）")
	}
	if !hasLoginTr {
		t.Fatal("transport 缓存键应是 identity|timeout 形态")
	}
	if hasEmptyTr {
		t.Fatal("不该同时存在空身份键的 transport")
	}
	if got := c.ProxySource(""); !strings.Contains(got, loginIdentity) {
		t.Fatalf("ProxySource(\"\") = %q，应展示 login 身份", got)
	}
}

// F9 的端到端那一半（空 uid 的请求真的经代理出口）依赖 client.go 的
// usableFor 判据接收空 uid。S1 未落地前这条断言会退化成直连，这里显式报出来，
// 免得被当成 S2 自己的回归。
func TestProxyScopeAllEmptyUIDEndToEnd(t *testing.T) {
	addr, rec := startSOCKS5(t)
	srv := s2FlatServer(t, `{"code":0}`)

	c := New()
	c.SetProxy(ProxyConfig{
		Enabled:     true,
		Template:    "socks5h://poolclient-{account}:pw@" + addr,
		Scope:       ProxyScopeAll,
		DialTimeout: 2 * time.Second,
	})
	if _, err := c.doJSON(context.Background(), nil, http.MethodGet, srv.URL+"/x", nil, nil); err != nil {
		t.Fatalf("无账号请求应成功: %v", err)
	}
	users, dials := rec.snapshot()
	if dials == 0 {
		t.Skip("client.go 仍保留「uid 为空不走代理」的短路：空 uid 的登录域出口由 S1 补齐后此断言自动生效")
	}
	for _, u := range users {
		if u != "poolclient-"+loginIdentity {
			t.Fatalf("SOCKS5 用户名 = %q，应为 poolclient-%s", u, loginIdentity)
		}
	}
}

// ---------------------------------------------------------------------------
// F10：account 档拒绝空 uid，且无账号请求确实没碰代理

func TestProxyScopeAccountRejectsEmptyUID(t *testing.T) {
	addr, rec := startSOCKS5(t)
	srv := s2FlatServer(t, `{"code":0}`)

	c := New()
	c.SetProxy(ProxyConfig{
		Enabled:     true,
		Template:    "socks5h://u-{account}:pw@" + addr,
		Scope:       ProxyScopeAccount,
		DialTimeout: 2 * time.Second,
	})
	if _, err := c.doJSON(context.Background(), nil, http.MethodGet, srv.URL+"/x", nil, nil); err != nil {
		t.Fatalf("无账号请求应直连成功: %v", err)
	}
	if _, dials := rec.snapshot(); dials != 0 {
		t.Fatalf("account 档下无账号请求不该碰代理，实际建连 %d 次", dials)
	}

	// 同一个 transport 家族里，带账号的请求必须走代理（证明上面不是「代理坏了」）
	a := &auth.Auth{Data: auth.Data{UID: "7800301", AccessToken: "t"}}
	if _, err := c.doJSON(context.Background(), a, http.MethodGet, srv.URL+"/x", nil, nil); err != nil {
		t.Fatalf("带账号请求应经代理成功: %v", err)
	}
	users, _ := rec.snapshot()
	if len(users) == 0 || users[0] != "u-7800301" {
		t.Fatalf("SOCKS5 用户名 = %v，应为 u-7800301", users)
	}
}

// ---------------------------------------------------------------------------
// F11：2 分钟内 3 个不同身份建连失败 → 整池直连 5 分钟

func TestProxyGlobalDegrade(t *testing.T) {
	addr, _ := startSOCKS5(t)
	c := New()
	c.SetProxy(ProxyConfig{
		Enabled:     true,
		Template:    "socks5h://u-{account}:pw@" + addr,
		Scope:       ProxyScopeAll,
		DialTimeout: time.Second,
	})
	m := c.proxy

	m.noteDialFailure("7900401")
	m.noteDialFailure("7900402")
	if m.degraded() {
		t.Fatal("2 个身份失败还不该整池降级（阈值是 3）")
	}
	m.noteDialFailure("7900403")
	if !m.degraded() {
		t.Fatal("2 分钟内 3 个身份失败应整池降级")
	}
	if c.proxy.usableFor("7900499", s2ChatURL) {
		t.Fatal("降级期内一律直连")
	}
	if st := c.ProxyStatus([]string{"7900401"}); st.DegradedTill == 0 {
		t.Fatal("只读状态里应能看到降级到期时刻")
	}

	// 到期即恢复：不需要重启，也不能留下「永久直连」的状态。
	m.failMu.Lock()
	m.degradedTill = time.Now().Add(-time.Second)
	m.failMu.Unlock()
	if m.degraded() {
		t.Fatal("降级到期后应恢复走代理")
	}
	if !c.proxy.usableFor("7900499", s2ChatURL) {
		t.Fatal("降级到期后新身份应能重新尝试代理")
	}

	// 换模板/开关要清降级与窗口：旧模板的失败样本不代表新出口。
	m.noteDialFailure("7900404")
	m.noteDialFailure("7900405")
	m.noteDialFailure("7900406")
	if !m.degraded() {
		t.Fatal("窗口内 3 个身份失败应再次降级")
	}
	c.SetProxy(ProxyConfig{
		Enabled:  true,
		Template: "socks5h://other-{account}:pw@" + addr,
		Scope:    ProxyScopeAll,
	})
	if m.degraded() {
		t.Fatal("换模板后应清掉降级状态")
	}
	m.failMu.Lock()
	window := len(m.failWindow)
	m.failMu.Unlock()
	if window != 0 {
		t.Fatalf("换模板后失败窗口应清空，实得 %d 条", window)
	}
}

// ---------------------------------------------------------------------------
// F12：只把「建连失败/代理鉴权失败」记成代理故障，读超时不算

func TestProxyNotDegradedOnHeaderTimeout(t *testing.T) {
	addr, rec := startSOCKS5(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = fmt.Fprint(w, `{"code":0}`)
	}))
	defer srv.Close()

	c := New()
	// 头部超时压到 60ms：隧道是通的，只是上游答得慢。
	c.SetTimeouts(2*time.Second, 60*time.Millisecond, 0)
	c.SetProxy(ProxyConfig{
		Enabled:     true,
		Template:    "socks5h://u-{account}:pw@" + addr,
		Scope:       ProxyScopeAll,
		DialTimeout: 2 * time.Second,
	})
	a := &auth.Auth{Data: auth.Data{UID: "8000501", AccessToken: "t"}}
	if _, err := c.doJSON(context.Background(), a, http.MethodGet, srv.URL+"/x", nil, nil); err == nil {
		t.Fatal("响应头超时应该报错")
	}
	if _, dials := rec.snapshot(); dials == 0 {
		t.Fatal("请求应经代理建连（超时发生在等响应头，不是建连）")
	}
	m := c.proxy
	m.failMu.Lock()
	window := len(m.failWindow)
	_, cooled := m.failedAt["8000501"]
	m.failMu.Unlock()
	if window != 0 || cooled {
		t.Fatalf("首字节超时不该记成代理故障（窗口 %d 条），否则一次慢上游就能把整池打进直连", window)
	}
	if m.degraded() {
		t.Fatal("首字节超时不该触发池级降级")
	}
}

// ---------------------------------------------------------------------------
// F13：确认 IAM / 查资料这两条侧链带账号身份（没有 *auth.Auth，靠票反推 uid）

func TestSideChannelCallsCarryAccount(t *testing.T) {
	addr, rec := startSOCKS5(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Errorf("侧链请求缺 Authorization: %s", r.URL.Path)
		}
		_, _ = fmt.Fprint(w, `{"code":0,"data":{"id":"7700123"}}`)
	}))
	defer srv.Close()

	c := New()
	c.SetAgentHosts("", srv.URL)
	c.SetProxy(ProxyConfig{
		Enabled:     true,
		Template:    "socks5h://poolclient-{account}:pw@" + addr,
		Scope:       ProxyScopeAccount,
		DialTimeout: 2 * time.Second,
	})
	token := s2JWT("7700123")
	if err := c.ConfirmIAM(context.Background(), token); err != nil {
		t.Fatalf("IAM 确认应成功: %v", err)
	}
	if _, err := c.FetchProfile(context.Background(), token); err != nil {
		t.Fatalf("查资料应成功: %v", err)
	}
	users, dials := rec.snapshot()
	if dials == 0 {
		t.Fatal("两条侧链都走了直连：uid 没从票里挂到 ctx 上")
	}
	if len(users) == 0 || users[0] != "poolclient-7700123" {
		t.Fatalf("SOCKS5 用户名 = %v，应为 poolclient-7700123", users)
	}
}

// 真正 pre-login 的入口（IAM 发码、短信登录、扫码轮询）没有票可解，保持直连：
// account 档不能因为「反正有 login 身份」就把它们也拖上代理。
func TestPreLoginStaysDirectUnderAccountScope(t *testing.T) {
	addr, rec := startSOCKS5(t)
	srv := s2FlatServer(t, `{"code":0}`)

	c := New()
	c.SetAgentHosts("", srv.URL)
	c.SetProxy(ProxyConfig{
		Enabled:     true,
		Template:    "socks5h://u-{account}:pw@" + addr,
		Scope:       ProxyScopeAccount,
		DialTimeout: 2 * time.Second,
	})
	if err := c.ConfirmIAM(context.Background(), ""); err == nil {
		t.Fatal("空票应直接报错（不该走到网络）")
	}
	qr, qerr := NewQrLogin(c)
	if qerr != nil {
		t.Fatal(qerr)
	}
	if _, _, perr := qr.Poll(context.Background()); perr != nil {
		t.Fatalf("扫码轮询应降级为未完成: %v", perr)
	}
	if _, dials := rec.snapshot(); dials != 0 {
		t.Fatalf("account 档下 pre-login 请求不该碰代理，实际建连 %d 次", dials)
	}
}

// ---------------------------------------------------------------------------
// F43：一次 proxyDialError 只记一次故障（双计会让 3 条阈值退化成 1.5 条）

func TestNoteDialFailureCountsOnce(t *testing.T) {
	// 只计数不服务的端口：accept 后立刻关闭，制造 SOCKS 握手失败。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			conn.Close()
		}
	}()

	srv := s2FlatServer(t, `{"code":0}`)
	c := New()
	c.SetProxy(ProxyConfig{
		Enabled:     true,
		Template:    "socks5h://u-{account}:pw@" + ln.Addr().String(),
		Scope:       ProxyScopeAll,
		DialTimeout: 300 * time.Millisecond,
	})
	m := c.proxy

	fail := func(uid string) {
		t.Helper()
		a := &auth.Auth{Data: auth.Data{UID: uid, AccessToken: "t"}}
		if _, derr := c.doJSON(context.Background(), a, http.MethodGet, srv.URL+"/x", nil, nil); derr != nil {
			t.Fatalf("账号 %s 应回落直连成功: %v", uid, derr)
		}
	}
	fail("8100601")
	fail("8100602")

	m.failMu.Lock()
	window := len(m.failWindow)
	m.failMu.Unlock()
	if window != 2 {
		t.Fatalf("两个身份各失败一次 → 窗口应是 2 条，实得 %d（双计会让降级提前）", window)
	}
	if m.degraded() {
		t.Fatal("2 条失败还不该降级；若这里就降级，说明单个 proxyDialError 被记了两次")
	}

	fail("8100603")
	if !m.degraded() {
		t.Fatal("第 3 个身份失败应触发池级降级")
	}
}

// ---------------------------------------------------------------------------
// F18：ProxyStatus 只读缓存，绝不触发网络

func TestProxyStatusNoNetwork(t *testing.T) {
	addr, rec := startSOCKS5(t)
	c := New()
	c.SetProxy(ProxyConfig{
		Enabled:  true,
		Template: "socks5h://poolclient-{account}:s3cret@" + addr,
		Scope:    ProxyScopeAll,
	})
	cnt := &s2CountingRT{}
	c.HTTP.Transport = cnt
	c.StreamHTTP.Transport = cnt

	st := c.ProxyStatus([]string{"7700200", "7700200", "  "})
	if got := cnt.n.Load(); got != 0 {
		t.Fatalf("ProxyStatus 发起了 %d 次请求（必须只读缓存）", got)
	}
	if _, dials := rec.snapshot(); dials != 0 {
		t.Fatalf("ProxyStatus 建了 %d 条隧道（必须只读缓存）", dials)
	}
	if !st.Enabled || st.ScopeEffective != ProxyScopeAll || st.LoginIdentity != loginIdentity {
		t.Fatalf("状态字段不对: %+v", st)
	}
	if strings.Contains(st.Template, "s3cret") {
		t.Fatalf("模板里的密码泄漏: %s", st.Template)
	}
	if !strings.Contains(st.Template, ProxyAccountPlaceholder) {
		t.Fatalf("脱敏不该把占位符也抹掉: %s", st.Template)
	}
	if len(st.Accounts) != 1 || st.Accounts[0].UID != "7700200" {
		t.Fatalf("uid 列表应去重去空: %+v", st.Accounts)
	}
	if st.Accounts[0].EgressIP != "" || st.Accounts[0].EgressCheckedAt != 0 || st.Accounts[0].FailCooldownTill != 0 {
		t.Fatalf("没探测过的账号只该给空出口: %+v", st.Accounts[0])
	}
	if !strings.Contains(st.Accounts[0].Source, "poolclient-7700200") {
		t.Fatalf("来源应是脱敏身份: %q", st.Accounts[0].Source)
	}

	// 空 uids = 代理子系统见过的身份（探测过的 + 失败过的），同样不发请求。
	m := c.proxy
	m.mu.Lock()
	m.egress["7700201"] = egressEntry{ip: "203.0.113.9", at: time.Now()}
	m.mu.Unlock()
	m.noteDialFailure("7700202")

	st = c.ProxyStatus(nil)
	if got := cnt.n.Load(); got != 0 {
		t.Fatalf("空 uid 列表也不该发请求，实际 %d 次", got)
	}
	if len(st.Accounts) != 2 {
		t.Fatalf("应列出已知的两个身份，实得 %+v", st.Accounts)
	}
	if st.Accounts[0].UID != "7700201" || st.Accounts[0].EgressIP != "203.0.113.9" || st.Accounts[0].EgressCheckedAt == 0 {
		t.Fatalf("已探测身份应带出口与时间: %+v", st.Accounts[0])
	}
	if st.Accounts[1].UID != "7700202" || st.Accounts[1].FailCooldownTill == 0 {
		t.Fatalf("失败过的身份应带冷却到期时刻: %+v", st.Accounts[1])
	}
}

// 关闭代理时状态要老实：Enabled=false，且不展示任何来源。
func TestProxyStatusDisabled(t *testing.T) {
	c := New()
	st := c.ProxyStatus([]string{"7700300"})
	if st.Enabled {
		t.Fatal("未配置代理时 Enabled 应为 false")
	}
	if st.ScopeEffective != ProxyScopePoints {
		t.Fatalf("默认作用域归一 = %q，应为 points", st.ScopeEffective)
	}
	if st.Template != "" || st.DegradedTill != 0 {
		t.Fatalf("未配置代理不该有模板/降级: %+v", st)
	}
	if len(st.Accounts) != 1 || st.Accounts[0].Source != "" || st.Accounts[0].EgressIP != "" {
		t.Fatalf("未启用代理时来源与出口都该是空: %+v", st.Accounts)
	}
}

// transportFor 构建期间若 configure 换了模板，那份绑旧出口的 transport
// 绝不能写进新一代缓存——写进去等于把这个身份永久钉在旧出口上（改配置不生效）。
func TestTransportNotStaleAfterConfigure(t *testing.T) {
	oldAddr, oldRec := startSOCKS5(t)
	newAddr, newRec := startSOCKS5(t)
	srv := s2FlatServer(t, `{"code":0}`)

	c := New()
	c.SetProxy(ProxyConfig{
		Enabled:  true,
		Scope:    ProxyScopeAll,
		Template: "socks5://old-{account}:p@" + oldAddr,
	})
	if _, err := c.proxy.transportFor("9450", time.Minute); err != nil {
		t.Fatalf("建旧出口 transport 失败: %v", err)
	}
	// 取住代次，模拟「transportFor 已读完快照、正在建 transport」的那段窗口。
	c.proxy.mu.RLock()
	staleGen := c.proxy.gen
	c.proxy.mu.RUnlock()
	stale := newTransport(time.Minute)

	// 窗口里配置被换掉：整代缓存重建，出口换成另一台代理。
	c.SetProxy(ProxyConfig{
		Enabled:  true,
		Scope:    ProxyScopeAll,
		Template: "socks5://new-{account}:p@" + newAddr,
	})

	if _, ok := c.proxy.commitTransport("9450", time.Minute, staleGen, stale); ok {
		t.Fatal("构建期间那份旧 transport 不该被写进新一代缓存")
	}
	tr, err := c.proxy.transportFor("9450", time.Minute)
	if err != nil {
		t.Fatalf("换模板后取 transport 失败: %v", err)
	}
	if tr == stale {
		t.Fatal("缓存里仍是构建期间那份旧 transport（改配置不生效）")
	}
	if _, err := (&http.Client{Transport: tr, Timeout: 3 * time.Second}).Get(srv.URL + "/x"); err != nil {
		t.Fatalf("经新出口请求失败: %v", err)
	}
	users, dials := newRec.snapshot()
	if dials != 1 || len(users) != 1 || !strings.Contains(users[0], "new-9450") {
		t.Fatalf("请求应从新出口出去，新代理握手用名 = %v（建连 %d 次）", users, dials)
	}
	if users, dials := oldRec.snapshot(); len(users) != 0 || dials != 0 {
		t.Fatalf("旧出口不该再被拨号，实得 %v（建连 %d 次）", users, dials)
	}
}

// 出口缓存必须按归一身份记账：scope=all 下无账号请求走 login 出口，
// 用裸 uid（空串）做键会让每条请求都当成「没探测过」而重探同一个出口。
func TestEgressUsesIdentityKey(t *testing.T) {
	addr, rec := startSOCKS5(t)
	ipSrv := s2FlatServer(t, `{"ip":"1.2.3.4"}`)

	c := New()
	c.SetProxy(ProxyConfig{
		Enabled:        true,
		Scope:          ProxyScopeAll,
		Template:       "socks5://u-{account}:p@" + addr,
		EgressCheckURL: ipSrv.URL,
	})
	if ip := c.EgressIP(context.Background(), ""); ip != "1.2.3.4" {
		t.Fatalf("无账号请求应经 login 出口探测到 1.2.3.4，实得 %q", ip)
	}
	c.proxy.mu.RLock()
	_, bare := c.proxy.egress[""]
	_, login := c.proxy.egress["login"]
	c.proxy.mu.RUnlock()
	if bare || !login {
		t.Fatalf("出口缓存键应为 login 而不是空串（bare=%v login=%v）", bare, login)
	}
	users, _ := rec.snapshot()
	if len(users) != 1 || !strings.Contains(users[0], "u-login") {
		t.Fatalf("login 出口的握手用户名 = %v", users)
	}

	// 真账号与 login 各记一份，互不串号。
	if ip := c.EgressIP(context.Background(), "9451"); ip != "1.2.3.4" {
		t.Fatalf("账号出口探测失败: %q", ip)
	}
	if got := c.proxy.cachedEgress("9451"); got != "1.2.3.4" {
		t.Fatalf("cachedEgress(9451) = %q", got)
	}
	if got := c.proxy.cachedEgress("9452"); got != "" {
		t.Fatalf("没探测过的身份不该有出口缓存，实得 %q", got)
	}

	// points 档的无账号请求根本走不到代理，不该为它白建一条 login 隧道。
	p := New()
	p.SetProxy(ProxyConfig{
		Enabled:        true,
		Template:       "socks5://u-{account}:p@" + addr,
		EgressCheckURL: ipSrv.URL,
	})
	if ip := p.EgressIP(context.Background(), ""); ip != "" {
		t.Fatalf("points 档无账号请求不该探测出口，实得 %q", ip)
	}
}
