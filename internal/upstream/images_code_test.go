package upstream

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rsfree/xhx2api/internal/auth"
)

// TestPostImageCarriesRequestID 守 F1「全部请求都带请求 id」：生图/改图走
// postImage 而不是 c.do，漏了补头就是唯一一条没有 id 的出站请求。
func TestPostImageCarriesRequestID(t *testing.T) {
	var seen http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"b64_json":"AAAA"}]}`))
	}))
	defer srv.Close()

	c := New()
	c.SetAgentHosts(srv.URL, srv.URL)
	c.SetRequestOptions(RequestOptions{SessionHeader: testSessionHeader, RequestHeader: testRequestHeader})
	a := &auth.Auth{Data: auth.Data{UID: "7000001", AccessToken: "tok"}}

	// ctx 上故意挂着会话键：生图仍只发请求 id。
	ctx := WithSessionID(context.Background(), "sess-img")
	if _, err := c.GenerateImage(ctx, a, []byte(`{"prompt":"猫"}`), ""); err != nil {
		t.Fatalf("GenerateImage: %v", err)
	}
	id := seen.Get(testRequestHeader)
	if id == "" {
		t.Fatal("生图出站缺 X-Request-Id")
	}
	if len(id) != 36 || id[14] != '4' {
		t.Fatalf("X-Request-Id 不是 UUIDv4 形状：%q", id)
	}
	if got := seen.Get(testSessionHeader); got != "" {
		t.Fatalf("生图不该带会话头，实际 %q", got)
	}

	// 关停态（头名为空）时一个都不发。
	seen = nil
	c.SetRequestOptions(RequestOptions{})
	if _, err := c.GenerateImage(context.Background(), a, []byte(`{"prompt":"猫"}`), ""); err != nil {
		t.Fatalf("GenerateImage(关停态): %v", err)
	}
	if got := seen.Get(testRequestHeader); got != "" {
		t.Fatalf("头名空串仍发了请求 id：%q", got)
	}
}

// TestErrorBizCodeFromImageResponse 守 F33：生图失败必须把上游业务码带进
// *Error.BizCode（CodeOf 才非 0），否则 last_error 只剩一句没归因的文案。
func TestErrorBizCodeFromImageResponse(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   int
	}{
		{
			name:   "嵌套字符串码",
			status: 400,
			body:   `{"error":{"code":"200103","message":"prompt 不合法","type":"invalid_request_error"}}`,
			want:   200103,
		},
		{
			name:   "顶层数字码",
			status: 429,
			body:   `{"code":200109,"message":"检测到异常调用"}`,
			want:   200109,
		},
		{
			name:   "HTTP 状态回显不算业务码",
			status: 400,
			body:   `{"error":{"code":"400","message":"bad request"}}`,
			want:   0,
		},
		{
			name:   "非数字码忽略",
			status: 415,
			body:   `{"error":{"code":"unsupported_media_type_error","message":"only multipart/form-data is supported"}}`,
			want:   0,
		},
		{
			name:   "纯文本错误体",
			status: 500,
			body:   `upstream exploded`,
			want:   0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c := New()
			c.SetAgentHosts(srv.URL, srv.URL)
			a := &auth.Auth{Data: auth.Data{UID: "7000001", AccessToken: "tok"}}
			reply, err := c.GenerateImage(context.Background(), a, []byte(`{"prompt":"x"}`), "")
			if err == nil {
				t.Fatalf("HTTP %d 应报错，实际 reply=%+v", tc.status, reply)
			}
			if reply == nil || reply.Status != tc.status {
				t.Fatalf("reply 应带回原始状态码，实际 %+v", reply)
			}
			var ue *Error
			if !errors.As(err, &ue) {
				t.Fatalf("错误不是 *Error：%T %v", err, err)
			}
			if ue.Status != tc.status {
				t.Fatalf("Status = %d，期望 %d", ue.Status, tc.status)
			}
			if got := ue.BizCode; got != tc.want {
				t.Fatalf("BizCode = %d，期望 %d", got, tc.want)
			}
			if got := CodeOf(err); got != tc.want {
				t.Fatalf("CodeOf = %d，期望 %d", got, tc.want)
			}
			// 填码不得改动分类判据：400 仍是「请求有问题」，不是账号故障。
			if tc.status >= 400 && tc.status < 500 && ue.Kind != Classify(tc.status, tc.body) {
				t.Fatalf("Kind 被改动：%v != %v", ue.Kind, Classify(tc.status, tc.body))
			}
		})
	}
}
