package upstream

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// wireProbe 记录上游实际收到的请求头/协议/路径。
//
// 加锁是因为并发用例里多个请求会同时打进来：不加锁时 -race 会报竞争，而无 race 的
// 普通跑法会把「头对不对」的断言变成随机结果。
type wireProbe struct {
	mu     sync.Mutex
	header http.Header
	proto  string
	path   string
}

func (p *wireProbe) snapshot() (http.Header, string, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.header.Clone(), p.proto, p.path
}

// officialClient 起 httptest 上游并把 llm 基址指过去；respond 为 nil 时回一帧正常 SSE。
func officialClient(t *testing.T, respond http.HandlerFunc) (*Client, *wireProbe, *url.URL) {
	t.Helper()
	probe := &wireProbe{}
	if respond == nil {
		respond = func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probe.mu.Lock()
		probe.header = r.Header.Clone()
		probe.proto = r.Proto
		probe.path = r.URL.Path
		probe.mu.Unlock()
		respond(w, r)
	}))
	t.Cleanup(srv.Close)
	base, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("解析 httptest 地址 %q: %v", srv.URL, err)
	}
	c := New()
	c.SetAgentHosts(srv.URL, srv.URL)
	return c, probe, base
}

// chatCall 发一次对话并耗尽/关闭响应流；错误原样返回，断言方拿得到 status 与 raw。
func chatCall(t *testing.T, c *Client, ctx context.Context, uid string, payload []byte, meta ChatMeta) (error, int, []byte) {
	t.Helper()
	if ctx == nil {
		ctx = context.Background()
	}
	stream, status, raw, err := c.ChatStreamMeta(ctx, testAuth(uid), payload, meta)
	if stream != nil {
		_, _ = io.Copy(io.Discard, stream)
		_ = stream.Close()
	}
	return err, status, raw
}

func headerDump(h http.Header) string {
	names := make([]string, 0, len(h))
	for name := range h {
		names = append(names, name)
	}
	sort.Strings(names)
	var sb strings.Builder
	for i, name := range names {
		if i > 0 {
			sb.WriteString("; ")
		}
		fmt.Fprintf(&sb, "%s=%q", name, h.Get(name))
	}
	if sb.Len() == 0 {
		return "(无头)"
	}
	return sb.String()
}

func wantHeader(t *testing.T, h http.Header, name, want string) {
	t.Helper()
	if got := h.Get(name); got != want {
		t.Errorf("%s = %q，期望 %q\n实际头集合: %s", name, got, want, headerDump(h))
	}
}

func wantNoHeader(t *testing.T, h http.Header, name string) {
	t.Helper()
	if got := h.Get(name); got != "" {
		t.Errorf("%s 不该出现，实际 %q\n实际头集合: %s", name, got, headerDump(h))
	}
}

// TestParseShapeNormalizes 覆盖 ""/空白/大小写/未知值：全部收敛到三档之一。
func TestParseShapeNormalizes(t *testing.T) {
	cases := []struct {
		raw  string
		want Shape
	}{
		{"", ShapeOff},
		{"OFF ", ShapeOff},
		{" off", ShapeOff},
		{"HTTP", ShapeHTTP},
		{" http ", ShapeHTTP},
		{"full", ShapeFull},
		{"FULL", ShapeFull},
		{"bogus", ShapeOff},
		{"h1", ShapeOff},
	}
	for _, tc := range cases {
		if got := ParseShape(tc.raw); got != tc.want {
			t.Errorf("ParseShape(%q) = %q，期望 %q", tc.raw, got, tc.want)
		}
	}
	// 未归一的值不能算合法：EffectiveShape 依赖这一点兜住脏配置。
	if Shape("").Valid() || Shape("h1").Valid() {
		t.Errorf("非法档位被判为合法：%q/%q", "", "h1")
	}
}

