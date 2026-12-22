// sse.go 解析小浣熊 chat 的 SSE 流，并把增量累积成非流式响应。
//
// 上游的线上形状就是 OpenAI：一帧一个完整 chunk（没有信封），错误用
// {"error":{...}} 或 {code:非0,message:...} 表达。网关的三个协议入口共用
// 这一层，所以「解析/判错/累积」只能有一份实现——各写一份必然漂移。
package upstream

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"
)

// ErrStreamInterrupted 表示上游在没给 finish_reason 的情况下结束了流。
//
// 绝不能补一个 stop 当成功：客户端会把半截答案写进上下文，工具参数里的半截
// JSON 还会被真的拿去执行，故障发生在离网关很远的地方。显式失败才能让调用方
// 重试，也才能让「上游契约质量」在面板上可量化。
var ErrStreamInterrupted = errors.New("上游流缺少 finish_reason（截断）")

// ErrReasoningExhausted 表示输出额度被思考吃光：finish_reason=length、
// 正文为空、但思考内容非空。
//
// 实测 sn-sensenova-6-8-flash 对同一句「只回复两个字」的思考量在 90-4000+ token
// 之间波动，把 max_tokens 抬到 1024 仍会偶尔撞上。这时上游不报错，只回一个
// 空正文 + length——客户端看到的是「模型坏了」，实际是预算不够。
var ErrReasoningExhausted = errors.New("思考耗尽输出额度，正文为空")

// ReasoningExhausted 判断一次非流式聚结果是否属于「思考吃光额度」。
func ReasoningExhausted(obj map[string]any) bool {
	choices, _ := obj["choices"].([]any)
	if len(choices) == 0 {
		return false
	}
	choice, _ := choices[0].(map[string]any)
	if choice == nil {
		return false
	}
	if finish, _ := choice["finish_reason"].(string); finish != "length" {
		return false
	}
	msg, _ := choice["message"].(map[string]any)
	if msg == nil {
		return false
	}
	if c, _ := msg["content"].(string); strings.TrimSpace(c) != "" {
		return false
	}
	r, _ := msg["reasoning_content"].(string)
	return strings.TrimSpace(r) != ""
}

// EmptyContentWithReasoning 判断一次非流式结果是否「正文空白、但思考非空」。
//
// 与 ReasoningExhausted 的唯一区别是不看 finish_reason：那个函数守的是
// length 截断语义，而 stop + 空正文 + 有思考同样是空回复——上游不报错，客户端
// 只拿到一个空字符串。非流式出口要用本函数决定「补发思考还是报错」，才能和
// 流式侧的 promote 判据（content=="" && reasoning!="" && 无 tools）保持一致。
//
// 有工具调用时正文本来就该为空，不算空回复。
func EmptyContentWithReasoning(obj map[string]any) bool {
	choices, _ := obj["choices"].([]any)
	if len(choices) == 0 {
		return false
	}
	choice, _ := choices[0].(map[string]any)
	if choice == nil {
		return false
	}
	msg, _ := choice["message"].(map[string]any)
	if msg == nil {
		return false
	}
	if tools, _ := msg["tool_calls"].([]any); len(tools) > 0 {
		return false
	}
	if tools, _ := choice["tool_calls"].([]any); len(tools) > 0 {
		return false
	}
	if c, _ := msg["content"].(string); strings.TrimSpace(c) != "" {
		return false
	}
	// 思考字段的三种叫法与去标签口径都对齐 PromoteReasoningMessage：
	// 只有标签、没有实质文字时补发不出正文，不属于「有思考」。
	for _, key := range []string{"reasoning_content", "reasoning", "thinking"} {
		raw, _ := msg[key].(string)
		if strings.TrimSpace(stripThinkingTags(raw)) != "" {
			return true
		}
	}
	return false
}

