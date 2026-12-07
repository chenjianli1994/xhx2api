// official.go 复刻官方对话客户端的出站形状（Tier A），并给出本轮唯一的观测面：
// 把网关实际发出的对话请求按与官方取证同结构的 JSONL 落盘，供 diff 脚本对差集。
//
// 为什么形状要按档位而非常时开启：官方形状本身也是一次性变更，一旦上游按它判
// 「非官方」就没有第二套退路；保留 off 档等于保留回滚开关，降级按账号粘性记忆，
// 借力既有换号/重试自然生效，handler 零改动。
package upstream

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Shape 是对话路径出站形状的档位。
type Shape string

const (
	// ShapeOff 保持网关改造前的头集合（唯一的回滚档）。
	ShapeOff Shape = "off"
	// ShapeHTTP 复刻官方 Tier A 头集合。本期 h1 不在范围内，走 h2。
	ShapeHTTP Shape = "http"
	// ShapeFull 预留 Tier A + h1；本期语义等同 ShapeHTTP。
	ShapeFull Shape = "full"
)

// String 让日志与配置错误文案直接可用。
func (s Shape) String() string { return string(s) }

// Valid 报告档位是否在允许集合内（"" 不算合法：空值是「未配置」）。
func (s Shape) Valid() bool {
	switch s {
	case ShapeOff, ShapeHTTP, ShapeFull:
		return true
	}
	return false
}

// ParseShape 把配置值归一成档位：trim + lower，"" 与未知值一律 off。
//
// 未知值兜成 off 而不是报错：env 是在 config.validate 之后注入的，validate 看不到
// 它；此处若放行未知值，EffectiveShape 会返回一个既非 off 也非 http 的档位，
// 两个 if 都判 false，出站形状静默变成「半官方」。
func ParseShape(v string) Shape {
	switch Shape(strings.ToLower(strings.TrimSpace(v))) {
	case ShapeOff:
		return ShapeOff
	case ShapeHTTP:
		return ShapeHTTP
	case ShapeFull:
		return ShapeFull
	}
	return ShapeOff
}

// officialShape 报告这一档是否需要复刻官方头集合（full 本期等同 http）。
func officialShape(s Shape) bool { return s == ShapeHTTP || s == ShapeFull }

// 官方对话请求的固定项（值逐字节抄自 capture.jsonl）。
const (
	OfficialChatUserAgent      = "AsyncOpenAI/Python 2.8.0"
	OfficialChatSessionHeader  = "X-RACCOON-Session-ID"
	OfficialChatTurnHeader     = "X-RACCOON-Turn-ID"
	OfficialChatAccept         = "application/json"
	OfficialChatAcceptEncoding = "gzip, deflate"
	// DefaultClientOSVersion 复用设备绑定同款系统版本，避免两个出口对同一台机器
	// 报出不同的 Windows build（那本身就是一致性检测的抓手）。
	DefaultClientOSVersion = deviceBindOSVersion

	// shapeDegradeTTL 是账号级降级的粘性时长：短于一次人工排查，长于一轮限流窗口。
	shapeDegradeTTL = 30 * time.Minute

	// codeNonOfficialClient 是「检测到异常调用或非官方客户端访问」。
	codeNonOfficialClient = 200109

	// wireQueue 是落盘队列长度：够吸收一次网络突发，又不至于把内存当缓冲池。
	wireQueue = 256
)

// wireHeader 是「有序」的头项。
//
// 不用 map 有两个理由：落盘与 diff 要求顺序可预测（map 迭代随机），将来 Tier B
// 自写 h1 时必须按官方顺序输出字节。
type wireHeader struct{ Name, Value string }

// officialStaticChatHeaders 是官方 26 项里除 Host/Content-Length/鉴权/会话/客户端
// 标识之外的固定部分。
var officialStaticChatHeaders = []wireHeader{
	{"X-Stainless-Lang", "python"},
	{"X-Stainless-Package-Version", "2.8.0"},
	{"X-Stainless-OS", "Windows"},
	{"X-Stainless-Arch", "other:amd64"},
	{"X-Stainless-Runtime", "CPython"},
	{"X-Stainless-Runtime-Version", "3.12.13"},
	{"X-Stainless-Async", "async:asyncio"},
	{"X-Stainless-Raw-Response", "true"},
	{"x-stainless-retry-count", "0"},
	{"x-stainless-read-timeout", "1200.0"},
	{"x-client-os-version", DefaultClientOSVersion},
}