// TestOfficialShapeOffKeepsLegacyHeaders off 档必须逐项保留旧行为——它是唯一的回滚档。
func TestOfficialShapeOffKeepsLegacyHeaders(t *testing.T) {
	c, probe, _ := officialClient(t, nil)
	c.SetRequestOptions(RequestOptions{
		SessionHeader: DefaultSessionHeader, RequestHeader: DefaultRequestHeader,
		Shape: ShapeOff,
	})
	ctx := WithSessionID(context.Background(), "sess-off")
	if err, status, raw := chatCall(t, c, ctx, "7000201", []byte(`{"model":"m","stream":true}`), ChatMeta{}); err != nil {
		t.Fatalf("off 档对话失败: %v (status=%d raw=%s)", err, status, raw)
	}
	seen, _, _ := probe.snapshot()

	wantHeader(t, seen, "Accept", "*/*")
	wantHeader(t, seen, "Accept-Encoding", "identity")
	if got := seen.Get("Cache-Control"); got != "no-cache" {
		t.Errorf("off 档 Cache-Control = %q，期望 no-cache（旧行为）\n实际头集合: %s", got, headerDump(seen))
	}
	ua := seen.Get("User-Agent")
	if ua == "" || ua == OfficialChatUserAgent {
		t.Errorf("off 档 UA = %q，应保持网关自己的 UA 而非官方值\n实际头集合: %s", ua, headerDump(seen))
	}
	if seen.Get(DefaultRequestHeader) == "" {
		t.Errorf("off 档缺 %s\n实际头集合: %s", DefaultRequestHeader, headerDump(seen))
	}
	if got, want := seen.Get(DefaultSessionHeader), DeriveSessionUUID("7000201", "sess-off"); got != want {
		t.Errorf("off 档 %s = %q，期望 %q", DefaultSessionHeader, got, want)
	}
	for name := range seen {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-stainless-") {
			t.Errorf("off 档出现官方指纹头 %s\n实际头集合: %s", name, headerDump(seen))
		}
	}
	wantNoHeader(t, seen, OfficialChatSessionHeader)
	wantNoHeader(t, seen, OfficialChatTurnHeader)
}

// TestOfficialChatHeadersFullSet http 档：11 项静态头 + 三个被覆写的固定项 + 会话/请求 id。
func TestOfficialChatHeadersFullSet(t *testing.T) {
	c, probe, _ := officialClient(t, nil)
	c.SetRequestOptions(RequestOptions{
		SessionHeader: DefaultSessionHeader, RequestHeader: DefaultRequestHeader,
		Shape: ShapeHTTP,
	})
	ctx := WithSessionID(context.Background(), "sess-http")
	if err, status, raw := chatCall(t, c, ctx, "7000301", []byte(`{"model":"m","stream":true}`), ChatMeta{TurnTitle: "t"}); err != nil {
		t.Fatalf("http 档对话失败: %v (status=%d raw=%s)", err, status, raw)
	}
	seen, _, _ := probe.snapshot()

	for _, header := range officialStaticChatHeaders {
		wantHeader(t, seen, header.Name, header.Value)
	}
	wantHeader(t, seen, "Accept", OfficialChatAccept)
	wantHeader(t, seen, "Accept-Encoding", OfficialChatAcceptEncoding)
	wantHeader(t, seen, "User-Agent", OfficialChatUserAgent)
	wantHeader(t, seen, "x-client-version", DefaultClientVersion)
	wantHeader(t, seen, "x-client-os-version", "10.0.19045")
	// Cache-Control 是本期唯一的「多发项」：旧代码每请求都发，官方 26 项里没有。
	wantNoHeader(t, seen, "Cache-Control")

	for _, name := range []string{OfficialChatSessionHeader, OfficialChatTurnHeader} {
		value := seen.Get(name)
		if len(value) != 36 {
			t.Errorf("%s = %q，期望 36 字符 UUID\n实际头集合: %s", name, value, headerDump(seen))
			continue
		}
		if value[14] != '4' {
			t.Errorf("%s = %q 不是 v4 UUID\n实际头集合: %s", name, value, headerDump(seen))
		}
	}
	if got, want := seen.Get(OfficialChatSessionHeader), DeriveSessionUUID("7000301", "sess-http"); got != want {
		t.Errorf("%s = %q，期望派生值 %q", OfficialChatSessionHeader, got, want)
	}
	// 旧名必须消失：两个同时出现等于自报「网关 + 官方双身份」。
	wantNoHeader(t, seen, DefaultSessionHeader)
	wantNoHeader(t, seen, DefaultRequestHeader)
}

