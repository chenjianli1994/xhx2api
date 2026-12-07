package server

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/upstream"
)

// 本文件守的是「出站形状」与「思考兜底」两件接线活：
//
//   - F40：会话头恒定、请求头逐请求变化、body 一字不改（头只补头，不塞 body）；
//   - F26/F27：空正文 + 只有思考时，promote 出正文、error 出 502；
//   - F33：生图出口的账号 last_error 带业务码前缀（截断在尾巴上会被截掉）。
//
// 为什么不只测 upstream 包：这三件事的真实失效点都在 handler 的接线处。
// DisableGzip 少传一个值、promote 忘了透传，upstream 的单元测试照样全绿，
// 线上却永远压着 body 去撞 200109。

// outboundShot 记录一次上游实际收到的出站形状。
type outboundShot struct {
	Session  string
	Request  string
	Encoding string
	Body     []byte
}

// postWithHeaders 发一次 chat 请求并带上额外请求头。
//
// 会话键必须显式给：不给的话 server 会退回「消息前缀指纹」，那是另一种形状，
// 测不到「客户端会话 id → 会话头」这条主链。
func postWithHeaders(t *testing.T, env *testEnv, path string, body map[string]any, headers map[string]string) *http.Response {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, env.gateway.URL+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	return resp
}

