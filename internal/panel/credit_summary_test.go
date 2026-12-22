package panel

import (
	"strings"
	"testing"
)

func TestSummarizeCreditSpendPrefersRealSamples(t *testing.T) {
	got := summarizeCreditSpend([]accountView{
		{TodaySpent: 10.2, TodaySpentReal: true, TodayCredits: 900},
		{TodaySpent: 2.34, TodaySpentReal: true, TodayCredits: 120},
		{TodaySpent: 999, TodaySpentReal: false, TodayCredits: 480},
	})
	if got.Spent != 12.54 || !got.Real || got.RealAccounts != 2 || got.TotalAccounts != 3 {
		t.Fatalf("真实采样合计不对：%+v（期望 spent=12.54 real=true real_accounts=2 total_accounts=3）", got)
	}
}

func TestSummarizeCreditSpendFallsBackToEstimate(t *testing.T) {
	got := summarizeCreditSpend([]accountView{
		{TodaySpent: 99, TodaySpentReal: false, TodayCredits: 3.2},
		{TodayCredits: 1.806},
	})
	if got.Spent != 5.01 || got.Real || got.RealAccounts != 0 || got.TotalAccounts != 2 {
		t.Fatalf("无真实采样时应退回估算合计：%+v（期望 spent=5.01 real=false real_accounts=0 total_accounts=2）", got)
	}
}

func TestSummarizeCreditSpendEmpty(t *testing.T) {
	got := summarizeCreditSpend(nil)
	if got.Spent != 0 || got.Real || got.RealAccounts != 0 || got.TotalAccounts != 0 {
		t.Fatalf("空账号池应为零值：%+v", got)
	}
}

func TestCreditSummaryCardContract(t *testing.T) {
	html := readPanelAsset(t, "index.html")
	if !strings.Contains(html, `<div class="cards seven" id="cards"></div>`) {
		t.Fatal("账号页统计卡应切到 seven 布局（新增消耗积分后共 7 张卡）")
	}

	js := readPanelAsset(t, "app.js")
	body := jsFuncBody(t, js, "renderCards")
	for _, want := range []string{
		"o.credit_summary",
		`label: "今日消耗积分"`,
		"fmtInt(spent)",
		"真实消耗 · ${sampledAccounts}/${totalAccounts} 号有采样",
		"估算 · 尚无余额采样",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("renderCards 缺少消耗积分卡契约片段 %q", want)
		}
	}
	tokenAt := strings.Index(body, `label: "Token 总量"`)
	creditAt := strings.Index(body, `label: "今日消耗积分"`)
	uptimeAt := strings.Index(body, `label: "运行时长"`)
	if !(tokenAt >= 0 && tokenAt < creditAt && creditAt < uptimeAt) {
		t.Fatalf("消耗积分卡应位于 Token 总量与运行时长之间（pos %d/%d/%d）", tokenAt, creditAt, uptimeAt)
	}

	css := readPanelAsset(t, "style.css")
	for _, want := range []string{
		".cards.seven { grid-template-columns: repeat(7, minmax(0, 1fr)); }",
		".cards.seven { grid-template-columns: repeat(4, minmax(0, 1fr)); }",
		".cards.seven { grid-template-columns: repeat(2, minmax(0, 1fr)); }",
		".cards.seven > .card:last-child:nth-child(odd) { grid-column: span 2; }",
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("style.css 缺少 7 卡响应式规则 %q", want)
		}
	}
}
