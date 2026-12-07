package upstream

import (
	"bytes"
	"compress/gzip"
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rsfree/xhx2api/internal/auth"
)

const (
	testSessionHeader = "X-Session-Id"
	testRequestHeader = "X-Request-Id"
)

// traceOpts 是「两个头都开」的基准配置：默认关停态不是它。
func traceOpts() RequestOptions {
	return RequestOptions{
		SessionHeader:     testSessionHeader,
		RequestHeader:     testRequestHeader,
		ReasoningFallback: ReasoningFallbackPromote,
	}
}

// newTraceClient 起一个 httptest 上游并把 llm 基址指过去；handler 负责记录头。
func newTraceClient(t *testing.T) (*Client, *httptest.Server, *http.Header) {
	t.Helper()
	seen := &http.Header{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
	}))
	t.Cleanup(srv.Close)
	c := New()
	c.SetAgentHosts(srv.URL, srv.URL)
	return c, srv, seen
}

func testAuth(uid string) *auth.Auth {
	return &auth.Auth{Data: auth.Data{UID: uid, AccessToken: "tok-" + uid}}
}

// F1：对话路径两个头都发；短请求只发请求 id（会话头不外泄到积分/续期）。
func TestTraceHeadersScope(t *testing.T) {
	c, _, seen := newTraceClient(t)
	c.SetRequestOptions(traceOpts())

	ctx := WithSessionID(context.Background(), "sess-1")
	body, _ := io.ReadAll(func() io.Reader {
		rc, status, raw, err := c.ChatStreamMeta(ctx, testAuth("7000001"), []byte(`{"model":"m","stream":true}`), ChatMeta{TurnTitle: "t"})
		if err != nil {
			t.Fatalf("ChatStreamMeta: %v (status=%d raw=%s)", err, status, raw)
		}
		defer rc.Close()
		return rc
	}())
	_ = body
	if got := seen.Get(testRequestHeader); got == "" {
		t.Fatal("对话请求缺 X-Request-Id")
	}
	want := DeriveSessionUUID("7000001", "sess-1")
	if got := seen.Get(testSessionHeader); got != want {
		t.Fatalf("会话头 = %q，期望 %q", got, want)
	}

	// 短请求：ctx 上故意挂着会话键，也必须只发请求 id。
	*seen = http.Header{}
	req, err := http.NewRequestWithContext(withAccount(ctx, "7000001"), http.MethodGet, c.llmBase()+"/balance", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if _, err := c.do(req); err != nil {
		t.Fatalf("do: %v", err)
	}
	if got := seen.Get(testRequestHeader); got == "" {
		t.Fatal("短请求缺 X-Request-Id")
	}
	if got := seen.Get(testSessionHeader); got != "" {
		t.Fatalf("短请求不该带会话头，实际 %q", got)
	}
}

// F2：同一 (账号, 会话键) 在任意进程/重启后恒等（无随机、无时间）。
func TestSessionUUIDStableAcrossRestart(t *testing.T) {
	first := DeriveSessionUUID("7000001", "sess-1")
	for i := 0; i < 8; i++ {
		if got := DeriveSessionUUID("7000001", "sess-1"); got != first {
			t.Fatalf("第 %d 次派生 = %q，期望恒等 %q", i, got, first)
		}
	}
	// v4 形态：36 字符、version 4、variant 10。
	if len(first) != 36 || first[14] != '4' {
		t.Fatalf("不是 v4 形态：%q", first)
	}
	switch first[19] {
	case '8', '9', 'a', 'b':
	default:
		t.Fatalf("variant 位不是 10xx：%q", first)
	}
}

// F3：跨账号不同值——同一会话键在两个账号上必须派生出不同 id。
func TestSessionUUIDDiffersAcrossAccounts(t *testing.T) {
	a := DeriveSessionUUID("7000001", "sess-1")
	b := DeriveSessionUUID("7000002", "sess-1")
	if a == "" || b == "" {
		t.Fatalf("派生为空：%q / %q", a, b)
	}
	if a == b {
		t.Fatalf("跨账号派生出同一 id：%q", a)
	}
	if a == DeriveSessionUUID("7000001", "sess-2") {
		t.Fatal("同一账号不同会话键派生出同一 id")
	}
}

// F4：没有会话键就不发会话头，也不生成空值头。
func TestSessionUUIDEmptyWhenNoSession(t *testing.T) {
	if got := DeriveSessionUUID("7000001", ""); got != "" {
		t.Fatalf("空会话键应为空串，实际 %q", got)
	}
	if got := DeriveSessionUUID("", "sess-1"); got != "" {
		t.Fatalf("空账号应为空串，实际 %q", got)
	}

	c, _, seen := newTraceClient(t)
	c.SetRequestOptions(traceOpts())
	rc, status, raw, err := c.ChatStreamMeta(context.Background(), testAuth("7000001"), []byte(`{"model":"m","stream":true}`), ChatMeta{})
	if err != nil {
		t.Fatalf("ChatStreamMeta: %v (status=%d raw=%s)", err, status, raw)
	}
	rc.Close()
	if got := seen.Get(testSessionHeader); got != "" {
		t.Fatalf("无会话键却发了会话头 %q", got)
	}
	if got := seen.Get(testRequestHeader); got == "" {
		t.Fatal("请求 id 与会话键无关，必须照发")
	}
}

// F5：设备绑定写入的 X-Request-Id 是幂等语义载体，补头不得覆盖。
func TestTraceHeadersDoNotOverrideDeviceRequestID(t *testing.T) {
	c, _, seen := newTraceClient(t)
	c.SetRequestOptions(traceOpts())

	ctx := WithSessionID(context.Background(), "sess-1")
	req, err := http.NewRequestWithContext(withAccount(ctx, "7000001"), http.MethodPost, c.llmBase()+"/device/bind", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	const deviceID = "11111111-2222-4333-8444-555555555555"
	req.Header.Set(testRequestHeader, deviceID)
	if _, err := c.do(req); err != nil {
		t.Fatalf("do: %v", err)
	}
	if got := seen.Get(testRequestHeader); got != deviceID {
		t.Fatalf("请求 id 被覆盖：%q，期望保留 %q", got, deviceID)
	}

	// 直接打补头函数，确认「已存在不覆盖」是它自己的规则。
	direct, _ := http.NewRequest(http.MethodPost, "http://x/y", nil)
	direct.Header.Set(testRequestHeader, deviceID)
	applyTraceHeaders(direct, ctx, traceOpts())
	if got := direct.Header.Get(testRequestHeader); got != deviceID {
		t.Fatalf("applyTraceHeaders 覆盖了已有请求 id：%q", got)
	}
}

// F6：补头不碰 body；gzip 只在开关打开且超过阈值时生效，且必须可重放。
func TestOutboundBodyUnchanged(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("a", 2000) + `"}]}`)

	t.Run("默认不压缩", func(t *testing.T) {
		var got []byte
		var enc string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got, _ = io.ReadAll(r.Body)
			enc = r.Header.Get("Content-Encoding")
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		}))
		defer srv.Close()
		c := New()
		c.SetAgentHosts(srv.URL, srv.URL)
		c.SetRequestOptions(traceOpts())
		if c.WouldGzip(body, false) {
			t.Fatal("Gzip 默认关，不该压缩")
		}
		rc, status, raw, err := c.ChatStream(context.Background(), testAuth("7000001"), body, "")
		if err != nil {
			t.Fatalf("ChatStream: %v (status=%d raw=%s)", err, status, raw)
		}
		rc.Close()
		if enc != "" {
			t.Fatalf("默认配置下不该有 Content-Encoding，实际 %q", enc)
		}
		if !bytes.Equal(got, body) {
			t.Fatalf("body 被改动：len %d != %d", len(got), len(body))
		}
	})

	t.Run("开关打开时压缩且可还原", func(t *testing.T) {
		var got []byte
		var enc string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got, _ = io.ReadAll(r.Body)
			enc = r.Header.Get("Content-Encoding")
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		}))
		defer srv.Close()
		c := New()
		c.SetAgentHosts(srv.URL, srv.URL)
		opt := traceOpts()
		opt.Gzip = true
		opt.GzipMinBytes = 256
		c.SetRequestOptions(opt)
		if !c.WouldGzip(body, false) {
			t.Fatal("超过阈值且开关打开，应该压缩")
		}
		if c.WouldGzip(body, true) {
			t.Fatal("DisableGzip 必须压制压缩")
		}
		rc, status, raw, err := c.ChatStreamMeta(context.Background(), testAuth("7000001"), body, ChatMeta{})
		if err != nil {
			t.Fatalf("ChatStreamMeta: %v (status=%d raw=%s)", err, status, raw)
		}
		rc.Close()
		if enc != "gzip" {
			t.Fatalf("Content-Encoding = %q，期望 gzip", enc)
		}
		zr, zerr := gzip.NewReader(bytes.NewReader(got))
		if zerr != nil {
			t.Fatalf("上游收到的不是 gzip：%v", zerr)
		}
		plain, _ := io.ReadAll(zr)
		zr.Close()
		if !bytes.Equal(plain, body) {
			t.Fatalf("解压后与原文不一致：len %d != %d", len(plain), len(body))
		}
	})
}