// TestEndToEndOutboundShape 守 F40：出站 id 头的稳定性分工。
//
// 断言的是上游**实际收到的字节与头**，不是 RequestOptions 的取值：装配层把
// 头名解析对了、handler 却忘了把会话键挂到 ctx 上，头就永远发不出去，而
// 任何单测 RequestOpts() 的写法都发现不了。
func TestEndToEndOutboundShape(t *testing.T) {
	var mu sync.Mutex
	var shots []outboundShot
	fake := func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		shot := outboundShot{
			Session:  r.Header.Get(upstream.DefaultSessionHeader),
			Request:  r.Header.Get(upstream.DefaultRequestHeader),
			Encoding: r.Header.Get("Content-Encoding"),
			Body:     raw,
		}
		mu.Lock()
		shots = append(shots, shot)
		mu.Unlock()
		sseChat("raccoon-8c4485", "ok")(w, r)
	}
	env := setupEnvWith(t, fake, func(c *Config) {
		c.Upstream.SetRequestOptions(upstream.RequestOptions{
			SessionHeader: upstream.DefaultSessionHeader,
			RequestHeader: upstream.DefaultRequestHeader,
		})
	}, "1001")

	payload := map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "同一段对话的第二轮"}},
	}
	for i := 0; i < 2; i++ {
		resp := postWithHeaders(t, env, "/v1/chat/completions", payload,
			map[string]string{"X-Session-Id": "conv-fixed-1"})
		if resp.StatusCode != 200 {
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("第 %d 次请求 HTTP %d: %s", i+1, resp.StatusCode, raw)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	mu.Lock()
	got := append([]outboundShot(nil), shots...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("应当打两次上游，实际 %d", len(got))
	}
	// 会话头：同一会话必须恒定（变了就等于每次都换一台「设备」）。
	for _, s := range got {
		if s.Session == "" {
			t.Fatal("会话头没发出去：handler 忘了把会话键挂到 ctx 上")
		}
	}
	if got[0].Session != got[1].Session {
		t.Fatalf("同一会话的会话头必须恒定，实际 %q vs %q", got[0].Session, got[1].Session)
	}
	// 请求头：每请求一个，复用一个就制造了「同一 id 反复重放」的特征。
	if got[0].Request == "" || got[1].Request == "" {
		t.Fatal("请求头没发出去")
	}
	if got[0].Request == got[1].Request {
		t.Fatalf("请求头必须逐请求变化，实际两次都是 %q", got[0].Request)
	}
	// 未开 gzip 时不压缩：F40 只断言形状，压缩由 TestSoftRateGzipRetryOnce 守。
	if got[0].Encoding != "" || got[1].Encoding != "" {
		t.Fatalf("未开 gzip 不该压缩，实际 %q / %q", got[0].Encoding, got[1].Encoding)
	}
	// body 一字未变：头只补头，任何字段进 body 都会同时污染会话粘性与上游校验面。
	if !bytes.Equal(got[0].Body, got[1].Body) {
		t.Fatalf("两次出站 body 必须字节一致:\n%s\n---\n%s", got[0].Body, got[1].Body)
	}
	if !bytes.Contains(got[0].Body, []byte("同一段对话的第二轮")) {
		t.Fatalf("出站 body 丢了用户正文: %s", got[0].Body)
	}
	for _, token := range []string{"X-Session-Id", "X-Request-Id"} {
		if bytes.Contains(got[0].Body, []byte(token)) {
			t.Fatalf("出站 body 不得携带头名 %q: %s", token, got[0].Body)
		}
	}
}

// runGzipSoftRateScenario 起一个假上游：第一次回 429（业务码 200109），其后成功，
// 并记录每次出站的 Content-Encoding 与「解压后」的 body。
//
// TestSoftRateGzipRetryOnce（契约名 TestGzipSoftRateFallsBackOnce）与
// TestGzipRetryDirectReplaysBody（契约名 TestGzipRetryDirectReplaysBody）共用它：
// 两个测试看同一场景的不同面——一个看「重发次数与编码怎么变」，一个看「重放
// 出去的 body 是否还是同一份」。合成一个测试会让失败信息混在一起，拆开更好定位。
func runGzipSoftRateScenario(t *testing.T, bodyText string, gzipOn bool) (int, []byte, []string, [][]byte) {
	t.Helper()
	var mu sync.Mutex
	var encs []string
	var bodies [][]byte
	hits := 0
	fake := func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		enc := r.Header.Get("Content-Encoding")
		if enc == "gzip" {
			if zr, zerr := gzip.NewReader(bytes.NewReader(raw)); zerr == nil {
				if plain, perr := io.ReadAll(zr); perr == nil {
					raw = plain
				}
				_ = zr.Close()
			}
		}
		mu.Lock()
		hits++
		n := hits
		encs = append(encs, enc)
		bodies = append(bodies, raw)
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"code":200109,"message":"检测到异常调用或非官方客户端访问"}`)
			return
		}
		sseChat("raccoon-8c4485", "去压后成功")(w, r)
	}
	var opts upstream.RequestOptions
	if gzipOn {
		opts.Gzip = true
	}
	env := setupEnvWith(t, fake, func(c *Config) {
		c.Upstream.SetRequestOptions(opts)
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": bodyText}},
	})
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	mu.Lock()
	defer mu.Unlock()
	return resp.StatusCode, raw, encs, bodies
}

// TestSoftRateGzipRetryOnce 守 R8：429 且本轮压过 body 时，去压重发一次。
// 契约里这个用例叫 TestGzipSoftRateFallsBackOnce，就是本测试，不另造一份。
//
// 上游按「字段形状」判非官方客户端，gzip 体是强特征之一。压着 body 等 2 秒
// 没有意义（形状不变），换号更糟（把全池拖进限流）：正确动作是去掉 gzip
// 用同一个号立刻重发，且只重发一次。
func TestSoftRateGzipRetryOnce(t *testing.T) {
	longText := strings.Repeat("这是一段用来跨过压缩阈值的正文。", 120)
	status, raw, encs, bodies := runGzipSoftRateScenario(t, longText, true)
	if status != 200 {
		t.Fatalf("去压重发后应当 200，实际 %d: %s", status, raw)
	}
	if len(encs) != 2 {
		t.Fatalf("应当正好打两次（首发 + 去压重发一次），实际 %d", len(encs))
	}
	if encs[0] != "gzip" {
		t.Fatalf("首发应当压缩，实际 Content-Encoding=%q", encs[0])
	}
	if encs[1] != "" {
		t.Fatalf("重发必须去压，实际 Content-Encoding=%q", encs[1])
	}
	// 去压只换传输编码：body 必须与首发完全一致（否则模型收到的就不是同一份请求）。
	if !bytes.Equal(bodies[0], bodies[1]) {
		t.Fatalf("去压重发的 body 变了:\n%s\n---\n%s", bodies[0], bodies[1])
	}
}

// TestGzipRetryDirectReplaysBody 守「去压重发是一次完整重放」：
// 首发压过、重发不带 Content-Encoding，且重发出去的 body 与首发解压后逐字节相同
// （含整段长正文——半截重放等于把用户的对话截断后再问一遍）。
func TestGzipRetryDirectReplaysBody(t *testing.T) {
	longText := strings.Repeat("这是一段用来跨过压缩阈值的正文。", 120)
	status, raw, encs, bodies := runGzipSoftRateScenario(t, longText, true)
	if status != 200 {
		t.Fatalf("HTTP %d: %s", status, raw)
	}
	if len(bodies) != 2 {
		t.Fatalf("重放侧只应有两次出站，实际 %d", len(bodies))
	}
	if encs[0] != "gzip" || encs[1] != "" {
		t.Fatalf("编码序列必须「首发 gzip、重发无编码」，实际 %q/%q", encs[0], encs[1])
	}
	if len(bodies[1]) < len(longText) {
		t.Fatalf("重放 body 被截短：%d 字节 < 正文 %d 字节", len(bodies[1]), len(longText))
	}
	if !bytes.Contains(bodies[1], []byte(longText)) {
		t.Fatalf("重放 body 里找不到完整原正文，说明重放内容不是同一份请求")
	}
}

// TestGzipThresholdSkipsSmallBody 守压缩阈值：开了 gzip 但 body 没到
// GzipMinBytes（零值归一到 1024）时不压——小包压缩只会白搭 CPU 与延迟，
// 而上游也从不按「压缩」这一点来判小请求。
func TestGzipThresholdSkipsSmallBody(t *testing.T) {
	var mu sync.Mutex
	var encs []string
	fake := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		encs = append(encs, r.Header.Get("Content-Encoding"))
		mu.Unlock()
		sseChat("raccoon-8c4485", "ok")(w, r)
	}
	env := setupEnvWith(t, fake, func(c *Config) {
		c.Upstream.SetRequestOptions(upstream.RequestOptions{Gzip: true})
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(encs) != 1 {
		t.Fatalf("应当只打一次上游，实际 %d", len(encs))
	}
	if encs[0] != "" {
		t.Fatalf("低于阈值的小 body 不该压缩，实际 Content-Encoding=%q", encs[0])
	}
}

// TestSoftRateRetryBudgetUnchangedWhenNotGzipped 守 R8 的另一半：
// 没压过就没有可去的东西，仍然走「原地等一小会再重试」，不能平白多打一次上游。
func TestSoftRateRetryBudgetUnchangedWhenNotGzipped(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	fake := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		n := hits
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"code":200109,"message":"检测到异常调用或非官方客户端访问"}`)
			return
		}
		sseChat("raccoon-8c4485", "ok")(w, r)
	}
	env := setupEnv(t, fake, "1001")

	started := time.Now()
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	elapsed := time.Since(started)
	if resp.StatusCode != 200 {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 2 {
		t.Fatalf("未压缩时应当仍是「首发 + 等待后重试」共 2 次，实际 %d", hits)
	}
	if elapsed < chatRateRetryDelay {
		t.Fatalf("未压缩时应当仍走 %s 的等待重试，实际只用了 %s", chatRateRetryDelay, elapsed)
	}
}