// applyOfficialChatHeaders 把旧形状覆写成官方形状。
//
// 顺序是契约的一部分：先 Set 三个会被旧代码写成别的值的头，再 Del 掉
// Cache-Control——官方 26 项里没有它，旧代码却每请求都发 no-cache，这是本期唯一
// 的「多发」项，漏删则 diff 永远多一行；最后写静态表（表内是旧代码根本没有的头，
// 不存在覆盖问题）。
func applyOfficialChatHeaders(req *http.Request) {
	if req == nil {
		return
	}
	req.Header.Set("Accept", OfficialChatAccept)
	req.Header.Set("Accept-Encoding", OfficialChatAcceptEncoding)
	req.Header.Set("User-Agent", OfficialChatUserAgent)
	req.Header.Del("Cache-Control")
	for _, header := range officialStaticChatHeaders {
		req.Header.Set(header.Name, header.Value)
	}
}

// chatTraceOpt 只做头名映射，不动全局常量。
//
// 空串必须原样保留：它是运维「故意关掉这个头」的唯一载体，映射成官方名等于让
// 关停开关在 shape 档下失效。自定义名同理——运维改过名字就是想要那个名字。
func chatTraceOpt(shape Shape, opt RequestOptions) RequestOptions {
	if !officialShape(shape) {
		return opt
	}
	if opt.SessionHeader == DefaultSessionHeader {
		opt.SessionHeader = OfficialChatSessionHeader
	}
	if opt.RequestHeader == DefaultRequestHeader {
		opt.RequestHeader = OfficialChatTurnHeader
	}
	return opt
}

// decodeChatBody 无条件解码响应体，不绑档位。
//
// 为什么与档位解耦：Accept-Encoding 一旦自己声明（官方档就是 gzip, deflate），
// net/http 不再自动解压，而三档灰度期间「解压」若只在官方档生效，A/B 对比里就混进
// 了一个与形状无关的变量。
func decodeChatBody(body io.ReadCloser, encoding string) io.ReadCloser {
	if body == nil {
		return nil
	}
	rec := &recordingReadCloser{src: body, record: true}
	switch encoding = strings.ToLower(strings.TrimSpace(encoding)); encoding {
	case "":
		// 不带头的压缩确实存在：中间层/CDN 会剥掉 Content-Encoding 但保留字节。
		buffered := bufio.NewReader(rec)
		if head, err := buffered.Peek(2); err == nil && head[0] == 0x1f && head[1] == 0x8b {
			return decodeGzip(buffered, rec, body)
		}
		return &bufferedReadCloser{src: buffered, origin: body}
	case "gzip", "x-gzip":
		return decodeGzip(rec, rec, body)
	case "deflate":
		return decodeDeflate(rec, body)
	case "identity":
		return body
	}
	// 未知编码（br/zstd 等）原样返回：解不开的流交给下游报错，比在这里吞掉更可查。
	return body
}

// decodeGzip 解压 gzip 流；失败时把已读字节回放出去，交给下游按原样报错。
func decodeGzip(src io.Reader, rec *recordingReadCloser, origin io.ReadCloser) io.ReadCloser {
	zr, err := gzip.NewReader(src)
	if err != nil {
		return &bufferedReadCloser{src: rec.rewind(), origin: origin}
	}
	rec.stopRecording()
	return &decodedBody{src: zr, inner: zr, origin: origin}
}

// decodeDeflate 兼容 zlib 包装与裸 deflate 两种现实形态。
//
// 契约写的是「先 zlib.NewReader，失败再 flate.NewReader」，但失败重试拿不回字节：
// zlib 的 bufio 已经把一段前缀从源里吃掉，位置无法回退，重试等于从流中间开始解。
// 这里先 Peek 两字节判 zlib 头，再决定用哪个解码器；失败路径用 recordingReadCloser
// 回放已读前缀，等价于「重试」且不丢字节。
func decodeDeflate(rec *recordingReadCloser, origin io.ReadCloser) io.ReadCloser {
	buffered := bufio.NewReader(rec)
	if head, err := buffered.Peek(2); err == nil && looksLikeZlib(head) {
		zr, zerr := zlib.NewReader(buffered)
		if zerr == nil {
			rec.stopRecording()
			return &decodedBody{src: zr, inner: zr, origin: origin}
		}
		// 头像 zlib 但实际是坏流：回放到起点，用裸 deflate 再试一次。
	}
	fr := flate.NewReader(rec.rewind())
	return &decodedBody{src: fr, inner: fr, origin: origin}
}

