package upstream

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// tierBTestConn 是只写不读的假连接：writeRequest 的产物全落在缓冲区里，
// 用来逐字节比对请求行与头的顺序、大小写。
type tierBTestConn struct {
	bytes.Buffer
}

func (c *tierBTestConn) Read(p []byte) (int, error)  { return 0, io.EOF }
func (c *tierBTestConn) Write(p []byte) (int, error) { return c.Buffer.Write(p) }
func (c *tierBTestConn) Close() error                { return nil }
func (c *tierBTestConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}
func (c *tierBTestConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2}
}
func (c *tierBTestConn) SetDeadline(t time.Time) error      { return nil }
func (c *tierBTestConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *tierBTestConn) SetWriteDeadline(t time.Time) error { return nil }

// TestTierBWriteRequestBytesExact 锁死「官方字节序」这条契约。
//
// 这个断言是 Tier B 的全部价值所在：头名的大小写、头的先后、Content-Length
// 的位置、空行与 body 的位置，任何一处改动都必须在这里显式体现，否则
// 「以为对齐了」和「真的对齐了」就分不出来了。
func TestTierBWriteRequestBytesExact(t *testing.T) {
	body := []byte(`{}`)
	req, err := http.NewRequest("POST", "https://xiaohuanxiong.com/api/web/llm/v2/chat/completions", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	// 故意按「乱序 + 全小写」写入：正序完全由 officialChatHeaderOrder 决定。
	for _, kv := range [][2]string{
		{"x-client-channel", "official"},
		{"accept", "application/json"},
		{"x-stainless-retry-count", "0"},
		{"user-agent", "AsyncOpenAI/Python 2.8.0"},
		{"x-stainless-lang", "python"},
		{"x-raccoon-session-id", "S"},
		{"authorization", "Bearer T"},
		{"x-raccoon-turn-id", "R"},
		{"x-stainless-package-version", "2.8.0"},
		{"accept-encoding", "gzip, deflate"},
		{"x-stainless-os", "Windows"},
		{"x-raccoon-title", "你好"},
		{"x-stainless-arch", "other:amd64"},
		{"x-raccoon-call-kind", "title_generate"},
		{"x-stainless-runtime", "CPython"},
		{"x-client-name", "@raccoon/office-desktop"},
		{"x-stainless-runtime-version", "3.12.13"},
		{"x-client-platform", "desktop-windows-x64"},
		{"x-stainless-async", "async:asyncio"},
		{"x-client-version", "v1.2.7"},
		{"content-type", "application/json"},
		{"x-stainless-raw-response", "true"},
		{"x-client-os-version", "10.0.19045"},
		{"x-stainless-read-timeout", "1200.0"},
	} {
		req.Header.Set(kv[0], kv[1])
	}

	conn := &tierBTestConn{}
	pool := newTierBPool(nil, nil)
	pc := &tierBConn{key: "k", conn: conn, br: bufio.NewReaderSize(conn, 4096)}
	if err := pool.writeRequest(pc, req, "xiaohuanxiong.com", body); err != nil {
		t.Fatalf("写出失败: %v", err)
	}

	want := "POST /api/web/llm/v2/chat/completions HTTP/1.1\r\n" +
		"Host: xiaohuanxiong.com\r\n" +
		"Accept-Encoding: gzip, deflate\r\n" +
		"Connection: keep-alive\r\n" +
		"Accept: application/json\r\n" +
		"Content-Type: application/json\r\n" +
		"User-Agent: AsyncOpenAI/Python 2.8.0\r\n" +
		"X-Stainless-Lang: python\r\n" +
		"X-Stainless-Package-Version: 2.8.0\r\n" +
		"X-Stainless-OS: Windows\r\n" +
		"X-Stainless-Arch: other:amd64\r\n" +
		"X-Stainless-Runtime: CPython\r\n" +
		"X-Stainless-Runtime-Version: 3.12.13\r\n" +
		"Authorization: Bearer T\r\n" +
		"X-Stainless-Async: async:asyncio\r\n" +
		"X-RACCOON-Session-ID: S\r\n" +
		"X-RACCOON-Turn-ID: R\r\n" +
		"X-RACCOON-Title: 你好\r\n" +
		"X-RACCOON-Call-Kind: title_generate\r\n" +
		"x-client-name: @raccoon/office-desktop\r\n" +
		"x-client-platform: desktop-windows-x64\r\n" +
		"x-client-version: v1.2.7\r\n" +
		"x-client-os-version: 10.0.19045\r\n" +
		"x-client-channel: official\r\n" +
		"X-Stainless-Raw-Response: true\r\n" +
		"x-stainless-retry-count: 0\r\n" +
		"x-stainless-read-timeout: 1200.0\r\n" +
		"Content-Length: 2\r\n" +
		"\r\n" + "{}"
	if got := conn.String(); got != want {
		t.Errorf("请求字节与官方序列不一致\n--- got ---\n%q\n--- want ---\n%q", got, want)
	}
}

// TestTierBWriteRequestDropsCRLF 头值里的换行必须被抹掉：否则用户可控的
// X-RACCOON-Title 能注入任意头甚至第二个请求。
func TestTierBWriteRequestDropsCRLF(t *testing.T) {
	req, _ := http.NewRequest("POST", "https://host.example/chat/completions", strings.NewReader("x"))
	req.Header.Set("X-RACCOON-Title", "a\r\nInjected: 1\r\nb")
	conn := &tierBTestConn{}
	pool := newTierBPool(nil, nil)
	pc := &tierBConn{key: "k", conn: conn, br: bufio.NewReaderSize(conn, 4096)}
	if err := pool.writeRequest(pc, req, "host.example", []byte("x")); err != nil {
		t.Fatalf("写出失败: %v", err)
	}
	out := conn.String()
	if strings.Contains(out, "\r\nInjected:") {
		t.Fatalf("头注入未被阻断:\n%s", out)
	}
	if !strings.Contains(out, "X-RACCOON-Title: a Injected: 1 b\r\n") {
		t.Errorf("换行未被替换成空格:\n%s", out)
	}
}

// testTierBServer 起一个 TLS h1 服务并统计「新建连接数」，用于验证复用。
func testTierBServer(t *testing.T, h http.HandlerFunc) (*httptest.Server, *int32) {
	t.Helper()
	var news int32
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			atomic.AddInt32(&news, 1)
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, &news
}

func testTierBPoolFor(t *testing.T, srv *httptest.Server) *tierBPool {
	t.Helper()
	conf := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	pool := newTierBPool((&net.Dialer{Timeout: 5 * time.Second}).DialContext, conf)
	t.Cleanup(pool.CloseIdleConnections)
	return pool
}

// TestTierBRoundTripAndReuse 一次往返能拿到响应，且第二条请求复用同一条连接。
func TestTierBRoundTripAndReuse(t *testing.T) {
	srv, news := testTierBServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: ok\n\n")
	})
	pool := testTierBPoolFor(t, srv)
	client := &http.Client{Transport: pool}

	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest("POST", srv.URL+"/chat/completions", strings.NewReader(`{"stream":true}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("第 %d 次请求失败: %v", i+1, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("第 %d 次状态 = %d", i+1, resp.StatusCode)
		}
		if !strings.Contains(string(raw), "data: ok") {
			t.Errorf("第 %d 次响应体 = %q", i+1, raw)
		}
		if resp.Proto != "HTTP/1.1" {
			t.Errorf("协议 = %q，期望 HTTP/1.1（Tier B 必须是 h1）", resp.Proto)
		}
	}
	if got := atomic.LoadInt32(news); got != 1 {
		t.Errorf("服务端新建连接数 = %d，期望 1（第二条应复用）", got)
	}
}

// TestTierBStreamIncremental 流式响应必须逐块到达，不能攒到结束才交给上层。
func TestTierBStreamIncremental(t *testing.T) {
	srv, _ := testTierBServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(400 * time.Millisecond)
		_, _ = io.WriteString(w, "data: second\n\n")
		w.(http.Flusher).Flush()
	})
	pool := testTierBPoolFor(t, srv)
	client := &http.Client{Transport: pool}

	start := time.Now()
	req, _ := http.NewRequest("POST", srv.URL+"/chat/completions", strings.NewReader("{}"))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 64)
	n, err := resp.Body.Read(buf)
	if err != nil && err != io.EOF {
		t.Fatalf("读第一块失败: %v", err)
	}
	if !strings.Contains(string(buf[:n]), "first") {
		t.Fatalf("第一块 = %q", buf[:n])
	}
	if elapsed := time.Since(start); elapsed > 350*time.Millisecond {
		t.Errorf("第一块到达耗时 %v，疑似被缓冲到流结束", elapsed)
	}
}

// TestTierBCloseWithoutEOFDiscardsConnection 没读完就 Close 的连接不得复用。
func TestTierBCloseWithoutEOFDiscardsConnection(t *testing.T) {
	srv, news := testTierBServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: a\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(200 * time.Millisecond)
		_, _ = io.WriteString(w, "data: tail\n\n")
	})
	pool := testTierBPoolFor(t, srv)
	client := &http.Client{Transport: pool}

	req, _ := http.NewRequest("POST", srv.URL+"/chat/completions", strings.NewReader("{}"))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("第一次请求失败: %v", err)
	}
	_ = resp.Body.Close() // 没读到 EOF

	req2, _ := http.NewRequest("POST", srv.URL+"/chat/completions", strings.NewReader("{}"))
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("第二次请求失败: %v", err)
	}
	_ = resp2.Body.Close()

	if got := atomic.LoadInt32(news); got < 2 {
		t.Errorf("服务端新建连接数 = %d，期望 >=2（未读完的连接不能复用）", got)
	}
}

// TestDegradeShapeLadder 降级走阶梯：full 先降到 http，而不是一步退回 off。
func TestDegradeShapeLadder(t *testing.T) {
	c := New()
	c.SetRequestOptions(RequestOptions{Shape: ShapeFull})
	if got := c.EffectiveShape("uid-A"); got != ShapeFull {
		t.Fatalf("前置失配: %q", got)
	}
	c.DegradeShape("uid-A")
	if got := c.EffectiveShape("uid-A"); got != ShapeHTTP {
		t.Errorf("full 首次降级 = %q，期望 http（保住头集合）", got)
	}
	c.DegradeShape("uid-A")
	if got := c.EffectiveShape("uid-A"); got != ShapeOff {
		t.Errorf("http 再次降级 = %q，期望 off", got)
	}
	// 降级只影响命中的账号。
	if got := c.EffectiveShape("uid-B"); got != ShapeFull {
		t.Errorf("未命中账号被牵连: %q", got)
	}
}

// TestEffectiveShapeIgnoresAggressiveDegrade 降级表里若存了比配置更激进的档
// （理论上不该出现），也不能把请求抬到更高档。
func TestEffectiveShapeIgnoresAggressiveDegrade(t *testing.T) {
	c := New()
	c.SetRequestOptions(RequestOptions{Shape: ShapeHTTP})
	c.shapeMu.Lock()
	if c.shapeDegraded == nil {
		c.shapeDegraded = map[string]shapeDegrade{}
	}
	c.shapeDegraded["uid-A"] = shapeDegrade{shape: ShapeFull, until: time.Now().Add(time.Minute)}
	c.shapeMu.Unlock()
	if got := c.EffectiveShape("uid-A"); got != ShapeHTTP {
		t.Errorf("= %q，期望 http（降级档更激进时不得抬档）", got)
	}
}

// TestTierBEndToEndFullShape full 档走完整 ChatStreamMeta 链路：自写 h1
// 传输层能发出请求、能拿到流式响应，且头集合与档位一致。
//
// 这里断言的是「Tier B 确实被启用」（池被创建），而不是「服务端看到的协议是
// h1」——httptest 的明文服务本就不支持 h2c，那个断言不能区分两档。
func TestTierBEndToEndFullShape(t *testing.T) {
	c, probe, _ := officialClient(t, nil)
	c.SetRequestOptions(RequestOptions{
		SessionHeader: DefaultSessionHeader,
		RequestHeader: DefaultRequestHeader,
		Shape:         ShapeFull,
	})
	err, status, _ := chatCall(t, c, nil, "uid-tierb", []byte(`{"model":"m","stream":true}`), ChatMeta{})
	if err != nil {
		t.Fatalf("对话失败: %v", err)
	}
	if status != 200 {
		t.Fatalf("status = %d，期望 200", status)
	}

	c.tbMu.Lock()
	pools := len(c.tbPools)
	c.tbMu.Unlock()
	if pools == 0 {
		t.Fatalf("full 档未创建 Tier B 连接池（说明没有走自写 h1 传输层）")
	}

	h, _, path := probe.snapshot()
	if path != "/chat/completions" {
		t.Errorf("path = %q，期望 /chat/completions（SetAgentHosts 已把基址换成 httptest）", path)
	}
	wantHeader(t, h, "User-Agent", OfficialChatUserAgent)
	wantHeader(t, h, "Accept-Encoding", OfficialChatAcceptEncoding)
	wantHeader(t, h, "Accept", OfficialChatAccept)
}

// TestTierBOnlyInFullShape http / off 档不得启用 Tier B。
func TestTierBOnlyInFullShape(t *testing.T) {
	for _, shape := range []Shape{ShapeOff, ShapeHTTP} {
		c, _, _ := officialClient(t, nil)
		c.SetRequestOptions(RequestOptions{
			SessionHeader: DefaultSessionHeader,
			RequestHeader: DefaultRequestHeader,
			Shape:         shape,
		})
		if err, status, _ := chatCall(t, c, nil, "uid-x", []byte(`{"model":"m","stream":true}`), ChatMeta{}); err != nil || status != 200 {
			t.Fatalf("shape=%s 对话失败: err=%v status=%d", shape, err, status)
		}
		c.tbMu.Lock()
		pools := len(c.tbPools)
		c.tbMu.Unlock()
		if pools != 0 {
			t.Errorf("shape=%s 不应启用 Tier B，实际建了 %d 个池", shape, pools)
		}
	}
}

// TestTierBPoolDroppedOnProxyChange 代理配置热更新必须整池作废。
//
// 池的 dial 闭包捕获了建池那一刻的代理配置（模板、凭据、出口身份）。不清池，
// 面板上切了出口而 full 档还走旧隧道——这类偏差只能从出口 IP 看出来，
// 日志里没有任何痕迹，所以要用测试钉住。
func TestTierBPoolDroppedOnProxyChange(t *testing.T) {
	c := New()
	c.SetRequestOptions(RequestOptions{Shape: ShapeFull})

	pool := newTierBPool(func(context.Context, string, string) (net.Conn, error) {
		return &tierBTestConn{}, nil
	}, nil)
	clientSide, serverSide := net.Pipe()
	pc := &tierBConn{key: "http://x:80", conn: clientSide, br: bufio.NewReaderSize(clientSide, 16)}
	pool.put(pc)

	c.tbMu.Lock()
	c.tbPools = map[string]*tierBPool{"direct": pool}
	c.tbMu.Unlock()

	c.SetProxy(ProxyConfig{Enabled: true, Template: "socks5://u:p@127.0.0.1:1080"})

	c.tbMu.Lock()
	n := len(c.tbPools)
	c.tbMu.Unlock()
	if n != 0 {
		t.Errorf("SetProxy 后 Tier B 池数 = %d，期望 0（旧出口必须作废）", n)
	}

	pool.mu.Lock()
	closed := pool.closed
	idle := 0
	for _, list := range pool.idle {
		idle += len(list)
	}
	pool.mu.Unlock()
	if !closed {
		t.Error("旧池未被标记作废：作废前在飞的请求归还连接时会进死池")
	}
	if idle != 0 {
		t.Errorf("旧池仍有 %d 条空闲连接", idle)
	}

	// 对端读到 EOF 才说明连接真的被关了，而不只是从 map 里摘掉。
	_ = serverSide.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := serverSide.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("旧池连接未关闭：对端 Read err = %v，期望 io.EOF", err)
	}
	_ = serverSide.Close()
}

// TestTierBGetSkipIdleAfterWriteFailure 写失败后的重试必须直接新建连接。
//
// 第一次写失败通常意味着池里整批连接都死了（对端重启、出口换了）。重试若
// 再从池里挑一条，第二次机会很可能又打在坏连接上，白丢一次请求。
func TestTierBGetSkipIdleAfterWriteFailure(t *testing.T) {
	var dials int32
	pool := newTierBPool(func(context.Context, string, string) (net.Conn, error) {
		atomic.AddInt32(&dials, 1)
		return &tierBTestConn{}, nil
	}, nil)

	idleConn := &tierBTestConn{}
	pool.put(&tierBConn{key: "http://h:80", conn: idleConn, br: bufio.NewReaderSize(idleConn, 16)})

	_, reused, err := pool.get(context.Background(), "http://h:80", "h:80", false, true)
	if err != nil {
		t.Fatalf("取连接失败: %v", err)
	}
	if reused {
		t.Error("skipIdle 仍复用了池内连接")
	}
	if got := atomic.LoadInt32(&dials); got != 1 {
		t.Errorf("新建连接次数 = %d，期望 1", got)
	}

	pool.mu.Lock()
	left := len(pool.idle["http://h:80"])
	pool.mu.Unlock()
	if left != 1 {
		t.Errorf("池内剩余连接 = %d，期望 1（skipIdle 不应消费池）", left)
	}
}

// TestTierBBodyDiscardedOnConnectionClose 服务端要求关连接时，读完不得归还池。
//
// 归还进去的连接下次探活必然判死，白付一次 Peek；更要紧的是这种「看起来能用」
// 的池状态会掩盖出口侧的真实变化。
func TestTierBBodyDiscardedOnConnectionClose(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	pool := newTierBPool(func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}, nil)
	client := &http.Client{Transport: pool}

	resp, err := client.Post(srv.URL+"/chat/completions", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	body, rerr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if rerr != nil {
		t.Fatalf("读响应失败: %v", rerr)
	}
	if len(body) == 0 {
		t.Fatal("响应体为空")
	}
	if !resp.Close {
		t.Fatal("前置失配：ReadResponse 未把 resp.Close 置真（断言就失效了）")
	}

	pool.mu.Lock()
	idle := 0
	for _, list := range pool.idle {
		idle += len(list)
	}
	pool.mu.Unlock()
	if idle != 0 {
		t.Errorf("Connection: close 的响应把 %d 条连接归还了池", idle)
	}
}

// TestSetProxyUnchangedKeepsTierBPool 代理配置没变时不得丢池。
//
// 反方向也要钉住：dropTierBPools 是无条件重建连接，挂在每次面板保存上
// 会让 full 档凭空抖动，所以「没变就不动」这一点必须有测试。
func TestSetProxyUnchangedKeepsTierBPool(t *testing.T) {
	cfg := ProxyConfig{Enabled: true, Template: "socks5://u:p@127.0.0.1:1080"}
	c := New()
	c.SetProxy(cfg)

	pool := newTierBPool(nil, nil)
	c.tbMu.Lock()
	c.tbPools = map[string]*tierBPool{"direct": pool}
	c.tbMu.Unlock()

	c.SetProxy(cfg)

	c.tbMu.Lock()
	n := len(c.tbPools)
	c.tbMu.Unlock()
	if n != 1 {
		t.Errorf("配置未变却丢了池：池数 = %d，期望 1", n)
	}
	pool.mu.Lock()
	closed := pool.closed
	pool.mu.Unlock()
	if closed {
		t.Error("配置未变却把池作废了")
	}
}

// TestTierBEndToEndBytesExact 用裸 socket 抓网关实际写出的字节。
//
// 与 TestTierBWriteRequestBytesExact 的分工：那条测 writeRequest 纯函数，
// 这条测「ChatStreamMeta → 线上字节」整条链路。中间任何一处（静态头、
// 动态 id 头、shape 分支）把顺序或大小写改掉，只有这里能发现——走 httptest
// 服务端会把请求解析成 map，顺序信息在那一刻就丢了。
func TestTierBEndToEndBytesExact(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	type shot struct {
		head string
		err  error
	}
	got := make(chan shot, 1)
	go func() {
		conn, aerr := ln.Accept()
		if aerr != nil {
			got <- shot{err: aerr}
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		br := bufio.NewReader(conn)
		var headBuf bytes.Buffer
		for {
			line, lerr := br.ReadString('\n')
			if lerr != nil {
				got <- shot{err: lerr}
				return
			}
			headBuf.WriteString(line)
			if line == "\r\n" {
				break
			}
		}
		head := headBuf.String()
		length := 0
		for _, line := range strings.Split(head, "\r\n") {
			if len(line) > 15 && strings.EqualFold(line[:15], "content-length:") {
				length, _ = strconv.Atoi(strings.TrimSpace(line[15:]))
			}
		}
		if length > 0 {
			if _, berr := io.CopyN(io.Discard, br, int64(length)); berr != nil {
				got <- shot{err: berr}
				return
			}
		}
		got <- shot{head: head}

		sse := "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
			"data: {\"id\":\"c1\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: [DONE]\n\n"
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream; charset=utf-8\r\nTransfer-Encoding: chunked\r\n\r\n")
		for _, part := range []string{sse, ""} {
			_, _ = fmt.Fprintf(conn, "%x\r\n%s\r\n", len(part), part)
		}
	}()

	base := "http://" + ln.Addr().String() + "/api/web/llm/v2"
	c := New()
	c.SetAgentHosts(base, base)
	c.SetRequestOptions(RequestOptions{
		SessionHeader: DefaultSessionHeader,
		RequestHeader: DefaultRequestHeader,
		Shape:         ShapeFull,
	})

	if callErr, status, _ := chatCall(t, c, nil, "uid-bytes", []byte(`{"model":"m","stream":true}`), ChatMeta{TurnTitle: "标题"}); callErr != nil || status != 200 {
		t.Fatalf("对话失败: err=%v status=%d", callErr, status)
	}

	var head string
	select {
	case s := <-got:
		if s.err != nil {
			t.Fatalf("抓原始字节失败: %v", s.err)
		}
		head = s.head
	case <-time.After(5 * time.Second):
		t.Fatal("5s 内没抓到请求字节")
	}

	lines := strings.Split(strings.TrimSuffix(head, "\r\n\r\n"), "\r\n")
	if len(lines) < 2 {
		t.Fatalf("抓到的请求过短: %q", head)
	}
	if lines[0] != "POST /api/web/llm/v2/chat/completions HTTP/1.1" {
		t.Errorf("请求行 = %q", lines[0])
	}
	if lines[1] != "Host: "+ln.Addr().String() {
		t.Errorf("第 2 行 = %q，期望 Host 紧跟请求行", lines[1])
	}

	// 期望的头名序列 = 官方表序里「本次请求真的有值」的那些，最后补 Content-Length。
	want := make([]string, 0, len(officialChatHeaderOrder)+1)
	for _, name := range officialChatHeaderOrder {
		switch name {
		case "X-RACCOON-Call-Kind":
			// 主对话不发 Call-Kind：这是官方行为，不是缺失。
			continue
		case "X-RACCOON-Session-ID":
			// 本次 ctx 没有会话键，applyTraceHeaders 不补会话头。
			// 会话头本身的形态由 client_trace_test.go 覆盖。
			continue
		}
		want = append(want, name)
	}
	want = append(want, "Content-Length")

	if len(lines) != len(want)+2 {
		t.Fatalf("头行数 = %d，期望 %d\n实际:\n%s", len(lines), len(want)+2, head)
	}
	for i, name := range want {
		line := lines[i+2]
		if !strings.HasPrefix(line, name+": ") {
			t.Errorf("第 %d 个头 = %q，期望以 %q 开头（大小写与位置都是契约）\n实际:\n%s",
				i+1, line, name+": ", head)
		}
	}

	// 这三项单独断，它们最容易在重构时被「顺手规范化」掉。
	if !strings.Contains(head, "\r\nX-Stainless-Lang: python\r\n") {
		t.Error("X-Stainless-Lang 的大小写被改掉了")
	}
	if !strings.Contains(head, "\r\nx-stainless-retry-count: 0\r\n") {
		t.Error("x-stainless-retry-count 被规范化成了大写")
	}
	if !strings.Contains(head, "\r\nX-RACCOON-Title: 标题\r\n") {
		t.Error("X-RACCOON-Title 未按原文发出")
	}
	if !strings.Contains(head, "\r\nConnection: keep-alive\r\n") {
		t.Error("Connection: keep-alive 未补发")
	}
}

// TestTierBBodyReadAfterRelease 归还连接后再读必须是 EOF。
//
// 连接归还后可能立刻被下一条请求复用，此时若还能从底层读，就会读到别人的
// 响应字节——这是最难排查的一类串流 bug。
func TestTierBBodyReadAfterRelease(t *testing.T) {
	pool := newTierBPool(nil, nil)
	conn := &tierBTestConn{}
	b := &tierBBody{
		rc:   io.NopCloser(strings.NewReader("")),
		pc:   &tierBConn{key: "k", conn: conn, br: bufio.NewReaderSize(conn, 16)},
		pool: pool,
	}
	if _, err := b.Read(make([]byte, 4)); !errors.Is(err, io.EOF) {
		t.Fatalf("首次读 err = %v，期望 EOF", err)
	}

	// 归还之后再往底层塞数据：任何字节读出来都说明守卫失效。
	b.rc = io.NopCloser(strings.NewReader("LEAK"))
	n, err := b.Read(make([]byte, 4))
	if n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("release 后读到 %d 字节 err=%v，期望 0 / EOF", n, err)
	}
}
