package upstream

// Tier B：把对话请求按官方 box-agent 的原始字节序列发出。
//
// 为什么必须自写 RoundTripper：net/http 写出时对所有头名做
// textproto.CanonicalMIMEHeaderKey 规范化（官方同时存在 X-Stainless-Lang 与
// x-stainless-retry-count 两种写法），而 http.Header 是 map、发送顺序按字母序。
// 官方那套「Stainless -> Authorization -> X-RACCOON-* -> x-client-* -> retry/timeout」
// 的字节序列在标准库里无法表达，只能自己写请求行与头。
//
// 但响应解析不重写：请求字节自己写，响应交给 http.ReadResponse 解析。
// chunked / SSE / Content-Length 仍由标准库处理，流式读取语义与改动前一致。

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// officialChatHeaderOrder 是官方抓包里对话请求的头顺序，逐字节照抄。
//
// Host 由请求行区带出、Content-Length 官方排在最后，两者都不在这张表里。
// 表里出现但 req.Header 没有的头是否发送由 officialHeaderDefaults 决定：
// 官方每条都带 Connection: keep-alive，而 Go 的上层代码从不显式设置它
// （标准 transport 自己管），所以这里必须补一个默认值。
var officialChatHeaderOrder = []string{
	"Accept-Encoding",
	"Connection",
	"Accept",
	"Content-Type",
	"User-Agent",
	"X-Stainless-Lang",
	"X-Stainless-Package-Version",
	"X-Stainless-OS",
	"X-Stainless-Arch",
	"X-Stainless-Runtime",
	"X-Stainless-Runtime-Version",
	"Authorization",
	"X-Stainless-Async",
	"X-RACCOON-Session-ID",
	"X-RACCOON-Turn-ID",
	"X-RACCOON-Title",
	"X-RACCOON-Call-Kind",
	"x-client-name",
	"x-client-platform",
	"x-client-version",
	"x-client-os-version",
	"x-client-channel",
	"X-Stainless-Raw-Response",
	"x-stainless-retry-count",
	"x-stainless-read-timeout",
}

// officialHeaderDefaults：表内头在 req.Header 里缺失时的兜底值。
//
// 只给 Connection 一个默认值：其余头缺失说明上层没设，硬补会伪造出
// 「有头无值」的假象，宁可少发。
var officialHeaderDefaults = map[string]string{
	"Connection": "keep-alive",
}

const (
	tierBDialTimeout    = 30 * time.Second
	tierBHandshakeTime  = 20 * time.Second
	tierBWriteTimeout   = 30 * time.Second
	tierBDefaultIdle    = 90 * time.Second
	tierBMaxIdlePerHost = 8
	tierBMaxBodyBytes   = 64 << 20
)

// errTierBPoolClosed 表示池已被代理配置热更新作废，调用方应让标准传输接手。
var errTierBPoolClosed = errors.New("tierb: 连接池已作废")

// tierBConn 是一条已建立（含 TLS）的 h1 长连接。
//
// br 必须在整个连接生命周期里复用：http.ReadResponse 会把响应体之后可能
// 残留的字节留在 bufio 里，换新 Reader 会把这些字节丢掉。
type tierBConn struct {
	key      string
	conn     net.Conn
	br       *bufio.Reader
	lastUsed time.Time
}

func (pc *tierBConn) close() {
	if pc != nil && pc.conn != nil {
		_ = pc.conn.Close()
	}
}