// TestEmptyContentPromotesReasoning 守 F26：promote 模式把思考原文当正文回。
//
// 判据不看 finish 值：stop 与 length 都会出现「只有思考没有正文」。用户要的是
// 答案，思考过程也是有效信息，2018 字的思考比一句「预算不够」有用得多。
func TestEmptyContentPromotesReasoning(t *testing.T) {
	env := setupEnvWith(t, sseReasoningOnly("raccoon-8c4485"), func(c *Config) {
		c.Upstream.SetRequestOptions(upstream.RequestOptions{
			ReasoningFallback: upstream.ReasoningFallbackPromote,
		})
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":      "raccoon-8c4485",
		"max_tokens": 1024,
		"messages":   []any{map[string]any{"role": "user", "content": "只回复两个字：收到"}},
	})
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("promote 模式应当 200 + 正文，实际 %d: %s", resp.StatusCode, raw)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content      string `json:"content"`
				Reasoning    string `json:"reasoning_content"`
				FinishReason string `json:"finish_reason"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("解析响应: %v（%s）", err, raw)
	}
	if len(out.Choices) == 0 {
		t.Fatalf("没有 choices: %s", raw)
	}
	if got := strings.TrimSpace(out.Choices[0].Message.Content); got != "想了很久很久" {
		t.Fatalf("promote 后 content 应当是思考原文，实际 %q", got)
	}
	if out.Choices[0].Message.FinishReason != "length" && out.Choices[0].FinishReason != "length" {
		t.Fatalf("finish_reason 必须保留上游原值 length，实际 %q/%q",
			out.Choices[0].Message.FinishReason, out.Choices[0].FinishReason)
	}
	// 加额重试的既有逻辑要保留：首次 2048 不够才轮到 promote 兜底。
	if got := env.chatHits.Load(); got != 2 {
		t.Fatalf("应当先加额重试一次再 promote，实际打了 %d 次上游", got)
	}
	// 200 + 正文是**成功**：请求归档里的 error_kind 必须为空。否则面板按
	// error_kind 判错，会把这个成功算进错误率（终审 blocker 1）。
	var sawOK bool
	for _, ev := range env.reqLog.Recent(8) {
		if ev.Status != 200 {
			continue
		}
		sawOK = true
		if ev.ErrorKind != "" {
			t.Fatalf("promote 兜底的 200 不能记成错误：error_kind=%q", ev.ErrorKind)
		}
	}
	if !sawOK {
		t.Fatalf("请求归档里没有 200 记录，无法校验 error_kind")
	}
}

// TestEmptyContentKeepsReasoningExhausted 守 F27：error 模式保持 502 + reasoning_exhausted。
//
// 公开体仍然只有四键，且不带业务码——上游原文与码只进日志/账号 last_error。
func TestEmptyContentKeepsReasoningExhausted(t *testing.T) {
	env := setupEnvWith(t, sseReasoningOnly("raccoon-8c4485"), func(c *Config) {
		c.Upstream.SetRequestOptions(upstream.RequestOptions{
			ReasoningFallback: upstream.ReasoningFallbackError,
		})
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":      "raccoon-8c4485",
		"max_tokens": 1024,
		"messages":   []any{map[string]any{"role": "user", "content": "只回复两个字：收到"}},
	})
	if resp.StatusCode != http.StatusBadGateway {
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("error 模式应当保持 502，实际 %d: %s", resp.StatusCode, raw)
	}
	obj := readJSON(t, resp)
	errObj, ok := obj["error"].(map[string]any)
	if !ok {
		t.Fatalf("错误体形状不对: %v", obj)
	}
	if errObj["code"] != "reasoning_exhausted" {
		t.Fatalf("code 应当保持 reasoning_exhausted，实际 %v", errObj["code"])
	}
	msg, _ := errObj["message"].(string)
	if !strings.Contains(msg, "思考") {
		t.Fatalf("文案应当说明是思考吃光额度，实际 %q", msg)
	}
	// 四键 + 不得回显上游原文/业务码。
	for key := range errObj {
		switch key {
		case "message", "type", "param", "code":
		default:
			t.Fatalf("公开错误体多出键 %q: %v", key, errObj)
		}
	}
	if strings.Contains(msg, "想了很久很久") {
		t.Fatalf("公开错误体不得回显上游原文: %q", msg)
	}
	if strings.Contains(msg, "[") && strings.Contains(msg, "]") {
		t.Fatalf("公开错误体不得带业务码前缀: %q", msg)
	}
}

// TestImagesReleaseCarriesBizCode 守 F33：生图出口走 WithCode 组合，公开体不带码。
//
// 分两截断言：
//  1. images.go 的 release 文案用 `upstream.WithCode(gerr.Error(), CodeOf(gerr))` 组合，
//     码必须在**开头**——账号 last_error 只留前 200 字符（pool.truncateText(…, 200)），
//     码落在尾巴上会被截掉，运维就再也看不出这次失败到底是「限流」还是别的；
//  2. 端到端：生图失败必须把上游原文写进账号 last_error（证明 Release 拿到的是
//     组合后的文案而不是空串），同时公开错误体里不许出现业务码。
func TestImagesReleaseCarriesBizCode(t *testing.T) {
	// 1. 组合表达式本身的形状（images.go 里就是这一行）。
	if got := upstream.WithCode("小浣熊生图失败（HTTP 429）", 200103); got != "[200103] 小浣熊生图失败（HTTP 429）" {
		t.Fatalf("WithCode 形状不对: %q", got)
	}
	coded := &upstream.Error{Kind: upstream.ErrSoftRate, Status: 429, Msg: "boom", BizCode: 200103}
	if got := describeErr(coded); !strings.HasPrefix(got, "[200103] ") {
		t.Fatalf("带业务码的错误，明细必须以业务码开头，实际 %q", got)
	}
	// 无码不许无中生有（网关自造的错误 BizCode 为 0）。
	plain := &upstream.Error{Kind: upstream.ErrSoftRate, Status: 429, Msg: "boom"}
	if got := describeErr(plain); strings.HasPrefix(got, "[") {
		t.Fatalf("BizCode=0 时不该加前缀，实际 %q", got)
	} else if !strings.HasSuffix(got, ": boom") {
		t.Fatalf("BizCode=0 时应原样返回上游文案，实际 %q", got)
	}

	// 2. 端到端。
	env := setupEnvWith(t, sseChat("raccoon-8c4485", "ok"), func(c *Config) {
		// 单次尝试即可：这里要的是「失败落到账号 last_error」的文案形状，
		// 不是 429 重试预算（那条由 TestImageRateLimitGivesUpAfterAttempts 守）。
		c.MaxRotate = 1
	}, "1001")
	env.imageMu.Lock()
	env.imageRateLimit = 10
	env.imageMu.Unlock()

	resp, body := postImage(t, env.gateway.URL, map[string]any{"prompt": "cat"})
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("持续 429 应当把 429 透给客户端，实际 %d: %s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), "200103") {
		t.Fatalf("公开错误体不得带业务码: %s", body)
	}
	entries := env.pool.List()
	if len(entries) == 0 {
		t.Fatal("账号池为空，无法校验 last_error")
	}
	last := entries[0].LastError
	if last == "" {
		t.Fatal("生图失败没写进账号 last_error：Release 的文案参数丢了")
	}
	if !strings.Contains(last, "小浣熊生图失败") {
		t.Fatalf("last_error 应保留上游原文（截断由 pool 负责），实际 %q", last)
	}
}

// TestAccountLastErrorCarriesBizCodePrefix 守 B7/A5 的出口接线：
// 业务码进 last_error 且必须在开头（截断安全），公开体里一个字都不许有。
// 契约里这个用例叫 TestErrorBizCodeFromPayload，就是本测试（同一个断言面，
// 不另造一份；契约提到的 TestErrorBizCodeFromImageResponse 在仓里不存在，
// 生图侧的对应物是 TestImagesReleaseCarriesBizCode）。
//
// 走对话路径是因为 client.go 的非 2xx 分支会把响应体顶层 code 归到 Error.BizCode；
// 生图路径眼下不归码（见 F33 的说明），没法用它验前缀。
func TestAccountLastErrorCarriesBizCodePrefix(t *testing.T) {
	fake := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"code":200109,"message":"检测到异常调用或非官方客户端访问"}`)
	}
	env := setupEnv(t, fake, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("持续 429 应当透出 429，实际 %d: %s", resp.StatusCode, raw)
	}
	if strings.Contains(string(raw), "200109") {
		t.Fatalf("公开错误体不得带业务码: %s", raw)
	}
	entries := env.pool.List()
	if len(entries) == 0 {
		t.Fatal("账号池为空")
	}
	last := entries[0].LastError
	if !strings.HasPrefix(last, "[200109] ") {
		t.Fatalf("账号 last_error 必须以业务码开头（截断安全），实际 %q", last)
	}
}