// PromoteReasoningMessage 就地改写非流式结果：正文为空、但有思考原文时，把思考
// 写进 choices[0].message.content，让客户端拿到一份可用文本而不是空回复。
//
// 返回 true 表示发生了改写（调用方据此决定返回 200 而不是 reasoning_exhausted 的
// 502）。finish_reason 一律保持上游原值：改写它是向客户端谎报「本次没被截断」，
// 会破坏截断的可观测性。思考去标签后为空白时不改写。
func PromoteReasoningMessage(obj map[string]any) bool {
	choices, _ := obj["choices"].([]any)
	if len(choices) == 0 {
		return false
	}
	choice, _ := choices[0].(map[string]any)
	if choice == nil {
		return false
	}
	msg, _ := choice["message"].(map[string]any)
	if msg == nil {
		return false
	}
	if c, _ := msg["content"].(string); strings.TrimSpace(c) != "" {
		return false
	}
	// reasoning_content 是上游正常字段，reasoning/thinking 是部分客户端的叫法。
	for _, key := range []string{"reasoning_content", "reasoning", "thinking"} {
		raw, _ := msg[key].(string)
		text := stripThinkingTags(raw)
		if strings.TrimSpace(text) == "" {
			continue
		}
		msg["content"] = text
		return true
	}
	return false
}

// StreamError 是流内业务错误（HTTP 200 但帧里是 error）。
type StreamError struct {
	KindValue      ErrKind
	Status         int
	Msg            string
	RetryAfterSecs int64
	// ServiceUnavailable = serviceAvailable:false：此刻排不上，等也没用。
	ServiceUnavailable bool
	// BizCode 是错误帧里带的业务码（如 200109）；0 = 未知。
	// 只进日志 / 面板 last_error / trace，不进公开错误体。
	BizCode int
}

func (e *StreamError) Error() string {
	return fmt.Sprintf("upstream %s (status %d): %s", e.KindValue, e.Status, e.Msg)
}

// Kind 返回错误分类（供 pool 记账）。
func (e *StreamError) Kind() ErrKind { return e.KindValue }

// AsError 把流错误摊成统一的 *Error，便于上层用一条错误策略处理。
//
// BizCode 必须显式复制：流内错误帧与 Aggregate 两条路径都靠这里把码带到 *Error，
// 漏一行就等于整条流式链路的业务码全丢。
func (e *StreamError) AsError() *Error {
	return &Error{Kind: e.KindValue, Status: e.Status, Msg: e.Msg,
		RetryAfterSecs: e.RetryAfterSecs, ServiceUnavailable: e.ServiceUnavailable,
		BizCode: e.BizCode}
}

// sseEventKind 是一行 SSE 的语义分类。
type sseEventKind int

const (
	sseSkip sseEventKind = iota
	sseDone
	sseChunk
	sseError
)

// sseEvent 是一条 SSE 事件的解析结果。
type sseEvent struct {
	Kind    sseEventKind
	Chunk   map[string]any // Kind==sseChunk：内层 OpenAI chunk
	Status  int
	Class   ErrKind
	Raw     string
	Message string
	// RetryAfterSecs 是信封里给的重试间隔（排队态），0 = 没给。
	RetryAfterSecs int64
	// ServiceUnavailable = serviceAvailable:false。
	ServiceUnavailable bool
	// BizCode 是错误帧里的业务码（如 200109），0 = 帧里没给。
	BizCode int
}

// lineBuffer 按字节缓冲 SSE 行：只在完整行上解码，避免把多字节字符切坏。
type lineBuffer struct{ tail []byte }

// push 吃一段上游字节，吐出其中完整的 data: 行（已去掉 data: 前缀）。
func (b *lineBuffer) push(chunk []byte) []string {
	b.tail = append(b.tail, chunk...)
	out := []string{}
	start := 0
	for i := 0; i < len(b.tail); i++ {
		if b.tail[i] != '\n' {
			continue
		}
		line := strings.TrimSuffix(string(b.tail[start:i]), "\r")
		if strings.HasPrefix(line, "data:") {
			out = append(out, strings.TrimPrefix(line, "data:"))
		}
		start = i + 1
	}
	b.tail = b.tail[start:]
	return out
}