// alive 判断空闲连接是否还能用。
//
// 上游 nginx 会在 keepalive_timeout 之后静默关闭连接，池里躺着的连接看起来
// 永远可用，不探测就会在真正要发请求时才发现写不进去。这里用 1ms 读超时
// Peek：超时=活着且没数据；EOF/错误=已关闭；意外有数据说明连接状态不明，
// 一并丢弃。
func (pc *tierBConn) alive() bool {
	if pc == nil || pc.conn == nil {
		return false
	}
	if err := pc.conn.SetReadDeadline(time.Now().Add(time.Millisecond)); err != nil {
		return false
	}
	_, err := pc.br.Peek(1)
	_ = pc.conn.SetReadDeadline(time.Time{})
	if err == nil {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return false
}

// tierBPool 是一条出口身份专属的 h1 连接池 + 原始字节写出器。
//
// 按身份分池是必须的：不同账号走不同 SOCKS5 隧道，连接不能跨身份复用。
// 同一身份内按 scheme://addr 分桶，与标准 transport 的键粒度一致。
type tierBPool struct {
	dial          func(ctx context.Context, network, addr string) (net.Conn, error)
	tlsConfig     *tls.Config
	headerTimeout time.Duration
	idleTimeout   time.Duration
	maxIdle       int

	// closed 之后整池作废：代理配置热切换会丢掉池对象，但在飞请求还可能
	// 拿着旧 pc 往回 put。没有这个标记，那些连接会进一个再也没人取的池，
	// 既不会关闭也不会被回收（fd 泄漏）。
	closed bool

	mu   sync.Mutex
	idle map[string][]*tierBConn
}

func newTierBPool(dial func(ctx context.Context, network, addr string) (net.Conn, error), tlsConfig *tls.Config) *tierBPool {
	return &tierBPool{
		dial:        dial,
		tlsConfig:   tlsConfig,
		idleTimeout: tierBDefaultIdle,
		maxIdle:     tierBMaxIdlePerHost,
		idle:        map[string][]*tierBConn{},
	}
}

// SetHeaderTimeout 让热改超时对 Tier B 生效（标准 transport 走
// ResponseHeaderTimeout 字段，这里没有那个字段）。
func (p *tierBPool) SetHeaderTimeout(d time.Duration) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.headerTimeout = d
	p.mu.Unlock()
}

// ResponseHeaderTimeout 与 *http.Transport 同名，便于 SetTimeouts 统一处理。
func (p *tierBPool) ResponseHeaderTimeout() time.Duration {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.headerTimeout
}

// CloseIdleConnections 与 *http.Transport 同名：配置热切换时清掉旧出口连接。
func (p *tierBPool) CloseIdleConnections() {
	if p == nil {
		return
	}
	p.mu.Lock()
	idle := p.idle
	p.idle = map[string][]*tierBConn{}
	p.mu.Unlock()
	for _, list := range idle {
		for _, pc := range list {
			pc.close()
		}
	}
}

// CloseAll 作废整池：关掉空闲连接并拒绝后续复用。
//
// 为什么不能只清空闲列表：池里的 dial 闭包捕获了建池那一刻的代理配置
// （模板、凭据、出口身份）。代理配置热更新后如果继续用这个池，full 档会
// 一直走旧隧道——面板显示已切换、实际出站还是老出口，这类问题很难从日志看出来。
func (p *tierBPool) CloseAll() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	idle := p.idle
	p.idle = map[string][]*tierBConn{}
	p.mu.Unlock()
	for _, list := range idle {
		for _, pc := range list {
			pc.close()
		}
	}
}

// RoundTrip 实现 http.RoundTripper。
//
// 只有在「复用连接写请求失败」时才重试一次：那种情况下对端已关闭连接、
// 我们的请求字节一个都没被处理，重试是安全的。写成功但读响应失败绝不
// 重试——对话不是幂等操作，双发会凭空多一次计费与一条并发流。
func (p *tierBPool) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil {
		return nil, errors.New("tierb: 请求缺少 URL")
	}
	scheme := req.URL.Scheme
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("tierb: 不支持的协议 %q", scheme)
	}
	body, err := tierBReadBody(req)
	if err != nil {
		return nil, err
	}
	addr := tierBDialAddr(req.URL)
	key := scheme + "://" + addr
	hostHeader := tierBHostHeader(req.URL)

	var lastErr error
	// skipIdle：复用连接写失败说明池里可能整批都是死的（对端重启过、出口换过），
	// 重试必须直接新建，再从池里挑一条只会把第二次机会也浪费在坏连接上。
	skipIdle := false
	for attempt := 0; attempt < 2; attempt++ {
		pc, reused, gerr := p.get(req.Context(), key, addr, scheme == "https", skipIdle)
		if gerr != nil {
			return nil, gerr
		}
		if werr := p.writeRequest(pc, req, hostHeader, body); werr != nil {
			pc.close()
			lastErr = werr
			if reused {
				skipIdle = true
				continue
			}
			return nil, werr
		}
		p.mu.Lock()
		headerTimeout := p.headerTimeout
		p.mu.Unlock()
		if headerTimeout > 0 {
			_ = pc.conn.SetReadDeadline(time.Now().Add(headerTimeout))
		}
		resp, rerr := http.ReadResponse(pc.br, req)
		if rerr != nil {
			pc.close()
			return nil, rerr
		}
		// 响应头已到：清掉读超时，否则一条长 SSE 流会在 headerTimeout
		// 之后被底层连接掐断。流内空闲由上层 newIdleBody 看门狗负责。
		_ = pc.conn.SetReadDeadline(time.Time{})
		resp.Request = req
		body := &tierBBody{rc: resp.Body, pc: pc, pool: p}
		if resp.Close {
			// 服务端要求关连接（Connection: close）。读完就关，不能归还池：
			// 归还进去的那条连接下次探活必然判死，白付一次 Peek 往返。
			body.pool = nil
		}
		resp.Body = body
		return resp, nil
	}
	if lastErr == nil {
		lastErr = errors.New("tierb: 连接不可用")
	}
	return nil, lastErr
}