// TestChatTraceHeaderNamesTriState 头名映射只对「默认名 + 官方档」生效。
func TestChatTraceHeaderNamesTriState(t *testing.T) {
	defOpt := RequestOptions{SessionHeader: DefaultSessionHeader, RequestHeader: DefaultRequestHeader}
	issue := func(shape Shape, opt RequestOptions) http.Header {
		req, err := http.NewRequest(http.MethodPost, "http://example.invalid/chat/completions", nil)
		if err != nil {
			t.Fatalf("构造请求: %v", err)
		}
		ctx := withAccount(WithSessionID(context.Background(), "sess-x"), "7000401")
		applyTraceHeaders(req, ctx, chatTraceOpt(shape, opt))
		return req.Header
	}

	off := issue(ShapeOff, defOpt)
	if off.Get(DefaultSessionHeader) == "" || off.Get(DefaultRequestHeader) == "" {
		t.Errorf("off 档默认名未发出: %s", headerDump(off))
	}
	wantNoHeader(t, off, OfficialChatSessionHeader)

	official := issue(ShapeHTTP, defOpt)
	if official.Get(OfficialChatSessionHeader) == "" || official.Get(OfficialChatTurnHeader) == "" {
		t.Errorf("http 档未映射成官方名: %s", headerDump(official))
	}
	wantNoHeader(t, official, DefaultSessionHeader)

	// 空串是运维关停开关的唯一载体：映射成官方名等于让关停失效。
	blank := issue(ShapeHTTP, RequestOptions{})
	if len(blank) != 0 {
		t.Errorf("http 档 + 空头名仍有头: %s", headerDump(blank))
	}

	custom := issue(ShapeHTTP, RequestOptions{SessionHeader: "X-Custom-Sess", RequestHeader: "X-Custom-Req"})
	if custom.Get("X-Custom-Sess") == "" || custom.Get("X-Custom-Req") == "" {
		t.Errorf("自定义头名被改写: %s", headerDump(custom))
	}
	wantNoHeader(t, custom, OfficialChatSessionHeader)
}

// TestMainChatOmitsCallKind 主对话不该带旁路接口的 X-RACCOON-Call-Kind。
func TestMainChatOmitsCallKind(t *testing.T) {
	c, probe, _ := officialClient(t, nil)
	c.SetRequestOptions(RequestOptions{
		SessionHeader: DefaultSessionHeader, RequestHeader: DefaultRequestHeader,
		Shape: ShapeFull,
	})
	if err, status, raw := chatCall(t, c, nil, "7000501", []byte(`{"model":"m","stream":true}`), ChatMeta{}); err != nil {
		t.Fatalf("full 档对话失败: %v (status=%d raw=%s)", err, status, raw)
	}
	seen, _, _ := probe.snapshot()
	for name := range seen {
		if strings.Contains(strings.ToLower(name), "call-kind") {
			t.Errorf("主对话出现旁路头 %s\n实际头集合: %s", name, headerDump(seen))
		}
	}
}

// TestDecodeChatBodyGzipDeflate 五种编码一行表：三种可解、两种原样。
func TestDecodeChatBodyGzipDeflate(t *testing.T) {
	payload := []byte("hello wire: 形状对齐的响应体")
	cases := []struct {
		encoding string
		wantSame bool // true = 不解压，原字节透传
	}{
		{encoding: "gzip"},
		{encoding: "deflate"},     // zlib 包装
		{encoding: "deflate-raw"}, // 裸 deflate（测试内部标记）
		{encoding: "identity", wantSame: true},
		{encoding: "br", wantSame: true}, // 未知编码
	}
	for _, tc := range cases {
		t.Run(tc.encoding, func(t *testing.T) {
			wireEncoding := tc.encoding
			if wireEncoding == "deflate-raw" {
				wireEncoding = "deflate"
			}
			raw := encodeFixtureBody(t, payload, tc.encoding)
			spy := &closeSpy{Reader: bytes.NewReader(raw)}
			got := decodeChatBody(spy, wireEncoding)
			if got == nil {
				t.Fatalf("decodeChatBody 返回 nil")
			}
			decoded, err := io.ReadAll(got)
			if err != nil {
				t.Fatalf("读解压结果: %v", err)
			}
			want := payload
			if tc.wantSame {
				want = raw
			}
			if !bytes.Equal(decoded, want) {
				t.Errorf("%s 解码 = %q，期望 %q", tc.encoding, decoded, want)
			}
			if err := got.Close(); err != nil {
				t.Errorf("关闭解码流: %v", err)
			}
			if !spy.closed {
				t.Errorf("%s 解码后未关闭原 body：连接会悬在池里", tc.encoding)
			}
		})
	}
}

