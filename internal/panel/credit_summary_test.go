package panel

import (
	"strings"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/usage"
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

// TestTodayTotalsSumsAccounts 守的是「今日统计卡」的口径：按账号按天表汇总，
// 与账号表「今日调用」同源；nil 记录器返回全零而不是 panic。
func TestTodayTotalsSumsAccounts(t *testing.T) {
	if r, f, tk, u := todayTotals(nil); r != 0 || f != 0 || tk != 0 || u != 0 {
		t.Fatalf("nil 记录器应返回全零，得到 %d/%d/%d/%d", r, f, tk, u)
	}

	rec := usage.New("")
	now := time.Now()
	rec.Record(usage.Event{UID: "a", Time: now, Total: 100, Status: 200})
	rec.Record(usage.Event{UID: "b", Time: now, Total: 250, Status: 200})
	rec.Record(usage.Event{UID: "b", Time: now, Total: 50, Status: 500})

	r, f, tk, _ := todayTotals(rec)
	if r != 3 || f != 1 || tk != 400 {
		t.Fatalf("今日汇总不对：requests=%d failures=%d tokens=%d（期望 3/1/400）", r, f, tk)
	}
}

func TestCreditSummaryCardContract(t *testing.T) {
	html := readPanelAsset(t, "index.html")
	if !strings.Contains(html, `<div class="cards six" id="cards"></div>`) {
		t.Fatal("账号页统计卡应为 6 张（去掉运行时长后）")
	}

	js := readPanelAsset(t, "app.js")
	body := jsFuncBody(t, js, "renderCards")
	for _, want := range []string{
		"o.credit_summary",
		"o.today_requests",
		"o.today_failures",
		"o.today_tokens",
		`label: "今日请求"`,
		`label: "今日成功率"`,
		`label: "今日 Token"`,
		`label: "今日消耗积分"`,
		"fmtInt(spent)",
		"真实消耗 · ${sampledAccounts}/${totalAccounts} 号有采样",
		"估算 · 尚无余额采样",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("renderCards 缺少今日口径卡契约片段 %q", want)
		}
	}
	// 运行时长卡已删除：顶部卡片一律今日口径，实时量只有在途请求且显式标注。
	if strings.Contains(body, `label: "运行时长"`) || strings.Contains(body, "o.uptime_s") {
		t.Fatal("运行时长卡应已移除")
	}
	tokenAt := strings.Index(body, `label: "今日 Token"`)
	creditAt := strings.Index(body, `label: "今日消耗积分"`)
	if !(tokenAt >= 0 && creditAt > tokenAt) {
		t.Fatalf("消耗积分卡应位于今日 Token 之后（pos %d/%d）", tokenAt, creditAt)
	}

	css := readPanelAsset(t, "style.css")
	for _, want := range []string{
		".cards.six { grid-template-columns: repeat(6, minmax(0, 1fr)); }",
		".cards.six { grid-template-columns: repeat(3, minmax(0, 1fr)); }",
		".cards.six { grid-template-columns: repeat(2, minmax(0, 1fr)); }",
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("style.css 缺少 6 卡响应式规则 %q", want)
		}
	}
	if strings.Contains(css, ".cards.seven") {
		t.Fatal("旧 7 列样式应已移除")
	}
}