// F41（S1 侧）：头名三态。空串 = 明确不发，不是「回落默认」。
func TestHeaderNameTriState(t *testing.T) {
	c, _, seen := newTraceClient(t)
	ctx := WithSessionID(withAccount(context.Background(), "7000001"), "sess-1")

	// 1) 空串 = 关停：两个头都不发。
	c.SetRequestOptions(RequestOptions{})
	if c.RequestOpts().SessionHeader != "" || c.RequestOpts().RequestHeader != "" {
		t.Fatal("正常化把空头名救成了默认值")
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.llmBase()+"/balance", nil)
	applyTraceHeaders(req, ctx, c.RequestOpts())
	if got := req.Header.Get(testRequestHeader); got != "" {
		t.Fatalf("头名空串仍发了请求 id %q", got)
	}
	if got := req.Header.Get(testSessionHeader); got != "" {
		t.Fatalf("头名空串仍发了会话头 %q", got)
	}

	// 2) 改名：按配置的名字发。
	c.SetRequestOptions(RequestOptions{SessionHeader: "X-Foo-Session", RequestHeader: "X-Foo-Req"})
	req2, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.llmBase()+"/balance", nil)
	applyTraceHeaders(req2, ctx, c.RequestOpts())
	if got := req2.Header.Get("X-Foo-Req"); got == "" {
		t.Fatal("改名后旧头名有值、新头名没值")
	}
	if got := req2.Header.Get(testRequestHeader); got != "" {
		t.Fatalf("改名后仍发了旧头名 %q", got)
	}
	if got := req2.Header.Get("X-Foo-Session"); got == "" {
		t.Fatal("改名后会话头没发")
	}
	_ = seen
}

// F43（S1 侧）：client.go 里不得出现 noteDialFailure 调用。
//
// 计数唯一真源是 proxy.go 的 DialContext（S2 负责保留唯一调用点）；一旦本包
// 在 do/ChatStreamMeta 里也补一次，单个请求会被记两次失败、账号更快熔断。
// 端到端的「单次 dial 失败只计 1」由 S2 的 TestNoteDialFailureCountsOnce
// （proxy_scope_test.go）覆盖；这里只守 client.go 这一侧不重复计数。
func TestNoteDialFailureOnlyInProxy(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "client.go", nil, 0)
	if err != nil {
		t.Fatalf("解析 client.go 失败：%v", err)
	}
	var calls []int
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel == nil || sel.Sel.Name != "noteDialFailure" {
			return true
		}
		calls = append(calls, int(call.Pos()))
		return true
	})
	if len(calls) != 0 {
		t.Fatalf("client.go 里出现了 %d 处 noteDialFailure 调用，计数唯一真源应在 proxy.go", len(calls))
	}
}
