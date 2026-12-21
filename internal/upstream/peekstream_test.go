package upstream

import (
	"io"
	"strings"
	"testing"
	"time"
)

// peekFrame 只看首帧就必须返回，不能等整个流结束。
//
// 2026-12-21 线上现象：客户端直连上游是增量的（实测 90 个块铺开 4.1 秒），
// 但走网关时首字节要等整段生成完、之后 16ms 内一次性收到全部内容。
// 根因是 peekFrame 结尾用 io.ReadAll 把 reader 抽干，整个响应先落进内存。
// 这个测试用 io.Pipe 卡住第二帧：抽干实现会在这里超时。
func TestPeekFrameDoesNotDrainStream(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	r := newPeekReader(pr)

	type result struct {
		ev  sseEvent
		err error
	}
	got := make(chan result, 1)
	go func() {
		ev, err := r.peekFrame()
		got <- result{ev: ev, err: err}
	}()

	if _, err := pw.Write([]byte("data: {\"a\":1}\n\n")); err != nil {
		t.Fatalf("写首帧: %v", err)
	}

	select {
	case res := <-got:
		if res.err != nil {
			t.Fatalf("peekFrame: %v", res.err)
		}
		if res.ev.Kind != sseChunk {
			t.Fatalf("首帧解析 = %+v", res.ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("peekFrame 在首帧之后仍阻塞——说明把整个流抽干了，网关会退化成非增量")
	}

	// 剩下的帧必须还能从 stream() 读到（重放首帧 + 继续读上游）。
	// 写入放在 goroutine：io.Pipe 是同步管道，没人读时 Write 会一直阻塞。
	go func() {
		_, _ = pw.Write([]byte("data: [DONE]\n\n"))
		_ = pw.Close()
	}()

	rest, err := io.ReadAll(r.stream())
	if err != nil {
		t.Fatalf("重放读: %v", err)
	}
	text := string(rest)
	if !strings.Contains(text, `"a":1`) || !strings.Contains(text, "[DONE]") {
		t.Fatalf("重放内容不完整: %q", text)
	}
}