// TestEmptyContentPromoteOnStopNonStream 守终审 blocker 2 的判据口径：
// 上游以 stop 收尾、正文为空但思考里有内容，也要 promote 回正文。
//
// 只按 finish=length 判（upstream.ReasoningExhausted 的旧口径）会漏掉这种形态，
// 用户看到的就是一条空消息；它也不该触发加额重试——额度不是原因，加多少都还是空。
func TestEmptyContentPromoteOnStopNonStream(t *testing.T) {
	sse := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		frames := []map[string]any{
			{"id": "chatcmpl-s", "object": "chat.completion.chunk", "created": 1, "model": "raccoon-8c4485",
				"choices": []any{map[string]any{"index": 0, "finish_reason": nil,
					"delta": map[string]any{"reasoning_content": "想了很久很久"}}}},
			{"id": "chatcmpl-s", "object": "chat.completion.chunk", "created": 1, "model": "raccoon-8c4485",
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
				"usage": map[string]any{"total_tokens": 2050, "prompt_tokens": 12, "completion_tokens": 2038,
					"completion_tokens_details": map[string]any{"reasoning_tokens": 2038}}},
		}
		for _, f := range frames {
			raw, _ := json.Marshal(f)
			fmt.Fprintf(w, "data: %s\n\n", raw)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}
	env := setupEnvWith(t, sse, func(c *Config) {
		c.Upstream.SetRequestOptions(upstream.RequestOptions{
			ReasoningFallback: upstream.ReasoningFallbackPromote,
		})
	}, "1001")

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":      "raccoon-8c4485",
		"max_tokens": 1024,
		"messages":   []any{map[string]any{"role": "user", "content": "只回复两个字：收到"}},
	})
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stop + 空正文 + 有思考 也应当 200 + 正文，实际 %d: %s", resp.StatusCode, raw)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				Reasoning string `json:"reasoning_content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("解析响应: %v（%s）", err, raw)
	}
	if len(out.Choices) == 0 {
		t.Fatalf("没有 choices: %s", raw)
	}
	if got := strings.TrimSpace(out.Choices[0].Message.Content); got != "想了很久很久" {
		t.Fatalf("promote 后 content 应当是思考原文，实际 %q", got)
	}
	if out.Choices[0].FinishReason != "stop" {
		t.Fatalf("finish_reason 必须保留上游原值 stop，实际 %q", out.Choices[0].FinishReason)
	}
	// stop 不是额度问题：不许再打一次上游加额重试。
	if got := env.chatHits.Load(); got != 1 {
		t.Fatalf("stop 收尾不该加额重试，实际打了 %d 次上游", got)
	}
	for _, ev := range env.reqLog.Recent(8) {
		if ev.Status == http.StatusOK && ev.ErrorKind != "" {
			t.Fatalf("promote 兜底的 200 不能记成错误：error_kind=%q", ev.ErrorKind)
		}
	}
}