// writeRequest 把请求按官方字节序写进连接。
//
// 顺序 = 请求行 -> Host -> 官方头表（按表序、按官方大小写）-> 表外头（按名排序）
// -> Content-Length -> 空行 -> body。
func (p *tierBPool) writeRequest(pc *tierBConn, req *http.Request, hostHeader string, body []byte) error {
	if pc == nil || pc.conn == nil {
		return errors.New("tierb: 连接为空")
	}
	if err := pc.conn.SetWriteDeadline(time.Now().Add(tierBWriteTimeout)); err != nil {
		return err
	}
	bw := bufio.NewWriterSize(pc.conn, 4096)
	uri := req.URL.RequestURI()
	if uri == "" {
		uri = "/"
	}
	if _, err := fmt.Fprintf(bw, "%s %s HTTP/1.1\r\n", req.Method, uri); err != nil {
		return err
	}
	// Host 必须紧跟在请求行之后：官方抓包里它就是这个位置。
	if _, err := bw.WriteString("Host: " + hostHeader + "\r\n"); err != nil {
		return err
	}

	sent := make(map[string]struct{}, len(officialChatHeaderOrder)+4)
	for _, name := range officialChatHeaderOrder {
		value := tierBHeaderValue(req.Header, name)
		if value == "" {
			value = officialHeaderDefaults[name]
		}
		if value == "" {
			continue
		}
		if _, err := bw.WriteString(name + ": " + value + "\r\n"); err != nil {
			return err
		}
		sent[textproto.CanonicalMIMEHeaderKey(name)] = struct{}{}
	}

	// 表外头也要发：丢掉它们等于让上层设置的头静默消失。
	// 按名排序是为了让字节序列可复现——map 遍历是随机的，同一请求两次
	// 落盘不一致就没法做逐字节比对了。
	extra := make([]string, 0, len(req.Header))
	for name := range req.Header {
		canon := textproto.CanonicalMIMEHeaderKey(name)
		if _, ok := sent[canon]; ok {
			continue
		}
		if canon == "Host" || canon == "Content-Length" || canon == "Transfer-Encoding" {
			continue
		}
		if len(req.Header[name]) == 0 {
			continue
		}
		extra = append(extra, name)
	}
	sort.Strings(extra)
	for _, name := range extra {
		if _, err := bw.WriteString(name + ": " + tierBHeaderSafe(req.Header[name][0]) + "\r\n"); err != nil {
			return err
		}
	}

	// Content-Length 官方排在最后一个头。
	if len(body) > 0 || req.ContentLength != 0 {
		if _, err := fmt.Fprintf(bw, "Content-Length: %d\r\n", len(body)); err != nil {
			return err
		}
	}
	if _, err := bw.WriteString("\r\n"); err != nil {
		return err
	}
	if len(body) > 0 {
		if _, err := bw.Write(body); err != nil {
			return err
		}
	}
	return bw.Flush()
}