// looksLikeZlib 判两字节是否符合 zlib 的 CMF/FLG 约束（CM=8、校验和对 31 取模为 0）。
func looksLikeZlib(head []byte) bool {
	if len(head) < 2 || head[0]&0x0f != 8 {
		return false
	}
	header := uint16(head[0])<<8 | uint16(head[1])
	return header%31 == 0
}

// recordingReadCloser 记录已从源读出的字节，供「解码器试错」回放到起点用。
//
// 只记录到解码器构造成功为止：成功的解码器之后还会读整条流，继续录音就是把整个
// 响应体复制进内存，长流会直接撑爆。
type recordingReadCloser struct {
	src    io.ReadCloser
	buf    bytes.Buffer
	record bool
}

func (r *recordingReadCloser) Read(p []byte) (int, error) {
	n, err := r.src.Read(p)
	if n > 0 && r.record {
		r.buf.Write(p[:n])
	}
	return n, err
}

func (r *recordingReadCloser) Close() error { return r.src.Close() }

func (r *recordingReadCloser) stopRecording() { r.record = false }

// rewind 返回「已读前缀 + 剩余流」的读端，并把录音关掉（重放之后没有人再回头）。
func (r *recordingReadCloser) rewind() io.Reader {
	r.record = false
	if r.buf.Len() == 0 {
		return r.src
	}
	return io.MultiReader(bytes.NewReader(r.buf.Bytes()), r.src)
}

// decodedBody 组合解压读端与原 body。
//
// Close 必须落到原 body：只关解码器会让连接池里的连接悬着，长跑之后表现成
// 「上游越来越慢」。
type decodedBody struct {
	src    io.Reader
	inner  io.Closer
	origin io.Closer
}

func (d *decodedBody) Read(p []byte) (int, error) { return d.src.Read(p) }

func (d *decodedBody) Close() error {
	if d.inner != nil {
		_ = d.inner.Close()
	}
	return d.origin.Close()
}

// bufferedReadCloser 把 bufio 里的预读字节与源 body 一起交出去（嗅探/解压失败路径）。
type bufferedReadCloser struct {
	src    io.Reader
	origin io.ReadCloser
}

func (b *bufferedReadCloser) Read(p []byte) (int, error) { return b.src.Read(p) }

func (b *bufferedReadCloser) Close() error { return b.origin.Close() }

// ---- 账号级形状降级（T0.4）----

// OfficialShape 返回全局档位（不含账号降级），供启动日志与 probe 区分
// 「账号被限」与「档位有毒」。
//
// 未装配过的 Client 读到的是零值 ""，这里归一成 off：调用方（日志、probe）会把它
// 直接打到输出里，空串看起来像「档位丢了」，而 off 才是它的真实语义。
func (c *Client) OfficialShape() Shape {
	if shape := c.RequestOpts().Shape; shape.Valid() {
		return shape
	}
	return ShapeOff
}

// EffectiveShape 报告这次对话该用哪一档：全局档 + 该 uid 未过期的降级。
//
// 降级表里存的是「降到哪一档」而不是「降级过」这个事实：full 档降级先降到
// http，把 Tier A 的头集合保住，只是不再追求字节序。
func (c *Client) EffectiveShape(uid string) Shape {
	base := c.OfficialShape()
	if !officialShape(base) || uid == "" {
		return base
	}
	now := time.Now()
	c.shapeMu.Lock()
	defer c.shapeMu.Unlock()
	entry, ok := c.shapeDegraded[uid]
	if !ok {
		return base
	}
	if now.Before(entry.until) {
		// 只往更保守的方向取：配置被人换成更高档时，旧降级不该被抬回去，
		// 否则一次 200109 之后人手把配置调到 full 就再也降不下来了。
		if shapeRank(entry.shape) < shapeRank(base) {
			return entry.shape
		}
		return base
	}
	// 过期即清：否则 map 会随账号数无界增长，而账号池是长期驻留的。
	delete(c.shapeDegraded, uid)
	return base
}

// shapeRank 给档位排序，供「只往更保守方向降级」比较。
func shapeRank(s Shape) int {
	switch s {
	case ShapeFull:
		return 2
	case ShapeHTTP:
		return 1
	case ShapeOff:
		return 0
	}
	return 0
}