// logSink 是并发安全的日志目的地：假上游与 handler 在不同 goroutine 里往同一条
// 日志流写，测试还要在读侧断言；bytes.Buffer 自己不加锁，直接共用会撞数据竞争。
type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logSink) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logSink) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// gzipProbeScenario 起一个假上游、按形状档位与压缩开关配置好出站选项，
// 然后发一次大 body 对话，返回上游实际收到的 Content-Encoding 序列。
//
// 大 body 是必须的：低于 GzipMinBytes（默认 1024）时压缩本来就不该发生，
// 那样断言「没压」既测不到形状门控、也测不到配置，等于空转。
func gzipProbeScenario(t *testing.T, opts upstream.RequestOptions) []string {
	t.Helper()
	var mu sync.Mutex
	var encs []string
	fake := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		encs = append(encs, r.Header.Get("Content-Encoding"))
		mu.Unlock()
		sseChat("raccoon-8c4485", "ok")(w, r)
	}
	env := setupEnvWith(t, fake, func(c *Config) {
		c.Upstream.SetRequestOptions(opts)
	}, "1001")

	body := strings.Repeat("这是一段用来跨过压缩阈值的正文。", 120)
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": body}},
	})
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
	}
	mu.Lock()
	defer mu.Unlock()
	return append([]string(nil), encs...)
}