// get 从池里取一条可用连接，否则新建。skipIdle 为真时跳过池，强制新建。
func (p *tierBPool) get(ctx context.Context, key, addr string, useTLS, skipIdle bool) (*tierBConn, bool, error) {
	for !skipIdle {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, false, errTierBPoolClosed
		}
		list := p.idle[key]
		var pc *tierBConn
		idleTimeout := p.idleTimeout
		for len(list) > 0 {
			candidate := list[len(list)-1]
			list = list[:len(list)-1]
			if idleTimeout > 0 && time.Since(candidate.lastUsed) > idleTimeout {
				candidate.close()
				continue
			}
			pc = candidate
			break
		}
		p.idle[key] = list
		p.mu.Unlock()

		if pc == nil {
			break
		}
		if pc.alive() {
			return pc, true, nil
		}
		pc.close()
	}

	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return nil, false, errTierBPoolClosed
	}

	raw, err := p.dial(ctx, "tcp", addr)
	if err != nil {
		return nil, false, err
	}
	if useTLS {
		conf := p.tlsConfig
		if conf == nil {
			conf = &tls.Config{}
		}
		conf = conf.Clone()
		if conf.ServerName == "" {
			conf.ServerName = tierBHostOnly(addr)
		}
		// 官方 box-agent 是 h1：ALPN 只报 http/1.1，既避免协商到 h2，
		// 又把连接层的版本压成与官方同一形态。
		conf.NextProtos = []string{"http/1.1"}
		tconn := tls.Client(raw, conf)
		if err := tconn.SetDeadline(time.Now().Add(tierBHandshakeTime)); err != nil {
			_ = raw.Close()
			return nil, false, err
		}
		if err := tconn.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, false, err
		}
		_ = tconn.SetDeadline(time.Time{})
		raw = tconn
	}
	return &tierBConn{key: key, conn: raw, br: bufio.NewReaderSize(raw, 4096), lastUsed: time.Now()}, false, nil
}

// put 归还连接；超额、池已作废时直接关掉。
func (p *tierBPool) put(pc *tierBConn) {
	if p == nil || pc == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		pc.close()
		return
	}
	list := p.idle[pc.key]
	if p.maxIdle > 0 && len(list) >= p.maxIdle {
		p.mu.Unlock()
		pc.close()
		return
	}
	pc.lastUsed = time.Now()
	p.idle[pc.key] = append(list, pc)
	p.mu.Unlock()
}

// tierBBody 把「响应体读完就归还连接」这件事绑在读取路径上。
//
// 没读完就 Close 的连接一律不复用：半截响应里剩下的字节会污染下一条请求
// 的响应解析（表现成下一条请求拿到上一条的尾巴）。
type tierBBody struct {
	rc     io.ReadCloser
	pc     *tierBConn
	pool   *tierBPool
	closed bool
}

func (b *tierBBody) Read(p []byte) (int, error) {
	if b.closed {
		// 连接已归还或已关闭：再读会读到复用后的别人响应，必须在这里挡住。
		// 标准库 body 在 EOF 后自己也会返回 EOF，但这条路径不能靠它兜。
		return 0, io.EOF
	}
	n, err := b.rc.Read(p)
	if err == io.EOF {
		b.release()
	}
	return n, err
}

func (b *tierBBody) Close() error {
	if !b.closed {
		b.closed = true
		// 先关底层连接：chunked body 的 Close 会尝试 drain 剩余字节，
		// 对一条还没结束的 SSE 流会一直等到超时。
		b.pc.close()
	}
	return b.rc.Close()
}

func (b *tierBBody) release() {
	if b.closed {
		return
	}
	b.closed = true
	if b.pool == nil {
		// 服务端要求关连接（Connection: close）或池已作废：读完即关。
		b.pc.close()
		return
	}
	b.pool.put(b.pc)
}

