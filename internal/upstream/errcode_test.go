package upstream

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestStreamErrorAsErrorKeepsBizCode 守 R12：AsError 必须显式复制 BizCode，
// 否则流内错误帧摊成 *Error 后业务码全丢。
func TestStreamErrorAsErrorKeepsBizCode(t *testing.T) {
	se := &StreamError{KindValue: ErrSoftRate, Status: 429, Msg: "上游限流", BizCode: 200109}
	e := se.AsError()
	if e == nil {
		t.Fatal("AsError 不该返回 nil")
	}
	if e.BizCode != 200109 {
		t.Fatalf("*Error.BizCode 应为 200109，实际 %d", e.BizCode)
	}
	if got := CodeOf(e); got != 200109 {
		t.Fatalf("CodeOf(*Error) 应为 200109，实际 %d", got)
	}
	if got := CodeOf(se); got != 200109 {
		t.Fatalf("CodeOf(*StreamError) 应为 200109，实际 %d", got)
	}
	if got := CodeOf(fmt.Errorf("包装一层: %w", se.AsError())); got != 200109 {
		t.Fatalf("包装后的错误也要能取到码，实际 %d", got)
	}
	if got := CodeOf(nil); got != 0 {
		t.Fatalf("nil 错误应返回 0，实际 %d", got)
	}
	if got := CodeOf(&BusinessError{Code: 200109}); got != 200109 {
		t.Fatalf("CodeOf(*BusinessError) 应为 200109，实际 %d", got)
	}
}

// TestAggregateKeepsBizCode 守 F18：非流式聚合路径同样保留业务码
// （错误帧 → StreamError → AsError → *Error）。
func TestAggregateKeepsBizCode(t *testing.T) {
	sse := `data: {"error":{"code":200109,"message":"检测到异常调用或非官方客户端访问"}}` + "\n\n" +
		"data: [DONE]\n\n"
	_, err := Aggregate(strings.NewReader(sse), "test-model")
	if err == nil {
		t.Fatal("错误帧应让 Aggregate 报错")
	}
	if got := CodeOf(err); got != 200109 {
		t.Fatalf("Aggregate 的错误应保留业务码 200109，实际 %d（err=%v）", got, err)
	}
	e, ok := err.(*Error)
	if !ok {
		t.Fatalf("Aggregate 应返回 *Error，实际 %T", err)
	}
	if e.BizCode != 200109 {
		t.Fatalf("*Error.BizCode 应为 200109，实际 %d", e.BizCode)
	}
}

// TestStreamWithErrorKeepsBizCode 守 F19：流式错误帧的业务码要能被 onErr 与返回
// 错误两条路径同时读到；同时公开错误帧仍只有固定四键，不回显业务码。
func TestStreamWithErrorKeepsBizCode(t *testing.T) {
	sse := `data: {"choices":[{"index":0,"delta":{"content":"半"}}]}` + "\n\n" +
		`data: {"code":200109,"message":"检测到异常调用或非官方客户端访问"}` + "\n\n"

	var seen *StreamError
	w, frames, err := runStreamCapture(t, sse, func(se *StreamError) { seen = se })
	if seen == nil {
		t.Fatal("onErr 应收到流内错误")
	}
	if seen.BizCode != 200109 {
		t.Fatalf("onErr 拿到的 StreamError.BizCode 应为 200109，实际 %d", seen.BizCode)
	}
	if err == nil {
		t.Fatal("流内错误必须回传上层，不能被记成成功")
	}
	if got := CodeOf(err); got != 200109 {
		t.Fatalf("返回错误应保留业务码 200109，实际 %d", got)
	}

	body := w.Body.String()
	if strings.Contains(body, "200109") {
		t.Fatalf("公开错误体不许回显业务码：%s", body)
	}
	last := decodeFrame(t, frames[len(frames)-2])
	errObj, _ := last["error"].(map[string]any)
	if errObj == nil {
		t.Fatalf("倒数第二帧应为 error 帧，实际 %v", last)
	}
	if len(errObj) != 4 {
		t.Fatalf("公开错误帧应只有 message/type/param/code 四键，实际 %v", errObj)
	}
	for _, key := range []string{"message", "type", "param", "code"} {
		if _, ok := errObj[key]; !ok {
			t.Fatalf("公开错误帧缺键 %s：%v", key, errObj)
		}
	}
	if frames[len(frames)-1] != "[DONE]" {
		t.Fatalf("错误帧之后应以 [DONE] 收尾，实际 %q", frames[len(frames)-1])
	}
}

// TestWithCodeFormat 守 F21：码做前缀；code <= 0 时一字不改。
func TestWithCodeFormat(t *testing.T) {
	cases := []struct {
		msg  string
		code int
		want string
	}{
		{"检测到异常调用", 200109, "[200109] 检测到异常调用"},
		{"检测到异常调用", 0, "检测到异常调用"},
		{"检测到异常调用", -1, "检测到异常调用"},
		{"", 200109, "[200109] "},
	}
	for _, tc := range cases {
		if got := WithCode(tc.msg, tc.code); got != tc.want {
			t.Fatalf("WithCode(%q, %d) = %q，期望 %q", tc.msg, tc.code, got, tc.want)
		}
	}
}

// TestParseSSELineCarriesBizCode 守错误帧解析：两种上游形态都要把码带出来，
// 非数字 code 不当作业务码。
func TestParseSSELineCarriesBizCode(t *testing.T) {
	cases := []struct {
		name string
		line string
		want int
	}{
		{"错误对象形态", `{"error":{"code":200109,"message":"检测到异常调用或非官方客户端访问"}}`, 200109},
		{"信封形态", `{"code":200109,"message":"检测到异常调用或非官方客户端访问"}`, 200109},
		{"无码", `{"error":{"message":"上游服务异常"}}`, 0},
		{"字符串码", `{"error":{"code":"invalid_request_error"}}`, 0},
	}
	for _, tc := range cases {
		event := parseSSELine(tc.line)
		if event.Kind != sseError {
			t.Fatalf("%s：应解析成错误帧，实际 kind=%v", tc.name, event.Kind)
		}
		if event.BizCode != tc.want {
			t.Fatalf("%s：BizCode 应为 %d，实际 %d", tc.name, tc.want, event.BizCode)
		}
	}
}

// runStreamCapture 跑一次流式转换并收集 onErr 回调（promote 用默认值 true）。
func runStreamCapture(t *testing.T, sse string, onErr func(*StreamError)) (*httptest.ResponseRecorder, []string, error) {
	t.Helper()
	w := httptest.NewRecorder()
	_, err := StreamWithErrorMode(w, strings.NewReader(sse), onErr, "test-model", true)
	return w, sseFrames(t, w.Body.String()), err
}