// finish 在流结束时吐出没有以换行收尾的最后一行。
func (b *lineBuffer) finish() []string {
	if len(b.tail) == 0 {
		return nil
	}
	line := strings.TrimSuffix(string(b.tail), "\r")
	b.tail = nil
	if strings.HasPrefix(line, "data:") {
		data := strings.TrimPrefix(line, "data:")
		if strings.TrimSpace(data) != "" {
			return []string{data}
		}
	}
	return nil
}

// parseSSELine 解析一行 data: 之后的内容。
func parseSSELine(data string) sseEvent {
	trimmed := strings.TrimSpace(data)
	if trimmed == "" {
		return sseEvent{Kind: sseSkip}
	}
	if trimmed == "[DONE]" {
		return sseEvent{Kind: sseDone}
	}
	var chunk map[string]any
	if err := json.Unmarshal([]byte(trimmed), &chunk); err != nil {
		return sseEvent{Kind: sseSkip}
	}
	if errObj, ok := chunk["error"].(map[string]any); ok {
		raw := trimmed
		if encoded, err := json.Marshal(errObj); err == nil {
			raw = string(encoded)
		}
		class := classifyErrorText(raw)
		return sseEvent{Kind: sseError, Status: statusOfError(chunk, errObj), Class: class,
			Raw: truncate(raw, 500), Message: messageOf(class),
			RetryAfterSecs: retryAfterOf(raw), ServiceUnavailable: queueUnavailable(raw),
			BizCode: bizCodeOfError(chunk, errObj)}
	}
	if code, ok := intOf(chunk["code"]); ok && code != 0 {
		class := classifyErrorText(trimmed)
		status := 502
		if class == ErrSoftRate {
			status = http.StatusTooManyRequests
		}
		msg := text(chunk, "message", "msg")
		if msg == "" {
			msg = messageOf(class)
		}
		return sseEvent{Kind: sseError, Status: status, Class: class, Raw: truncate(trimmed, 500),
			Message: msg, RetryAfterSecs: retryAfterOf(trimmed), ServiceUnavailable: queueUnavailable(trimmed),
			BizCode: code}
	}
	return sseEvent{Kind: sseChunk, Chunk: chunk}
}

// bizCodeOfError 取错误帧里的业务码：先看 error 对象，再看信封顶层。
//
// 上游两种形态都有：{"error":{"code":200109,...}} 与 {"code":200109,"message":...}。
// 非数字 code（如 "invalid_request_error"）不当作业务码，返回 0。
func bizCodeOfError(chunk, errObj map[string]any) int {
	for _, src := range []map[string]any{errObj, chunk} {
		if n, ok := intOf(src["code"]); ok && n > 0 {
			return n
		}
	}
	return 0
}

// statusOfError 取错误对象里的状态码（没有就按分类给）。
func statusOfError(chunk, errObj map[string]any) int {
	for _, src := range []map[string]any{errObj, chunk} {
		for _, key := range []string{"status", "status_code", "statusCode"} {
			if n, ok := intOf(src[key]); ok && n >= 400 {
				return n
			}
		}
	}
	if classifyErrorText(text(errObj, "message", "type")) == ErrSoftRate {
		return http.StatusTooManyRequests
	}
	return 502
}

