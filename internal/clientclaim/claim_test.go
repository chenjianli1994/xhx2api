package clientclaim

import (
	"context"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

// TestParseClaimButtonHit 覆盖「按钮被别的元素盖住」这条分支的解析。
//
// 2026-12-09 的真实事故：客户端冷启动提示弹窗盖住「领取积分」，按坐标点下去
// 打在弹窗上把它关掉，按钮一次没被点，页面还不报错。现在 JS 侧用
// `document.elementFromPoint` 判命中，命中不了就带 blocker 回来，Go 侧必须先关
// 遮挡再重试，绝不盲点。
func TestParseClaimButtonHit(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantHit bool
		wantX   int
		blocker string
	}{
		{"命中", `{"x":196,"y":584,"hit":true}`, true, 196, ""},
		{"被盖住", `{"x":196,"y":584,"hit":false,"blocker":"div.modal-mask"}`, false, 196, "div.modal-mask"},
		{"旧格式没有 hit 字段", `{"x":10,"y":20}`, false, 10, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cb, err := parseClaimButton(c.raw)
			if err != nil {
				t.Fatalf("解析失败: %v", err)
			}
			if cb.Hit != c.wantHit || cb.X != c.wantX || cb.Blocker != c.blocker {
				t.Fatalf("解析结果 = %+v，期望 hit=%v x=%d blocker=%q", cb, c.wantHit, c.wantX, c.blocker)
			}
		})
	}
}

func TestParseClaimButtonRejectsBadInput(t *testing.T) {
	for _, raw := range []string{"", "   ", "not-json", "{}trailing"} {
		if _, err := parseClaimButton(raw); err == nil {
			t.Fatalf("%q 应当解析失败", raw)
		}
	}
	// 空对象是合法 JSON，坐标全 0 且未命中——由调用方按「未命中」处理，不是解析错误。
	if _, err := parseClaimButton(`{}`); err != nil {
		t.Fatalf("空对象不应报解析错误: %v", err)
	}
}

// TestSameButton 验证「坐标稳定」的判定：坐标相同**且第二次命中**才算稳定。
//
// 要求第二次也命中，是因为被遮挡时坐标照样能取到（元素在 DOM 里就有 rect），
// 只比坐标会把「被弹窗盖住的同一坐标」当成稳定。
func TestSameButton(t *testing.T) {
	cases := []struct {
		name string
		a, b string
		want bool
	}{
		{"两次都命中且同坐标", `{"x":1,"y":2,"hit":true}`, `{"x":1,"y":2,"hit":true}`, true},
		{"坐标不同", `{"x":1,"y":2,"hit":true}`, `{"x":1,"y":9,"hit":true}`, false},
		{"第二次未命中", `{"x":1,"y":2,"hit":true}`, `{"x":1,"y":2,"hit":false}`, false},
		{"第二次缺 hit", `{"x":1,"y":2,"hit":true}`, `{"x":1,"y":2}`, false},
		{"两边都解析不了但字符串相同", `bad`, `bad`, true},
		{"两边都解析不了且不同", `bad`, `worse`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := sameButton(c.a, c.b); got != c.want {
				t.Fatalf("sameButton(%s, %s) = %v，期望 %v", c.a, c.b, got, c.want)
			}
		})
	}
}

// TestClaimDailySerializes 验证包级锁：持锁期间 ClaimDaily 不会进入关键段。
//
// 为什么锁在包里而不是调用方：客户端是单实例 + 单个 auth.json，而入口有两条
// ——定时/全部签到走 scheduler.claimViaClient，面板单号签到直接调 ClaimDaily。
// 只锁其中一条时两边同时跑会互相覆盖凭证（2026-12-11 复盘）。
func TestClaimDailySerializes(t *testing.T) {
	claimMu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := ClaimDaily(context.Background(), auth.Data{UID: "u1", AccessToken: "tok"},
			Options{ExePath: `C:\nonexistent\xhx-test.exe`})
		done <- err
	}()

	select {
	case err := <-done:
		claimMu.Unlock()
		t.Fatalf("ClaimDaily 没有等待锁就先执行了（err=%v）", err)
	case <-time.After(150 * time.Millisecond):
	}

	claimMu.Unlock()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("exe 不存在时应当报错")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("解锁后 ClaimDaily 仍未返回")
	}
}

// TestClaimDailyUnlockedWhenIdle 确认正常路径没有死锁（连续两次调用都能返回）。
func TestClaimDailyUnlockedWhenIdle(t *testing.T) {
	for i := 0; i < 2; i++ {
		if _, err := ClaimDaily(context.Background(), auth.Data{UID: "u1", AccessToken: "tok"},
			Options{ExePath: `C:\nonexistent\xhx-test.exe`}); err == nil {
			t.Fatal("exe 不存在时应当报错")
		}
	}
}