// DegradeShape 让这个账号在 TTL 内降一级：full → http（保住头集合），
// http → off。
//
// 阶梯而不是一步到 off：200109 的成因里有一部分只和「头集合对不对」有关，
// 一步退回 off 会把 Tier A 一起丢掉，等于用一整档去换一个可能不需要的退让。
func (c *Client) DegradeShape(uid string) {
	if uid == "" {
		return
	}
	current := c.EffectiveShape(uid)
	next := ShapeOff
	if current == ShapeFull {
		next = ShapeHTTP
	}
	until := time.Now().Add(shapeDegradeTTL)
	// 先算档位再进锁：EffectiveShape 内部要取 optMu，而本函数持有 shapeMu 时
	// 再去取 optMu 会与「optMu → shapeMu」的调用方向反序。
	c.shapeMu.Lock()
	defer c.shapeMu.Unlock()
	if c.shapeDegraded == nil {
		c.shapeDegraded = map[string]shapeDegrade{}
	}
	c.shapeDegraded[uid] = shapeDegrade{shape: next, until: until}
}

// degradeIfNonOfficial 命中「非官方客户端」业务码时把账号降级到 off。
//
// 只认这一个码：其余 429 是限流，降级会白丢形状且下次重试仍会被限；而 200109 是
// 上游明确指着出站形状说「这不是官方客户端」，继续用同一套头重试等于连续自证。
func (c *Client) degradeIfNonOfficial(uid string, biz int) {
	if biz == codeNonOfficialClient {
		c.DegradeShape(uid)
	}
}

// ResetShapeDegrade 清空降级表（配置热更新时调用：换档是人的决定，旧降级不该覆盖它）。
func (c *Client) ResetShapeDegrade() {
	c.shapeMu.Lock()
	defer c.shapeMu.Unlock()
	c.shapeDegraded = nil
}

// ---- T0.1 形状自检落盘 ----

// ShapeCapture 是落盘开关。
type ShapeCapture struct {
	Enabled bool
	Path    string
	// Body 默认关：仓库红线是「请求归档不含正文」，打开即等于落用户原文。
	Body bool
}

// wireShot 与官方 capture.jsonl 同结构，多出的 body_* / trace_id / auth_tag 是对
// 官方那条的补充（官方只存了原文 body，diff 需要摘要与体量）。
type wireShot struct {
	TS          string         `json:"ts"`
	HTTPVersion string         `json:"http_version"`
	Method      string         `json:"method"`
	Scheme      string         `json:"scheme"`
	Host        string         `json:"host"`
	Port        int            `json:"port"`
	Path        string         `json:"path"`
	Headers     [][2]string    `json:"headers"`
	BodyLen     int            `json:"body_len"`
	BodySHA256  string         `json:"body_sha256"`
	BodyKeys    []string       `json:"body_keys"`
	BodyScalars map[string]any `json:"body_scalars"`
	Body        string         `json:"body,omitempty"`
	Status      int            `json:"status"`
	RespHeaders [][2]string    `json:"resp_headers"`
	TraceID     string         `json:"trace_id"`
	AuthTag     string         `json:"auth_tag"`
}

// chatWireRecorder 是单写协程的 JSONL 追加器。
//
// 单写协程（而不是每请求 open/append）的理由：落盘在对话热路径上，任何一次
// 磁盘抖动都不该变成一次上游超时；队列满了只计数丢弃，绝不阻塞请求。
type chatWireRecorder struct {
	ch        chan *wireShot
	stop      chan struct{}
	done      chan struct{}
	path      string
	file      *os.File
	closeOnce sync.Once
	written   atomic.Int64
	dropped   atomic.Int64
}

// newChatWireRecorder 打开（必要时创建）落盘文件。
//
// 目录用 0700、文件用 0600：这里可能含 Authorization 摘要与（显式取证时的）用户
// 原文，默认权限不能让同机其他用户读到。
func newChatWireRecorder(path string) (*chatWireRecorder, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	r := &chatWireRecorder{
		ch:   make(chan *wireShot, wireQueue),
		stop: make(chan struct{}),
		done: make(chan struct{}),
		path: path,
		file: file,
	}
	go r.run()
	return r, nil
}