// classifyErrorText 分类流内错误：与 HTTP 的 Classify 共用同一张判据表。
//
// 这里最容易犯的错是「文案宽判」：`token` 单独出现就记登录态失效——而
// "max_tokens 超限" 之类的报文到处都有，几次下来账号就被自动禁用；
// `insufficient` 单独出现就记额度不足——"context window is insufficient"
// 同样命中，一句参数错换来 12 小时冷却。
func classifyErrorText(raw string) ErrKind {
	lower := strings.ToLower(raw)
	if queueUnavailable(raw) {
		return ErrBusy
	}
	if quotaSignal(lower) {
		return ErrPlanLimit
	}
	// 账号级封禁必须先于限流判定：200109 的正文里带着 "type":"rate_limit_error"，
	// 先判限流就会把「几小时不可提前恢复」的封号降级成十几秒退避。
	if accountLockSignal(lower) {
		return ErrAccountLocked
	}
	if limiterSignal(lower) || strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "too many") || strings.Contains(raw, "429") {
		return ErrSoftRate
	}
	if sessionDeadSignal(lower) || strings.Contains(raw, "401") {
		return ErrSessionDead
	}
	if strings.Contains(lower, "server") || strings.Contains(raw, "500") || strings.Contains(raw, "502") {
		return ErrServer
	}
	return ErrNone
}

// messageOf 按分类给出面向用户的中文文案。
func messageOf(kind ErrKind) string {
	switch kind {
	case ErrPlanLimit:
		return "当前账号额度不足或套餐不支持该模型"
	case ErrSoftRate, ErrAccountLocked:
		// 两类 429 的对外文案刻意只有一种：封号是网关侧的账号池问题，
		// 不该让调用方去区分「等 15 秒」还是「等 4 小时」——它只需要知道
		// 这次可以重试。真正的区别在 pool 的冷却时长与告警里。
		return "请求过于频繁，请稍后重试"
	case ErrSessionDead:
		return "登录态已失效，请重新登录"
	case ErrBusy:
		return "上游模型排队中（模型暂不可服务）：这不是登录态或额度问题"
	case ErrServer:
		return "上游服务异常"
	}
	return "上游拒绝了本次请求"
}

// ---------------------------------------------------------------------------
// 累积器（流式与非流式共用的语义层）

type toolState struct {
	id        string
	name      string
	arguments strings.Builder
}

// accumulator 把内层 chunk 累积成最终的非流式响应。
type accumulator struct {
	id        string
	model     string
	created   int64
	content   strings.Builder
	reasoning strings.Builder
	tools     map[int64]*toolState
	finish    string
	usage     map[string]any
	sawAny    bool
	// forceModel 是客户端请求的模型名：出站帧一律用它，压掉上游的内部名。
	forceModel string
}

func newAccumulator() *accumulator {
	return &accumulator{id: newResponseID(), created: time.Now().Unix(), tools: map[int64]*toolState{}}
}

// setModel 预置出站模型名（首帧到达前就能定）。
func (a *accumulator) setModel(model string) { a.forceModel = model }

// add 吃掉一个内层 chunk，返回需要转发给客户端的增量。
func (a *accumulator) add(chunk map[string]any) []delta {
	if id, ok := chunk["id"].(string); ok && id != "" {
		a.id = id
	}
	if model, ok := chunk["model"].(string); ok && model != "" {
		a.model = model
	}
	if a.forceModel != "" {
		a.model = a.forceModel
	}
	if created, ok := intOf(chunk["created"]); ok && created > 0 {
		a.created = int64(created)
	}
	if usage, ok := chunk["usage"].(map[string]any); ok {
		a.usage = usage
	}
	choices, _ := chunk["choices"].([]any)
	if len(choices) == 0 {
		return nil
	}
	choice, _ := choices[0].(map[string]any)
	if choice == nil {
		return nil
	}
	if finish, ok := choice["finish_reason"].(string); ok && finish != "" {
		a.finish = finish
	}
	d, _ := choice["delta"].(map[string]any)
	if d == nil {
		return nil
	}
	out := []delta{}
	if reasoning, ok := d["reasoning_content"].(string); ok && reasoning != "" {
		cleaned := stripThinkingTags(reasoning)
		if cleaned != "" {
			a.reasoning.WriteString(cleaned)
			out = append(out, delta{kind: deltaReasoning, text: cleaned})
			a.sawAny = true
		}
	}
	if content, ok := d["content"].(string); ok && content != "" {
		a.content.WriteString(content)
		out = append(out, delta{kind: deltaContent, text: content})
		a.sawAny = true
	}
	if calls, ok := d["tool_calls"].([]any); ok {
		for _, raw := range calls {
			call, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			index, _ := asInt64(call["index"])
			state := a.tools[index]
			if state == nil {
				state = &toolState{}
				a.tools[index] = state
			}
			id, _ := call["id"].(string)
			if id != "" {
				state.id = id
			}
			function, _ := call["function"].(map[string]any)
			name, _ := function["name"].(string)
			if name != "" {
				state.name = name
			}
			args, _ := function["arguments"].(string)
			state.arguments.WriteString(args)
			out = append(out, delta{kind: deltaToolCall, index: index, id: id, name: name, arguments: args})
			a.sawAny = true
		}
	}
	return out
}