// TestDecodeChatBodySniffsGzipWithoutHeader 无头但字节是 gzip 魔数时也必须解。
func TestDecodeChatBodySniffsGzipWithoutHeader(t *testing.T) {
	payload := []byte(`{"ok":true,"why":"中间层剥掉了 Content-Encoding"}`)
	raw := encodeFixtureBody(t, payload, "gzip")
	if !bytes.HasPrefix(raw, []byte{0x1f, 0x8b}) {
		t.Fatalf("夹具不是 gzip 魔数: %x", raw[:2])
	}
	decoded, err := io.ReadAll(decodeChatBody(&closeSpy{Reader: bytes.NewReader(raw)}, ""))
	if err != nil {
		t.Fatalf("嗅探解码: %v", err)
	}
	if !bytes.Equal(decoded, payload) {
		t.Errorf("嗅探结果 = %q，期望 %q", decoded, payload)
	}
	// 明文（不以魔数开头）必须原样返回，不能被吞掉。
	plain := []byte("plain body")
	got, err := io.ReadAll(decodeChatBody(&closeSpy{Reader: bytes.NewReader(plain)}, ""))
	if err != nil || !bytes.Equal(got, plain) {
		t.Errorf("明文误判：got=%q err=%v", got, err)
	}
}

// TestDegradeShapeOn200109 命中 200109 后该账号回落 off，别的账号不受牵连。
func TestDegradeShapeOn200109(t *testing.T) {
	errorFrame := `data: {"error":{"code":200109,"message":"检测到异常调用或非官方客户端访问"}}` + "\n\n"
	c, _, _ := officialClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, errorFrame)
	})
	c.SetRequestOptions(RequestOptions{
		SessionHeader: DefaultSessionHeader, RequestHeader: DefaultRequestHeader,
		Shape: ShapeHTTP,
	})
	if got := c.EffectiveShape("uid-A"); got != ShapeHTTP {
		t.Fatalf("前置失配：EffectiveShape = %q，期望 http", got)
	}
	err, _, _ := chatCall(t, c, nil, "uid-A", []byte(`{"model":"m","stream":true}`), ChatMeta{})
	if err == nil {
		t.Fatalf("首帧 200109 未返回错误")
	}
	if code := CodeOf(err); code != 200109 {
		t.Errorf("CodeOf(err) = %d，期望 200109（错误=%v）", code, err)
	}
	if got := c.EffectiveShape("uid-A"); got != ShapeOff {
		t.Errorf("命中 200109 的账号 EffectiveShape = %q，期望 off", got)
	}
	if got := c.EffectiveShape("uid-B"); got != ShapeHTTP {
		t.Errorf("未命中的账号被牵连：EffectiveShape = %q，期望 http", got)
	}
}

// TestDegradeShapeTTL 降级只粘 30 分钟：过期即恢复，且顺带清表。
func TestDegradeShapeTTL(t *testing.T) {
	c := New()
	c.SetRequestOptions(RequestOptions{Shape: ShapeHTTP})
	c.DegradeShape("uid-A")
	if got := c.EffectiveShape("uid-A"); got != ShapeOff {
		t.Fatalf("刚降级后 = %q，期望 off", got)
	}
	c.shapeMu.Lock()
	c.shapeDegraded["uid-A"] = shapeDegrade{shape: ShapeOff, until: time.Now().Add(-time.Minute)}
	c.shapeMu.Unlock()
	if got := c.EffectiveShape("uid-A"); got != ShapeHTTP {
		t.Errorf("TTL 过期后 = %q，期望 http", got)
	}
	c.shapeMu.Lock()
	left := len(c.shapeDegraded)
	c.shapeMu.Unlock()
	if left != 0 {
		t.Errorf("过期条目未清除，表里还剩 %d 条", left)
	}
}

// TestSetRequestOptionsResetsDegrade 换档是人的决定，旧降级不得覆盖它。
func TestSetRequestOptionsResetsDegrade(t *testing.T) {
	c := New()
	c.SetRequestOptions(RequestOptions{Shape: ShapeHTTP})
	c.DegradeShape("uid-A")
	if got := c.EffectiveShape("uid-A"); got != ShapeOff {
		t.Fatalf("前置失配：= %q，期望 off", got)
	}
	c.SetRequestOptions(RequestOptions{Shape: ShapeHTTP})
	if got := c.EffectiveShape("uid-A"); got != ShapeHTTP {
		t.Errorf("SetRequestOptions 后 = %q，期望 http（降级表应被清空）", got)
	}
}