func (r *chatWireRecorder) run() {
	defer close(r.done)
	defer func() { _ = r.file.Close() }()
	encoder := json.NewEncoder(r.file)
	write := func(shot *wireShot) {
		if err := encoder.Encode(shot); err != nil {
			// 落盘失败只影响观测，不影响对话；静默丢弃会让「怎么少了一条」无从解释。
			log.Printf("WARN: [wire] 形状落盘写入失败 path=%s: %v", r.path, err)
			return
		}
		r.written.Add(1)
	}
	for {
		select {
		case shot := <-r.ch:
			write(shot)
		case <-r.stop:
			// 停止前把队列抽干：调用方 Close 之后立刻读文件，少写几条就会让
			// 「lines+dropped==总数」的核对变成假红。
			for {
				select {
				case shot := <-r.ch:
					write(shot)
				default:
					return
				}
			}
		}
	}
}

// record 投递一条；队列满或已停止只计数，永不阻塞。
func (r *chatWireRecorder) record(shot *wireShot) {
	if r == nil || shot == nil {
		return
	}
	select {
	case <-r.stop:
		r.dropped.Add(1)
	case r.ch <- shot:
	default:
		r.dropped.Add(1)
	}
}

// Close 停止写入协程并等它抽干队列。
//
// 绝不 close(ch)：并发的 record 可能正好在发送，关闭通道会 panic，而 panic 在
// 对话热路径上等于把一次请求变成进程崩溃。停止信号走 stop，发送端自然丢弃。
func (r *chatWireRecorder) Close() {
	if r == nil {
		return
	}
	r.closeOnce.Do(func() {
		close(r.stop)
		<-r.done
	})
}

// Dropped 报告因停止/队列满被丢弃的条数。
func (r *chatWireRecorder) Dropped() int64 { return r.dropped.Load() }

// SetShapeCapture 热更新落盘开关。
//
// 重建失败只打 WARN：观测不可用不能拖垮对话链路，更不能 panic（配置里写的路径
// 常常是容器内不存在的目录）。
func (c *Client) SetShapeCapture(cfg ShapeCapture) {
	cfg.Path = strings.TrimSpace(cfg.Path)
	c.wireMu.Lock()
	if c.capture == cfg {
		c.wireMu.Unlock()
		return
	}
	old := c.wire
	c.wire = nil
	if cfg.Enabled && cfg.Path != "" {
		rec, err := newChatWireRecorder(cfg.Path)
		if err != nil {
			log.Printf("WARN: [wire] 形状落盘不可用 path=%s: %v", cfg.Path, err)
			rec = nil
		}
		c.wire = rec
	}
	c.capture = cfg
	c.wireMu.Unlock()
	// 旧 recorder 在锁外关闭：它要抽干队列，持锁关闭会让并发 snapshot 排队等磁盘。
	if old != nil {
		old.Close()
	}
}

// wireRecorder 取当前落盘器与开关快照。
func (c *Client) wireRecorder() (*chatWireRecorder, ShapeCapture) {
	c.wireMu.RLock()
	defer c.wireMu.RUnlock()
	return c.wire, c.capture
}

// snapshotChatRequest 组装一条待落盘记录（http_version/status 由 finish 补）。
//
// body 必须取调用方手里的明文：req.Body 此时可能已被 gzip 包过，落盘存压缩字节
// 会让 diff 与「网关到底发了什么字段」全部失真。
func (c *Client) snapshotChatRequest(req *http.Request, body []byte) *wireShot {
	if req == nil {
		return nil
	}
	rec, cfg := c.wireRecorder()
	if rec == nil {
		return nil
	}
	keys, scalars := bodyFieldsOf(body)
	shot := &wireShot{
		TS:          time.Now().Format("2006-01-02T15:04:05"),
		Method:      req.Method,
		Scheme:      req.URL.Scheme,
		Host:        req.URL.Hostname(),
		Port:        requestPort(req.URL),
		Path:        req.URL.RequestURI(),
		Headers:     wireRequestHeaders(req),
		BodyLen:     len(body),
		BodySHA256:  sha256Hex(body),
		BodyKeys:    keys,
		BodyScalars: scalars,
		TraceID:     traceIDFrom(req.Context()),
		AuthTag:     authTagOf(req.Header.Get("Authorization")),
	}
	if cfg.Body {
		shot.Body = string(body)
	}
	return shot
}