// result 组装非流式 chat.completion。
func (a *accumulator) result() map[string]any {
	message := map[string]any{"role": "assistant", "content": a.content.String()}
	if a.reasoning.Len() > 0 {
		message["reasoning_content"] = a.reasoning.String()
	}
	if len(a.tools) > 0 {
		indexes := make([]int64, 0, len(a.tools))
		for index := range a.tools {
			indexes = append(indexes, index)
		}
		sort.Slice(indexes, func(i, j int) bool { return indexes[i] < indexes[j] })
		calls := make([]any, 0, len(indexes))
		for _, index := range indexes {
			state := a.tools[index]
			args := state.arguments.String()
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			calls = append(calls, map[string]any{
				"id":   state.id,
				"type": "function",
				"function": map[string]any{
					"name":      state.name,
					"arguments": args,
				},
			})
		}
		message["tool_calls"] = calls
	}
	finish := a.finish
	if len(a.tools) > 0 {
		finish = "tool_calls"
	}
	if finish == "" {
		finish = "stop"
	}
	usage := a.usage
	if usage == nil {
		usage = map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}
	}
	return map[string]any{
		"id":      a.id,
		"object":  "chat.completion",
		"created": a.created,
		"model":   a.model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": finish,
		}},
		"usage": usage,
	}
}

// final 产出非流式结果；没有 finish_reason 时按截断失败。
//
// 非流式也要这条判据：客户端拿到的是一份「完整」JSON，一旦把截断的内容当完整
// 回复，它没有任何线索能发现。
func (a *accumulator) final() (map[string]any, error) {
	if a.finish == "" {
		return nil, ErrStreamInterrupted
	}
	return a.result(), nil
}

// delta 是一条要写给客户端的增量。
type delta struct {
	kind      int
	text      string
	index     int64
	id        string
	name      string
	arguments string
}

const (
	deltaContent = iota
	deltaReasoning
	deltaToolCall
)

// ---------------------------------------------------------------------------
// 非流式

// Aggregate 把上游 SSE 汇聚成一个 chat.completion 对象。
func Aggregate(r io.Reader, model string) (map[string]any, error) {
	acc := newAccumulator()
	acc.setModel(model)
	buf := &lineBuffer{}
	reader := bufio.NewReaderSize(r, 64*1024)
	handle := func(data string) (map[string]any, bool, error) {
		event := parseSSELine(data)
		switch event.Kind {
		case sseError:
			return nil, true, (&StreamError{KindValue: event.Class, Status: event.Status, Msg: event.Raw,
				RetryAfterSecs: event.RetryAfterSecs, ServiceUnavailable: event.ServiceUnavailable,
				BizCode: event.BizCode}).AsError()
		case sseDone:
			if !acc.sawAny {
				return nil, true, ErrEmptyStream
			}
			out, ferr := acc.final()
			return out, true, ferr
		case sseChunk:
			acc.add(event.Chunk)
		}
		return nil, false, nil
	}
	for {
		raw, err := reader.ReadBytes('\n')
		if len(raw) > 0 {
			for _, data := range buf.push(raw) {
				if out, done, herr := handle(data); herr != nil {
					return nil, herr
				} else if done {
					return out, nil
				}
			}
		}
		if err == io.EOF {
			for _, data := range buf.finish() {
				if out, done, herr := handle(data); herr != nil {
					return nil, herr
				} else if done {
					return out, nil
				}
			}
			if !acc.sawAny {
				return nil, ErrEmptyStream
			}
			return acc.final()
		}
		if err != nil {
			return nil, err
		}
	}
}