// TestShapeCaptureWritesJSONL 一行、与官方 capture.jsonl 同构、凭证已脱敏。
//
// 契约 §2.1 要求 body 带 omitempty，而 §5 又要求「包含 capture.jsonl 全部 11 个键名」；
// 未开正文时 body 键必然缺席——这里按 §2.1 的线格式断言其余 10 键，并在开启正文的
// 用例里补齐第 11 键（差异已在交付报告里登记）。
func TestShapeCaptureWritesJSONL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wire.jsonl")
	c, probe, base := officialClient(t, nil)
	c.SetRequestOptions(RequestOptions{
		SessionHeader: DefaultSessionHeader, RequestHeader: DefaultRequestHeader,
		Shape: ShapeHTTP, GzipMinBytes: 1 << 20,
	})
	c.SetShapeCapture(ShapeCapture{Enabled: true, Path: path})

	payload := []byte(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	ctx := WithTraceID(WithSessionID(context.Background(), "sess-cap"), "tr-a-1")
	if err, status, raw := chatCall(t, c, ctx, "7000801", payload, ChatMeta{}); err != nil {
		t.Fatalf("对话失败: %v (status=%d raw=%s)", err, status, raw)
	}
	c.SetShapeCapture(ShapeCapture{}) // 停写并抽干队列

	shots := readShots(t, path)
	if len(shots) != 1 {
		t.Fatalf("落盘 %d 行，期望 1 行\n内容: %s", len(shots), readFile(t, path))
	}
	shot := shots[0]
	for _, key := range []string{
		"ts", "http_version", "method", "scheme", "host", "port", "path",
		"headers", "body_len", "body_sha256", "body_keys", "body_scalars",
		"status", "resp_headers", "trace_id", "auth_tag",
	} {
		if _, ok := shot[key]; !ok {
			t.Errorf("缺少键 %q（实际键: %v）", key, sortedKeys(shot))
		}
	}
	if _, ok := shot["body"]; ok {
		t.Errorf("默认档不该落正文，但出现了 body 键")
	}

	seen, proto, reqPath := probe.snapshot()
	wantHeader(t, seen, "x-client-os-version", "10.0.19045")
	if got := seen.Get("Authorization"); got == "" {
		t.Fatalf("上游没收到 Authorization")
	}
	if reqPath != ChatPath {
		t.Errorf("上游路径 = %q，期望 %q", reqPath, ChatPath)
	}
	if got := fmt.Sprint(shot["http_version"]); got != proto {
		t.Errorf("http_version = %q，服务端看到 %q", got, proto)
	}
	if got := fmt.Sprint(shot["method"]); got != http.MethodPost {
		t.Errorf("method = %q，期望 POST", got)
	}
	if got := fmt.Sprint(shot["scheme"]); got != base.Scheme {
		t.Errorf("scheme = %q，期望 %q", got, base.Scheme)
	}
	if got := fmt.Sprint(shot["host"]); got != base.Hostname() {
		t.Errorf("host = %q，期望 %q", got, base.Hostname())
	}
	wantPort, _ := strconv.Atoi(base.Port())
	if got, _ := shot["port"].(float64); int(got) != wantPort {
		t.Errorf("port = %v，期望 %d", shot["port"], wantPort)
	}
	if got := fmt.Sprint(shot["status"]); got != "200" {
		t.Errorf("status = %q，期望 200", got)
	}
	if got := fmt.Sprint(shot["trace_id"]); got != "tr-a-1" {
		t.Errorf("trace_id = %q，期望 tr-a-1", got)
	}
	if got := fmt.Sprint(shot["auth_tag"]); len(got) != 8 {
		t.Errorf("auth_tag = %q，期望 8 位摘要", got)
	}
	if got := len(fmt.Sprint(shot["body_sha256"])); got != 64 {
		t.Errorf("body_sha256 长度 = %d，期望 64", got)
	}
	if got, _ := shot["body_len"].(float64); int(got) != len(payload) {
		t.Errorf("body_len = %v，期望 %d", shot["body_len"], len(payload))
	}
	keys, _ := shot["body_keys"].([]any)
	if len(keys) == 0 {
		t.Errorf("body_keys 为空，期望含 model/stream/messages")
	}

	headers := shotHeaderMap(t, shot)
	if got := headers["Authorization"]; got != "Bearer <REDACTED>" {
		t.Errorf("Authorization = %q，期望 Bearer <REDACTED>（实际头: %v）", got, headers)
	}
	if _, ok := headers["Host"]; !ok {
		t.Errorf("落盘缺合成项 Host（实际头: %v）", headers)
	}
	if got := headers["Content-Length"]; got != strconv.Itoa(len(payload)) {
		t.Errorf("Content-Length = %q，期望 %d（实际头: %v）", got, len(payload), headers)
	}
	if headers["User-Agent"] != OfficialChatUserAgent {
		t.Errorf("落盘 UA = %q，期望官方值（实际头: %v）", headers["User-Agent"], headers)
	}
}

