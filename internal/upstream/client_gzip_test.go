package upstream

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

// gzipTestBody 造一个确定性的对话请求体（内容重复度高，压缩后明显更小）。
func gzipTestBody(n int) []byte {
	prefix := `{"model":"m","messages":[{"role":"user","content":"`
	suffix := `"}]}`
	fill := n - len(prefix) - len(suffix)
	if fill < 0 {
		fill = 0
	}
	return []byte(prefix + strings.Repeat("a", fill) + suffix)
}

func gunzip(t *testing.T, raw []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("不是合法 gzip：%v", err)
	}
	defer zr.Close()
	plain, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("解压失败：%v", err)
	}
	return plain
}

// TestEncodeRequestBodyThreshold 直接打 encodeRequestBody 的三条分支：
// 阈值以下原样发、阈值以上 gzip、DisableGzip 一律不压。
//
// 走通路径（ChatStreamMeta）只间接覆盖「开了且够大」这一种，阈值边界与禁用
// 分支此前没有任何断言——而它们正是「大请求体才压」这条策略的全部内容。
func TestEncodeRequestBodyThreshold(t *testing.T) {
	const min = 512

	setup := func(t *testing.T) *Client {
		t.Helper()
		c := New()
		c.SetRequestOptions(RequestOptions{Gzip: true, GzipMinBytes: min})
		return c
	}

	t.Run("低于阈值不压", func(t *testing.T) {
		c := setup(t)
		body := gzipTestBody(min - 1)
		if len(body) != min-1 {
			t.Fatalf("构造长度 = %d，期望 %d", len(body), min-1)
		}
		if c.WouldGzip(body, false) {
			t.Fatal("低于阈值不该压")
		}
		reader, enc := c.encodeRequestBody(body, false)
		if enc != "" {
			t.Fatalf("Content-Encoding = %q，期望空串", enc)
		}
		got, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("读 body: %v", err)
		}
		if !bytes.Equal(got, body) {
			t.Fatalf("未压缩分支改动了 body：len %d != %d", len(got), len(body))
		}
	})

	t.Run("达到阈值压缩", func(t *testing.T) {
		c := setup(t)
		body := gzipTestBody(min)
		if len(body) != min {
			t.Fatalf("构造长度 = %d，期望 %d", len(body), min)
		}
		if !c.WouldGzip(body, false) {
			t.Fatal("达到阈值应该压")
		}
		reader, enc := c.encodeRequestBody(body, false)
		if enc != "gzip" {
			t.Fatalf("Content-Encoding = %q，期望 gzip", enc)
		}
		raw, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("读 body: %v", err)
		}
		if bytes.Equal(raw, body) {
			t.Fatal("声称压缩了，但发出去的还是原文")
		}
		if len(raw) >= len(body) {
			t.Fatalf("压缩后反而更大：%d >= %d", len(raw), len(body))
		}
		if plain := gunzip(t, raw); !bytes.Equal(plain, body) {
			t.Fatalf("解压后与原文不一致：len %d != %d", len(plain), len(body))
		}
	})

	t.Run("DisableGzip 一律不压", func(t *testing.T) {
		c := setup(t)
		body := gzipTestBody(4096)
		if c.WouldGzip(body, true) {
			t.Fatal("DisableGzip 仍判为要压")
		}
		reader, enc := c.encodeRequestBody(body, true)
		if enc != "" {
			t.Fatalf("DisableGzip 下 Content-Encoding = %q，期望空串", enc)
		}
		got, _ := io.ReadAll(reader)
		if !bytes.Equal(got, body) {
			t.Fatalf("DisableGzip 下 body 被改动：len %d != %d", len(got), len(body))
		}
	})

	t.Run("开关关闭时一律不压", func(t *testing.T) {
		c := New()
		c.SetRequestOptions(RequestOptions{Gzip: false, GzipMinBytes: min})
		body := gzipTestBody(4096)
		reader, enc := c.encodeRequestBody(body, false)
		if enc != "" {
			t.Fatalf("开关关闭仍压缩：Content-Encoding = %q", enc)
		}
		got, _ := io.ReadAll(reader)
		if !bytes.Equal(got, body) {
			t.Fatal("开关关闭时 body 被改动")
		}
	})
}

// TestGzipBodyReplayable 守「去压重发」的前提：压缩后的请求必须能从
// GetBody 重建出同样的字节流。
//
// 两条真实路径依赖它：retryDirect（代理出口不通时换直连重发）与任何按
// req.GetBody 重放的中间层。若压缩流直接当 body 传进去，GetBody 为 nil，
// 重发会变成空 body——只在罕见路径上炸，事后最难查。
func TestGzipBodyReplayable(t *testing.T) {
	c := New()
	c.SetRequestOptions(RequestOptions{Gzip: true, GzipMinBytes: 256})
	body := gzipTestBody(4096)

	payload, enc := c.encodeRequestBody(body, false)
	if enc != "gzip" {
		t.Fatalf("Content-Encoding = %q，期望 gzip", enc)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://upstream.test/chat/completions", payload)
	if err != nil {
		t.Fatalf("构造请求：%v", err)
	}
	if enc != "" {
		req.Header.Set("Content-Encoding", enc)
	}
	if req.GetBody == nil {
		t.Fatal("GetBody 为 nil：压缩后的请求无法重放")
	}
	if req.ContentLength <= 0 {
		t.Fatalf("ContentLength = %d，应为压缩后长度", req.ContentLength)
	}

	// 第一次发送：消费原 body。
	wire, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("读第一次 body：%v", err)
	}
	req.Body.Close()
	if !bytes.Equal(gunzip(t, wire), body) {
		t.Fatal("第一次发送的内容解压后与原文不一致")
	}

	// 重放：retryDirect 就是把 GetBody() 的结果塞进克隆请求。
	again, err := req.GetBody()
	if err != nil {
		t.Fatalf("GetBody：%v", err)
	}
	defer again.Close()
	wire2, err := io.ReadAll(again)
	if err != nil {
		t.Fatalf("读重放 body：%v", err)
	}
	if !bytes.Equal(wire2, wire) {
		t.Fatalf("重放字节流与首发送不一致：%d != %d 字节", len(wire2), len(wire))
	}
	if !bytes.Equal(gunzip(t, wire2), body) {
		t.Fatal("重放内容解压后与原文不一致")
	}
	if req.Header.Get("Content-Encoding") != "gzip" {
		t.Fatal("Content-Encoding 在重放请求上丢了")
	}
}