// ---------------------------------------------------------------------------
// 流式

// Stream 转发 SSE（不关心错误回调）。
func Stream(w http.ResponseWriter, r io.Reader, model string) error {
	_, err := StreamWithError(w, r, nil, model)
	return err
}

// StreamWithError 把上游的内层 chunk 转成 OpenAI SSE 帧写给客户端。
//
// 遇到流内业务错误时回调 onErr（非 nil）并注入错误帧收尾；返回末帧 usage。
// model 是客户端请求的模型名：上游会把帧里的 model 换成它的内部名，出站帧
// 必须改回来（否则客户端会看到 "raccoon-8c4485" 这种它不认识的名字）。
func StreamWithError(w http.ResponseWriter, r io.Reader, onErr func(*StreamError), model string) (map[string]any, error) {
	return StreamWithErrorMode(w, r, onErr, model, true)
}

// StreamWithErrorMode 是 StreamWithError 的全量形态：promote 指定思考兜底模式。
//
// 默认值（promote=true）与 upstream.reasoning_fallback 的默认值一致；调用方手里
// 有 *Client 时应传 RequestOpts().PromoteReasoning()，这样配置切到 error 才生效。
func StreamWithErrorMode(w http.ResponseWriter, r io.Reader, onErr func(*StreamError),
	model string, promote bool) (map[string]any, error) {
	fl, _ := w.(http.Flusher)
	var wrote bool
	ensureHeaders := func() {
		if wrote {
			return
		}
		wrote = true
		h := w.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		h.Set("Connection", "keep-alive")
		h.Set("X-Accel-Buffering", "no")
	}
	write := func(frame map[string]any) error {
		ensureHeaders()
		raw, err := json.Marshal(frame)
		if err != nil {
			return err
		}
		if _, err := io.WriteString(w, "data: "+string(raw)+"\n\n"); err != nil {
			return err
		}
		if fl != nil {
			fl.Flush()
		}
		return nil
	}
	writeRaw := func(s string) error {
		ensureHeaders()
		if _, err := io.WriteString(w, s); err != nil {
			return err
		}
		if fl != nil {
			fl.Flush()
		}
		return nil
	}

	acc := newAccumulator()
	acc.setModel(model)
	guard := &reasoningGuard{}
	roleSent := false
	frame := func(d map[string]any, finish string) map[string]any {
		choice := map[string]any{"index": 0, "delta": d}
		if finish != "" {
			choice["finish_reason"] = finish
		}
		return map[string]any{
			"id":      acc.id,
			"object":  "chat.completion.chunk",
			"created": acc.created,
			"model":   acc.model,
			"choices": []any{choice},
		}
	}
	// send 写一帧；首帧前补 role（OpenAI 客户端按它认领流）。
	send := func(d map[string]any, finish string) error {
		if !roleSent {
			roleSent = true
			if err := write(frame(map[string]any{"role": "assistant", "content": ""}, "")); err != nil {
				return err
			}
		}
		chunk := frame(d, finish)
		if acc.usage != nil && finish != "" {
			chunk["usage"] = acc.usage
		}
		return write(chunk)
	}
	done := func() error { return writeRaw("data: [DONE]\n\n") }
	// fail 写一帧标准四键错误并收尾。首包已发时 HTTP 状态改不了，这是唯一能让
	// 客户端知道「内容不完整 / 这次失败」的通道；不能把 error 塞进 delta，
	// 客户端只会看到一条空的正常回复。
	fail := func(code, typ, msg string) {
		_ = write(map[string]any{"error": map[string]any{
			"message": msg,
			"type":    typ,
			"param":   nil,
			"code":    code,
		}})
		_ = done()
	}

	handle := func(event sseEvent) (bool, error) {
		switch event.Kind {
		case sseError:
			se := &StreamError{KindValue: event.Class, Status: event.Status, Msg: event.Message,
				RetryAfterSecs: event.RetryAfterSecs, ServiceUnavailable: event.ServiceUnavailable,
				BizCode: event.BizCode}
			if onErr != nil {
				onErr(se)
			}
			if !wrote {
				// 一个字节都没发：让调用方决定换号重试。
				return true, se.AsError()
			}
			code, typ, msg := publicStreamError(event.Class)
			fail(code, typ, msg)
			// 一定要把错误交回上层：以前这里 return nil，流内错误会被记成成功，
			// 账号不冷却、面板成功率虚高。
			return true, se.AsError()
		case sseDone:
			return true, nil
		case sseChunk:
			deltas := acc.add(event.Chunk)
			for _, d := range deltas {
				if d.kind != deltaReasoning {
					continue
				}
				hit := guard.Push(d.text)
				if hit == nil {
					continue
				}
				// 思考链机械复读：模型侧问题，不罚号，但要把这段流掐掉——
				// 否则客户端会一直等一段永远重复的思考。
				se := &StreamError{KindValue: ErrReasoningLoop, Status: 502,
					Msg:     "思考链复读（" + hit.Kind + "：" + hit.Detail + "），已中断本次生成",
					BizCode: 0} // 网关自造错误：没有上游业务码，不许复制别人的
				if onErr != nil {
					onErr(se)
				}
				fail("upstream_reasoning_loop", "server_error", se.Msg)
				return true, se.AsError()
			}
			for _, d := range deltas {
				payload := map[string]any{}
				switch d.kind {
				case deltaReasoning:
					payload["reasoning_content"] = d.text
				case deltaToolCall:
					call := map[string]any{"index": d.index, "type": "function", "function": map[string]any{}}
					if d.id != "" {
						call["id"] = d.id
					}
					if d.name != "" {
						call["function"].(map[string]any)["name"] = d.name
					}
					if d.arguments != "" {
						call["function"].(map[string]any)["arguments"] = d.arguments
					}
					payload["tool_calls"] = []any{call}
				default:
					payload["content"] = d.text
				}
				if err := send(payload, ""); err != nil {
					return true, err
				}
			}
		}
		return false, nil
	}

	buf := &lineBuffer{}
	reader := bufio.NewReaderSize(r, 64*1024)
	for {
		raw, err := reader.ReadBytes('\n')
		if len(raw) > 0 {
			for _, data := range buf.push(raw) {
				stop, herr := handle(parseSSELine(data))
				if herr != nil {
					return nil, herr
				}
				if stop {
					return finishStream(acc, send, done, fail, promote)
				}
			}
		}
		if err == io.EOF {
			for _, data := range buf.finish() {
				stop, herr := handle(parseSSELine(data))
				if herr != nil {
					return nil, herr
				}
				if stop {
					return finishStream(acc, send, done, fail, promote)
				}
			}
			return finishStream(acc, send, done, fail, promote)
		}
		if err != nil {
			return nil, err
		}
	}
}