// TestOfficialShapeOffStillGzips 守「off 档的既有行为一字不变」。
//
// 形状门控只做一件事：官方档不压。off 档必须与改造前完全一致——否则一次本该
// 灰度的形状演进，会把线上正在用的压缩能力顺手关掉，而这种回归只会在带宽账单
// 和延迟曲线上显形，功能测试全是绿的。
func TestOfficialShapeOffStillGzips(t *testing.T) {
	encs := gzipProbeScenario(t, upstream.RequestOptions{Gzip: true, Shape: upstream.ShapeOff})
	if len(encs) != 1 {
		t.Fatalf("应当只打一次上游，实际 %d", len(encs))
	}
	if encs[0] != "gzip" {
		t.Fatalf("off 档必须保持既有压缩行为，实际 Content-Encoding=%q", encs[0])
	}
}

// TestOfficialShapeNeverGzips 守 F3：声称官方形状就绝不发 Content-Encoding: gzip。
//
// 官方客户端从不压请求体（7 条抓包无一带该头），而 gzip 体本身就是上游判
// 「非官方客户端」的强特征之一（200109）。所以门控必须钉在 handler 上：
// 只靠「配置里把 gzip 关掉」不够——面板上一次误勾，形状档就自相矛盾了。
func TestOfficialShapeNeverGzips(t *testing.T) {
	encs := gzipProbeScenario(t, upstream.RequestOptions{Gzip: true, Shape: upstream.ShapeHTTP})
	if len(encs) != 1 {
		t.Fatalf("应当只打一次上游，实际 %d", len(encs))
	}
	if encs[0] != "" {
		t.Fatalf("http/full 档必须不压缩，实际 Content-Encoding=%q", encs[0])
	}
}