// tierBReadBody 取出请求体字节并关闭原 body（RoundTripper 的约定）。
func tierBReadBody(req *http.Request) ([]byte, error) {
	if req.Body == nil || req.Body == http.NoBody {
		return nil, nil
	}
	if req.GetBody != nil {
		rc, err := req.GetBody()
		if err != nil {
			_ = req.Body.Close()
			return nil, err
		}
		defer rc.Close()
		_ = req.Body.Close()
		body, rerr := io.ReadAll(io.LimitReader(rc, tierBMaxBodyBytes+1))
		if rerr != nil {
			return nil, rerr
		}
		if len(body) > tierBMaxBodyBytes {
			return nil, fmt.Errorf("tierb: 请求体超过 %d 字节", tierBMaxBodyBytes)
		}
		return body, nil
	}
	defer req.Body.Close()
	body, err := io.ReadAll(io.LimitReader(req.Body, tierBMaxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > tierBMaxBodyBytes {
		return nil, fmt.Errorf("tierb: 请求体超过 %d 字节", tierBMaxBodyBytes)
	}
	return body, nil
}

// tierBHeaderValue 按官方写法取头值（Go 存储时已规范化键名，取值无差别）。
func tierBHeaderValue(h http.Header, name string) string {
	if h == nil {
		return ""
	}
	if v := h[textproto.CanonicalMIMEHeaderKey(name)]; len(v) > 0 {
		return tierBHeaderSafe(v[0])
	}
	return ""
}

// tierBHeaderSafe 去掉头值里的 CR/LF。
//
// 头值会直接拼进请求行，一旦带上换行就等于让调用方（含用户可控的
// X-RACCOON-Title）注入任意头甚至第二个请求。
func tierBHeaderSafe(v string) string {
	if !strings.ContainsAny(v, "\r\n") {
		return v
	}
	// 先匹配 \r\n 再匹配单个 \r / \n：Replacer 优先最长匹配，这样一对
	// CRLF 只留一个空格，避免「a␍␊b」变成三个空格。
	r := strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")
	return r.Replace(v)
}

func tierBDialAddr(u *url.URL) string {
	if u.Port() == "" {
		if u.Scheme == "https" {
			return u.Host + ":443"
		}
		return u.Host + ":80"
	}
	return u.Host
}

func tierBHostHeader(u *url.URL) string {
	if u.Port() != "" && !(u.Scheme == "https" && u.Port() == "443") && !(u.Scheme == "http" && u.Port() == "80") {
		return u.Host
	}
	return u.Hostname()
}

func tierBHostOnly(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// tierBClient 取（并缓存）某出口身份专属的 Tier B 客户端。
//
// 返回 nil 表示取不到可用出口，调用方应保持原来的 client、不要升级到 Tier B：
// 形状一致是加分项，发不出去是硬故障，两者不能混。
//
// 按出口身份分池（而不是按账号）与 transportFor 的键口径一致：代理用户名模板
// 可能把多个账号映射到同一个身份，那些账号本来就共用一条隧道。
func (c *Client) tierBClient(ctx context.Context, rawURL string) *http.Client {
	uid := accountUID(ctx)
	directDial := (&net.Dialer{Timeout: tierBDialTimeout, KeepAlive: 30 * time.Second}).DialContext
	dial := directDial
	identity := "direct"

	if c.proxy != nil && c.proxy.usableFor(uid, rawURL) {
		proxyDialer, err := c.proxy.dialerFor(uid)
		if err != nil {
			// 拨号器建不出来（配置残缺）：这一条请求退回标准传输，
			// 但仍按官方头集合发（形状档没变），不算降级。
			log.Printf("WARN: [tierb] uid=%s 取拨号器失败，本条请求用标准传输: %v", uid, err)
		} else {
			cfg := c.proxy.snapshot()
			pinned := c.proxy.identityFor(uid)
			identity = "proxy:" + pinned
			dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, derr := c.proxy.dialFor(ctx, proxyDialer, cfg, network, addr)
				if derr != nil {
					// 与标准 transport 一致的包装：出口不可用和账号有问题必须能区分，
					// 上层据此回落直连而不是罚号。
					return nil, &proxyDialError{uid: pinned, addr: addr, err: derr}
				}
				return conn, nil
			}
		}
	}

	c.tbMu.Lock()
	if c.tbPools == nil {
		c.tbPools = map[string]*tierBPool{}
	}
	pool, ok := c.tbPools[identity]
	if !ok {
		pool = newTierBPool(dial, nil)
		pool.SetHeaderTimeout(c.HeaderTimeout())
		c.tbPools[identity] = pool
	}
	c.tbMu.Unlock()
	return &http.Client{Transport: pool}
}

// CloseTierBIdleConnections 丢掉全部 Tier B 空闲连接（配置热切换时用）。
//
// 只清空闲、保留池对象：超时之类的改动继续沿用同一批拨号闭包是对的。
// 代理配置改了就不同了——那时必须整池作废，见 dropTierBPools。
func (c *Client) CloseTierBIdleConnections() {
	c.tbMu.Lock()
	pools := make([]*tierBPool, 0, len(c.tbPools))
	for _, p := range c.tbPools {
		pools = append(pools, p)
	}
	c.tbMu.Unlock()
	for _, p := range pools {
		p.CloseIdleConnections()
	}
}

// dropTierBPools 作废全部 Tier B 池。
//
// 为什么必须整池丢：池里的 dial 闭包捕获了建池那一刻的代理配置快照
// （模板、凭据、出口身份）。代理配置热更新后若继续复用该池，full 档会一直
// 走旧隧道——面板显示已切到新出口、日志里也看不出异常，只有出口 IP 对不上。
func (c *Client) dropTierBPools() {
	c.tbMu.Lock()
	pools := make([]*tierBPool, 0, len(c.tbPools))
	for _, p := range c.tbPools {
		pools = append(pools, p)
	}
	c.tbPools = nil
	c.tbMu.Unlock()
	for _, p := range pools {
		p.CloseAll()
	}
}