// publicStreamError 把流内错误映射成公开四键。
//
// 文案固定、不回显上游原文：原文里可能带账号、内部域名或请求 ID。原文留在
// 网关日志（serveStream 的 errMsg）里给运维看，不往客户端吐。
func publicStreamError(k ErrKind) (code, typ, msg string) {
	switch k {
	case ErrPlanLimit:
		return "insufficient_quota", "rate_limit_error", "上游账号额度不足，请稍后重试"
	case ErrSoftRate:
		return "rate_limit_exceeded", "rate_limit_error", "上游限流，请稍后重试"
	case ErrAccountLocked:
		// 与 ErrSoftRate 一字不差：对外只有一种 429 文案。上游原文里的
		// 「账号已临时限制使用」只进日志、面板明细与 last_error。
		return "rate_limit_exceeded", "rate_limit_error", "上游限流，请稍后重试"
	case ErrClient:
		return "invalid_request", "invalid_request_error", "上游拒绝了本次请求（参数不合法）"
	case ErrSessionDead:
		return "account_session_expired", "server_error", "上游账号登录态已失效，请重新登录"
	}
	return "upstream_error", "api_error", "上游返回错误，请稍后重试"
}

// finishStream 收尾：空流报错（调用方还能换号）、缺终态按截断报错，
// 否则补 finish_reason 与 [DONE]。
//
// promote 来自调用方的 thinking 兜底配置：正文为空但有思考时，把思考原文补发成
// 一帧正文再收尾。判据**不看 finish 值**——stop 与 length 都会出现「只有思考没有
// 正文」，把它写死成 length 会让 stop 场景继续静默返回空回复。
func finishStream(acc *accumulator, send func(map[string]any, string) error, done func() error,
	fail func(code, typ, msg string), promote bool) (map[string]any, error) {
	if !acc.sawAny && acc.finish == "" {
		return nil, ErrEmptyStream
	}
	// 先判截断再谈 tools：工具流没给 finish_reason 同样可能是参数被截断，
	// 不能因为「有 tool_calls」就默认完整。
	if acc.finish == "" {
		fail("stream_interrupted", "api_error", "上游流在给出 finish_reason 之前结束，内容可能不完整")
		return acc.usage, ErrStreamInterrupted
	}
	finish := acc.finish
	if len(acc.tools) > 0 {
		finish = "tool_calls"
	}
	// 思考吃光额度：正文一个字都没有，只发了思考。这时代码层面没有 error，
	// 客户端会收到一个「空的正常回复」。
	if acc.content.Len() == 0 && acc.reasoning.Len() > 0 && len(acc.tools) == 0 {
		if promote {
			// reasoning 在 add 时已剥过标签，这里再剥一次是给「标签被拆到多个
			// delta 里」的残留善后；去标签后只剩空白＝没有可补的正文，回落报错。
			text := stripThinkingTags(acc.reasoning.String())
			if strings.TrimSpace(text) != "" {
				log.Printf("[sse] 正文为空、思考非空，已把思考原文补发为正文（finish_reason=%s，%d 字）",
					finish, len([]rune(text)))
				// 帧序固定：角色帧（send 内部惰性补写）→ 补发帧 → finish 帧 → [DONE]。
				// 补发帧不带 finish_reason，否则客户端会提前认定流结束。
				if err := send(map[string]any{"content": text}, ""); err != nil {
					return nil, err
				}
				if err := send(map[string]any{}, finish); err != nil {
					return nil, err
				}
				if err := done(); err != nil {
					return nil, err
				}
				return acc.usage, nil
			}
		}
		fail("reasoning_exhausted", "invalid_request_error",
			"思考耗尽输出额度：模型把 max_tokens 全用于思考，正文为空。请提高 max_tokens 后重试")
		return acc.usage, ErrReasoningExhausted
	}
	if err := send(map[string]any{}, finish); err != nil {
		return nil, err
	}
	if err := done(); err != nil {
		return nil, err
	}
	return acc.usage, nil
}

// newResponseID 生成 chatcmpl-<24 hex>。
func newResponseID() string {
	uuid := randomUUIDOrEmpty()
	compact := strings.ReplaceAll(uuid, "-", "")
	if len(compact) > 24 {
		compact = compact[:24]
	}
	if compact == "" {
		return fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	}
	return "chatcmpl-" + compact
}

// stripThinkingTags 去掉文本里可能包裹思考内容的标签。
func stripThinkingTags(text string) string {
	out := text
	for _, pair := range thinkTags {
		out = strings.ReplaceAll(out, pair[0], "")
		out = strings.ReplaceAll(out, pair[1], "")
	}
	return out
}
