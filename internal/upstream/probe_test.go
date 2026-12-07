package upstream

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// 「测连通」的四档必须只由错误类别决定，不能靠报文里恰好出现某个词——
// 否则上游改文案，面板就会把「被限流」说成「账号掉线」，用户去重新登录一个
// 本来还能用的号。
func TestProbeStateTable(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ProbeOK},
		{"401 掉线", &Error{Kind: ErrSessionDead, Status: 401, Msg: "invalid token"}, ProbeDead},
		{"429 限流", &Error{Kind: ErrSoftRate, Status: 429, Msg: "too many"}, ProbeLimited},
		{"额度不足", &Error{Kind: ErrPlanLimit, Status: 402, Msg: "quota"}, ProbeLimited},
		{"5xx", &Error{Kind: ErrServer, Status: 500, Msg: "boom"}, ProbeUnknown},
		{"网关超时", &Error{Kind: ErrGateway, Status: 504, Msg: "timeout"}, ProbeUnknown},
		{"404", &Error{Kind: ErrNotFound, Status: 404, Msg: "nope"}, ProbeUnknown},
		{"拨号失败", errors.New("dial tcp: connect: connection refused"), ProbeUnknown},
		{"包装后的掉线", fmt.Errorf("读资料: %w", &Error{Kind: ErrSessionDead, Status: 403}), ProbeDead},
	}
	for _, c := range cases {
		if got := probeState(c.err); got != c.want {
			t.Fatalf("%s: probeState = %s, want %s", c.name, got, c.want)
		}
	}
}

// 截断必须按字符，不能按字节：上游报文常带中文，按字节切会留下半个 UTF-8
// 序列，面板 JSON 编码直接失败，用户看到的是「测连通」按钮报 500。
func TestTruncateMsgKeepsUTF8(t *testing.T) {
	msg := strings.Repeat("限流", 400) // 800 个字符
	got := truncateMsg(msg, 300)
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("截断后应当带省略号: %q", got[len(got)-8:])
	}
	rs := []rune(got)
	if len(rs) != 301 { // 300 个字符 + 一个省略号
		t.Fatalf("runes = %d, want 301", len(rs))
	}
	for i, r := range rs[:300] {
		if r != '限' && r != '流' {
			t.Fatalf("第 %d 个字符被切坏了: %q", i, r)
		}
	}
	if short := truncateMsg("短", 300); short != "短" {
		t.Fatalf("不该截断短的: %q", short)
	}
}