// TestChatLogCarriesReqAndShape 守旁路观测的接线：对话日志必须带 req= 与 shape=。
//
// 断言键名而不是整行文案：文案会随排查需要改，键名是与请求归档（X-Request-Id）
// 和上游形状落盘（trace_id）对账的接口。req 的值必须等于真实 trace id——
// 只断言「有 req=」会让「日志里塞了个假 id」照样通过。
//
// 走「429 + 压过 body → 去压重发」这条分支：它一次就把 req= / shape= / biz=
// 三件观测都打出来，而且不必等 chatRateRetryDelay（2s）。
func TestChatLogCarriesReqAndShape(t *testing.T) {
	logs := &logSink{}
	old := log.Writer()
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(old) })

	var mu sync.Mutex
	hits := 0
	fake := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		n := hits
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"code":200109,"message":"检测到异常调用或非官方客户端访问"}`)
			return
		}
		sseChat("raccoon-8c4485", "ok")(w, r)
	}
	env := setupEnvWith(t, fake, func(c *Config) {
		c.Upstream.SetRequestOptions(upstream.RequestOptions{Gzip: true, Shape: upstream.ShapeOff})
	}, "1001")

	body := strings.Repeat("这是一段用来跨过压缩阈值的正文。", 120)
	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": body}},
	})
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("去压重发后应当 200，实际 %d: %s", resp.StatusCode, raw)
	}

	reqID := resp.Header.Get("X-Request-Id")
	if reqID == "" {
		t.Fatal("响应没带 X-Request-Id，无法校验 req= 是不是真实 trace id")
	}
	out := logs.String()
	if !strings.Contains(out, "req="+reqID) {
		t.Fatalf("对话日志里的 req= 应当是本次 trace id %q，实际日志:\n%s", reqID, out)
	}
	if !strings.Contains(out, "shape=off") {
		t.Fatalf("对话日志必须带 shape=off（off 档），实际日志:\n%s", out)
	}
	if !strings.Contains(out, "biz=200109") {
		t.Fatalf("429/200109 分支的日志必须带 biz=200109，实际日志:\n%s", out)
	}
}

// TestShapeCaptureTraceIDMatchesRequest 守形状自检落盘与日志的对账接口。
//
// 落盘的 trace_id 必须等于本次请求的 X-Request-Id：两边独立取值（上游包从 ctx 读，
// 日志从 requestTrace 读），任一侧漏挂就变成「文件里有记录、日志里对不上号」，
// 而这条链路只在排查 200109 时才会被翻出来——等到那时才发现等于没有观测。
func TestShapeCaptureTraceIDMatchesRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire", "chat.jsonl")
	env := setupEnvWith(t, sseChat("raccoon-8c4485", "ok"), func(c *Config) {
		c.Upstream.SetShapeCapture(upstream.ShapeCapture{Enabled: true, Path: path})
	}, "1001")
	// Windows 上落盘器不关就删不掉临时目录，TempDir 的清理会报「文件被占用」。
	// 注册在 TempDir 之后，Cleanup 是后进先出，正好先于删目录执行。
	t.Cleanup(func() { env.upstream.SetShapeCapture(upstream.ShapeCapture{}) })

	resp := env.post(t, "/v1/chat/completions", map[string]any{
		"model":    "raccoon-8c4485",
		"messages": []any{map[string]any{"role": "user", "content": "撞一下形状落盘"}},
	})
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, raw)
	}
	reqID := resp.Header.Get("X-Request-Id")
	if reqID == "" {
		t.Fatal("响应没带 X-Request-Id，无法对账")
	}

	// 落盘是异步单写协程：等到文件里出现这一行再断言，避免把「还没刷盘」误判成漏写。
	var shot struct {
		TraceID string `json:"trace_id"`
		Path    string `json:"path"`
		Status  int    `json:"status"`
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		content, err := os.ReadFile(path)
		if err == nil {
			for _, line := range bytes.Split(bytes.TrimSpace(content), []byte("\n")) {
				if len(line) == 0 {
					continue
				}
				if json.Unmarshal(line, &shot) == nil && shot.TraceID != "" {
					break
				}
			}
		}
		if shot.TraceID != "" || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if shot.TraceID != reqID {
		t.Fatalf("落盘 trace_id = %q，期望本次 X-Request-Id %q", shot.TraceID, reqID)
	}
	if shot.Status != http.StatusOK {
		t.Fatalf("落盘 status = %d，期望 200", shot.Status)
	}
}