// TestShapeCaptureBodyEnabled 显式开启取证时才落原文，且必须是合法 JSON。
func TestShapeCaptureBodyEnabled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	c, _, _ := officialClient(t, nil)
	c.SetRequestOptions(RequestOptions{Shape: ShapeOff, GzipMinBytes: 1 << 20})
	c.SetShapeCapture(ShapeCapture{Enabled: true, Path: path, Body: true})

	payload := []byte(`{"model":"m","stream":true,"pad":"正文取证"}`)
	if err, status, raw := chatCall(t, c, nil, "7000901", payload, ChatMeta{}); err != nil {
		t.Fatalf("对话失败: %v (status=%d raw=%s)", err, status, raw)
	}
	c.SetShapeCapture(ShapeCapture{})

	shots := readShots(t, path)
	if len(shots) != 1 {
		t.Fatalf("落盘 %d 行，期望 1 行", len(shots))
	}
	body, _ := shots[0]["body"].(string)
	if body != string(payload) {
		t.Errorf("body = %q，期望原文 %q", body, payload)
	}
	if !json.Valid([]byte(body)) {
		t.Errorf("落盘 body 不是合法 JSON: %q", body)
	}
}

// TestShapeCaptureBodyIsPlaintext 请求体 gzip 上线时，落盘仍取明文（否则 diff 全是乱码）。
func TestShapeCaptureBodyIsPlaintext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	c, probe, _ := officialClient(t, nil)
	c.SetRequestOptions(RequestOptions{Shape: ShapeOff, Gzip: true, GzipMinBytes: 1})
	c.SetShapeCapture(ShapeCapture{Enabled: true, Path: path, Body: true})

	pad := strings.Repeat("压缩后的字节不该出现在落盘里。", 200)
	payload := []byte(`{"model":"m","stream":true,"pad":"` + pad + `"}`)
	if !c.WouldGzip(payload, false) {
		t.Fatalf("夹具没触发压缩，用例失去意义（body=%d 字节）", len(payload))
	}
	if err, status, raw := chatCall(t, c, nil, "7001001", payload, ChatMeta{}); err != nil {
		t.Fatalf("对话失败: %v (status=%d raw=%s)", err, status, raw)
	}
	c.SetShapeCapture(ShapeCapture{})

	seen, _, _ := probe.snapshot()
	if got := seen.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("线上 Content-Encoding = %q，期望 gzip（实际头: %s）", got, headerDump(seen))
	}
	shots := readShots(t, path)
	if len(shots) != 1 {
		t.Fatalf("落盘 %d 行，期望 1 行", len(shots))
	}
	body, _ := shots[0]["body"].(string)
	if body != string(payload) {
		t.Errorf("落盘 body 不是明文：前 40 字节 %q", clipBytes(body, 40))
	}
	sum := sha256.Sum256(payload)
	if got := fmt.Sprint(shots[0]["body_sha256"]); got != hex.EncodeToString(sum[:]) {
		t.Errorf("body_sha256 = %q，期望明文摘要 %q", got, hex.EncodeToString(sum[:]))
	}
	if got, _ := shots[0]["body_len"].(float64); int(got) != len(payload) {
		t.Errorf("body_len = %v，期望明文长度 %d", shots[0]["body_len"], len(payload))
	}
}

// TestShapeCaptureRecordsRealProto http_version 必须来自响应而非硬编码。
func TestShapeCaptureRecordsRealProto(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	c, probe, _ := officialClient(t, nil)
	c.SetRequestOptions(RequestOptions{Shape: ShapeOff})
	c.SetShapeCapture(ShapeCapture{Enabled: true, Path: path})
	if err, status, raw := chatCall(t, c, nil, "7001101", []byte(`{"model":"m","stream":true}`), ChatMeta{}); err != nil {
		t.Fatalf("对话失败: %v (status=%d raw=%s)", err, status, raw)
	}
	c.SetShapeCapture(ShapeCapture{})

	_, proto, _ := probe.snapshot()
	shots := readShots(t, path)
	if len(shots) != 1 {
		t.Fatalf("落盘 %d 行，期望 1 行", len(shots))
	}
	if got := fmt.Sprint(shots[0]["http_version"]); got != proto {
		t.Errorf("http_version = %q，服务端看到的协议 %q", got, proto)
	}
	if proto == "" {
		t.Errorf("服务端协议为空，用例无效")
	}
}

