// claim_click_test.go 守「点领取不能点到活动卡片」这条判据的纯逻辑部分：
// 页面被导航走必须与「进入领取中」区分开，否则误点会被当成领取成功、
// 后续 60 秒空等到超时。浏览器交互本身靠实机回归，这里只钉判定。
package clientclaim

import "testing"

func TestGoneMeansNavigated(t *testing.T) {
	const claim = "raccoon-desktop://shell/local-agent/pages/claim"
	cases := []struct {
		name   string
		before string
		after  string
		want   bool
	}{
		{"同一页面按钮消失=进入领取中", claim, claim, false},
		{"跳到活动页=点错", claim, "raccoon-desktop://shell/local-agent/pages/webview?url=https%3A%2F%2Fxiaohuanxiong.com", true},
		{"读不到点击前地址时不判点错", "", claim, false},
		{"导航中读不到当前地址时不判点错", claim, "", false},
		{"两边都读不到时不判点错", "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := goneMeansNavigated(c.before, c.after); got != c.want {
				t.Fatalf("goneMeansNavigated(%q, %q) = %v，期望 %v", c.before, c.after, got, c.want)
			}
		})
	}
}

func TestBlockerName(t *testing.T) {
	if got := blockerName(""); got != "未知元素" {
		t.Fatalf("空遮挡物应回落为「未知元素」，实际 %q", got)
	}
	if got := blockerName("div.activity-card"); got != "div.activity-card" {
		t.Fatalf("非空遮挡物应原样返回，实际 %q", got)
	}
}