// finishChatRequest 补齐响应侧字段并投递；shot==nil（未启用）立即返回。
func (c *Client) finishChatRequest(shot *wireShot, resp *http.Response) {
	if shot == nil {
		return
	}
	if resp != nil {
		// 只有这里能拿到实际协议版本：h2 还是 h1 是 Tier A 的验收口径之一。
		shot.HTTPVersion = resp.Proto
		shot.Status = resp.StatusCode
		shot.RespHeaders = wireResponseHeaders(resp.Header)
	}
	if rec, _ := c.wireRecorder(); rec != nil {
		rec.record(shot)
	}
}

// wireRequestHeaders 合成有序头列表。
//
// Host 与 Content-Length 不在 req.Header 里（它们是线级产物，由 net/http 在写出
// 时生成），必须手工补：不补的话 diff 永远少两项，看起来像「网关漏发」。
func wireRequestHeaders(req *http.Request) [][2]string {
	headers := make([][2]string, 0, len(req.Header)+2)
	headers = append(headers, [2]string{"Host", req.URL.Host})
	length := "0"
	switch {
	case req.ContentLength > 0:
		length = strconv.FormatInt(req.ContentLength, 10)
	case req.ContentLength < 0:
		length = "chunked"
	}
	headers = append(headers, [2]string{"Content-Length", length})
	// 排序不是为了好看：map 迭代顺序随机，落盘顺序不定会让 diff 每次输出不同。
	names := make([]string, 0, len(req.Header))
	for name := range req.Header {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, value := range req.Header[name] {
			headers = append(headers, [2]string{name, redactHeaderValue(name, value)})
		}
	}
	return headers
}

// wireResponseHeaders 只留与形状相关的两项（其余头既无用又含上游内部信息）。
func wireResponseHeaders(header http.Header) [][2]string {
	out := make([][2]string, 0, 2)
	for _, name := range []string{"Content-Type", "Content-Encoding"} {
		if value := header.Get(name); value != "" {
			out = append(out, [2]string{name, value})
		}
	}
	return out
}

// redactHeaderValue 把凭证类头换成占位符。
//
// Authorization 保留 "Bearer " 前缀：前缀本身是形状的一部分（官方也带），被脱敏
// 的只有凭证。
func redactHeaderValue(name, value string) string {
	switch strings.ToLower(name) {
	case "authorization":
		return "Bearer <REDACTED>"
	case "cookie":
		return "<REDACTED>"
	}
	return value
}

// authTagOf 取凭证的短摘要。
//
// 不落 uid、不落 token：落盘文件要能长期留在机器上供对比，任何一项可反查到账号
// 的身份信息都不该进来；8 位摘要足够把「同一个 JWT 的多次请求」串起来。
func authTagOf(authorization string) string {
	token := strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer "))
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])[:8]
}

func sha256Hex(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// requestPort 取显式端口；没有就按 scheme 兜（80/443）。
func requestPort(addr *url.URL) int {
	if addr == nil {
		return 0
	}
	if explicit := addr.Port(); explicit != "" {
		if port, err := strconv.Atoi(explicit); err == nil {
			return port
		}
	}
	if addr.Scheme == "https" {
		return 443
	}
	return 80
}

// bodyFieldsOf 提取顶层键名与几个用于对差集的标量。
func bodyFieldsOf(body []byte) ([]string, map[string]any) {
	if len(body) == 0 {
		return nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, nil
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	scalars := make(map[string]any, 6)
	for _, key := range []string{"model", "stream", "max_tokens", "stream_options"} {
		raw, ok := fields[key]
		if !ok {
			continue
		}
		var value any
		if err := json.Unmarshal(raw, &value); err == nil {
			scalars[key] = value
		}
	}
	// messages/tools 只看条数：正文长度随对话变化，放进可比值里等于每次都是差异。
	for _, key := range []string{"messages", "tools"} {
		var list []json.RawMessage
		if raw, ok := fields[key]; ok && json.Unmarshal(raw, &list) == nil {
			scalars[key] = len(list)
		}
	}
	return keys, scalars
}

// WithTraceID 把网关的请求追踪 id 挂到 ctx 上。
//
// 上游包读不到 server 的私有 traceKey（跨包不可构造），所以由装配侧在派生 ctx 时
// 显式挂一次；不挂则落盘的 trace_id 为空，日志与落盘无法按一次请求对齐。
func WithTraceID(ctx context.Context, id string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, traceIDKey{}, id)
}

type traceIDKey struct{}

func traceIDFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(traceIDKey{}).(string)
	return id
}