// TestShapeCaptureConcurrentNoLossNoBlock 并发下不丢、不阻塞：lines+dropped==总数。
func TestShapeCaptureConcurrentNoLossNoBlock(t *testing.T) {
	const workers, rounds = 50, 4
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	c, _, _ := officialClient(t, nil)
	c.SetRequestOptions(RequestOptions{Shape: ShapeOff})
	c.SetShapeCapture(ShapeCapture{Enabled: true, Path: path})
	rec, _ := c.wireRecorder()
	if rec == nil {
		t.Fatalf("落盘器未建立")
	}

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(worker int) {
			defer wg.Done()
			uid := fmt.Sprintf("70012%02d", worker)
			for j := 0; j < rounds; j++ {
				err, status, raw := chatCall(t, c, nil, uid, []byte(`{"model":"m","stream":true}`), ChatMeta{})
				if err != nil {
					t.Errorf("并发对话失败: %v (status=%d raw=%s)", err, status, raw)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	c.SetShapeCapture(ShapeCapture{})

	lines := len(readShots(t, path))
	if total := int64(lines) + rec.Dropped(); total != workers*rounds {
		t.Errorf("lines(%d)+dropped(%d) = %d，期望 %d（落盘少了说明投递被静默吞掉）",
			lines, rec.Dropped(), total, workers*rounds)
	}
}

// TestSetShapeCaptureWhileInflight 在飞时切换 recorder 不得 panic，两边文件都仍是合法 JSONL。
func TestSetShapeCaptureWhileInflight(t *testing.T) {
	dir := t.TempDir()
	first, second := filepath.Join(dir, "a.jsonl"), filepath.Join(dir, "b.jsonl")
	c, _, _ := officialClient(t, nil)
	c.SetRequestOptions(RequestOptions{Shape: ShapeOff})
	c.SetShapeCapture(ShapeCapture{Enabled: true, Path: first})

	var wg sync.WaitGroup
	wg.Add(20)
	for i := 0; i < 20; i++ {
		go func(worker int) {
			defer wg.Done()
			uid := fmt.Sprintf("70013%02d", worker)
			// 20 轮翻档与 20 个请求交错：切换时必然有请求正在 record。
			chatCall(t, c, nil, uid, []byte(`{"model":"m","stream":true}`), ChatMeta{})
		}(i)
	}
	for i := 0; i < 20; i++ {
		if i%2 == 0 {
			c.SetShapeCapture(ShapeCapture{Enabled: true, Path: second})
		} else {
			c.SetShapeCapture(ShapeCapture{Enabled: true, Path: first})
		}
	}
	wg.Wait()
	c.SetShapeCapture(ShapeCapture{})

	for _, path := range []string{first, second} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("切换后文件不可用 %s: %v", path, err)
			continue
		}
		for i, shot := range readShots(t, path) {
			if len(shot) == 0 {
				t.Errorf("%s 第 %d 行不是合法 JSON 对象", path, i+1)
			}
		}
	}
}

// TestShapeCaptureDisabledIsNoop 关停态既不建文件也不投递。
func TestShapeCaptureDisabledIsNoop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	c, _, _ := officialClient(t, nil)
	c.SetRequestOptions(RequestOptions{Shape: ShapeOff})
	c.SetShapeCapture(ShapeCapture{Enabled: false, Path: path})
	if rec, _ := c.wireRecorder(); rec != nil {
		t.Fatalf("关停态仍建立了落盘器")
	}
	if err, status, raw := chatCall(t, c, nil, "7001401", []byte(`{"model":"m","stream":true}`), ChatMeta{}); err != nil {
		t.Fatalf("对话失败: %v (status=%d raw=%s)", err, status, raw)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("关停态仍创建了文件 %s（err=%v）", path, err)
	}
}

// TestShapeCaptureCreatesDir 目录不存在时自动创建并写入。
func TestShapeCaptureCreatesDir(t *testing.T) {
	root := filepath.Join(t.TempDir(), "nested", "deeper")
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("前置条件不成立：目录已存在 %s", root)
	}
	path := filepath.Join(root, "wire.jsonl")
	c, _, _ := officialClient(t, nil)
	c.SetRequestOptions(RequestOptions{Shape: ShapeOff})
	c.SetShapeCapture(ShapeCapture{Enabled: true, Path: path})
	if err, status, raw := chatCall(t, c, nil, "7001501", []byte(`{"model":"m","stream":true}`), ChatMeta{}); err != nil {
		t.Fatalf("对话失败: %v (status=%d raw=%s)", err, status, raw)
	}
	c.SetShapeCapture(ShapeCapture{})
	if lines := len(readShots(t, path)); lines != 1 {
		t.Errorf("落盘 %d 行，期望 1 行（目录应被自动创建）", lines)
	}
}

// TestDevinteVersion 契约 §5 以此名登记 device_test.go:60 的版本断言（名字原样保留）。
func TestDevinteVersion(t *testing.T) {
	if DefaultClientVersion != "v1.2.7" {
		t.Errorf("DefaultClientVersion = %q，期望 v1.2.7", DefaultClientVersion)
	}
	c := New()
	if got := c.clientIDHeaders()["x-client-version"]; got != DefaultClientVersion {
		t.Errorf("设备/旁路头 X-Client-Version = %q，期望 %q", got, DefaultClientVersion)
	}
}

// TestDefaultClientVersionIsV127 出站客户端版本必须与 1.2.7 客户端一致。
func TestDefaultClientVersionIsV127(t *testing.T) {
	if got := DefaultClientVersion; got != "v1.2.7" {
		t.Fatalf("DefaultClientVersion = %q，期望 v1.2.7", got)
	}
}

// ---- 夹具与读取助手 ----

// closeSpy 记录 Close 是否真的落到原 body 上。
type closeSpy struct {
	io.Reader
	closed bool
}

func (s *closeSpy) Close() error {
	s.closed = true
	return nil
}

// encodeFixtureBody 按测试内部标记造出对应编码的字节（"deflate" = zlib，"deflate-raw" = 裸 flate）。
func encodeFixtureBody(t *testing.T, payload []byte, encoding string) []byte {
	t.Helper()
	var buf bytes.Buffer
	switch encoding {
	case "gzip":
		zw := gzip.NewWriter(&buf)
		if _, err := zw.Write(payload); err != nil {
			t.Fatalf("gzip 压缩: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("gzip 收尾: %v", err)
		}
	case "deflate":
		zw := zlib.NewWriter(&buf)
		if _, err := zw.Write(payload); err != nil {
			t.Fatalf("zlib 压缩: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("zlib 收尾: %v", err)
		}
	case "deflate-raw":
		fw, err := flate.NewWriter(&buf, flate.DefaultCompression)
		if err != nil {
			t.Fatalf("flate 初始化: %v", err)
		}
		if _, err := fw.Write(payload); err != nil {
			t.Fatalf("flate 压缩: %v", err)
		}
		if err := fw.Close(); err != nil {
			t.Fatalf("flate 收尾: %v", err)
		}
	default:
		return append([]byte(nil), payload...)
	}
	return buf.Bytes()
}

// readShots 读 JSONL 落盘文件；解析失败直接失败（落盘格式坏了等于观测失效）。
func readShots(t *testing.T, path string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("读落盘文件 %s: %v", path, err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	shots := make([]map[string]any, 0, len(lines))
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var shot map[string]any
		if err := json.Unmarshal([]byte(line), &shot); err != nil {
			t.Fatalf("%s 第 %d 行不是合法 JSON: %v\n行内容: %s", path, i+1, err, line)
		}
		shots = append(shots, shot)
	}
	return shots
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(raw)
}

// shotHeaderMap 把落盘的 [][2]string 头列表摊成 map（同名取第一项）。
func shotHeaderMap(t *testing.T, shot map[string]any) map[string]string {
	t.Helper()
	raw, ok := shot["headers"].([]any)
	if !ok {
		t.Fatalf("headers 字段缺失或类型不对: %v", shot["headers"])
	}
	out := make(map[string]string, len(raw))
	for _, item := range raw {
		pair, ok := item.([]any)
		if !ok || len(pair) != 2 {
			t.Fatalf("headers 项不是二元组: %v", item)
		}
		name, _ := pair[0].(string)
		value, _ := pair[1].(string)
		if _, seen := out[name]; seen {
			continue
		}
		out[name] = value
	}
	return out
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func clipBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
