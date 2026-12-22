package usage

import (
	"path/filepath"
	"testing"
	"time"
)

// 今天的日界是东八区：容器里 TZ=UTC 时也不能把「今天」算成 UTC 今天，
// 否则每天 08:00 之前记的用量会落到前一天。
func TestRecordKeepsSameDayInShanghai(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	at := time.Date(2026, 12, 6, 23, 30, 0, 0, time.UTC) // 东八区 12-07 07:30
	rec.Record(Event{Time: at, UID: "u1", Account: "号一", Total: 100, Credits: 3})
	if got, want := dayKey(at), "2026-12-07"; got != want {
		t.Fatalf("dayKey(%v)=%s want %s", at, got, want)
	}
	days := rec.AccountDays(7)
	if len(days) != 1 || days[0].Date != "2026-12-07" || days[0].UID != "u1" {
		t.Fatalf("AccountDays=%+v", days)
	}
	if days[0].Credits != 3 || days[0].Requests != 1 {
		t.Fatalf("当天聚合错误: %+v", days[0])
	}
}

// 入账与消费分开记：净增 = 入账 - 消耗，权重倍率按净增分档。
func TestAddIncomeAndNet(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	now := time.Now()
	rec.Record(Event{Time: now, UID: "u1", Account: "号一", Total: 200, Credits: 4})
	rec.AddIncome("u1", "号一", 300, now)

	nets := rec.NetToday()
	if got := nets["u1"]; got != 296 {
		t.Fatalf("净增 = %v, want 296", got)
	}
	byUID := rec.TodayByUID()
	if d := byUID["u1"]; d.Income != 300 || d.Credits != 4 {
		t.Fatalf("TodayByUID=%+v", d)
	}
	if d := byUID["u1"]; d.Net() != 296 {
		t.Fatalf("Net()=%v", d.Net())
	}
}

// 没有记录的账号不能出现在净增表里：调用方要靠「缺失 = 无变化」回落到 ×1，
// 而不是拿到 0 被判成 minus。
func TestNetTodaySkipsAccountsWithoutRecords(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	rec.Record(Event{Time: time.Now(), UID: "u1", Total: 10, Credits: 1})
	rec.AddIncome("u2", "号二", 50, time.Now())
	if _, ok := rec.NetToday()["u3"]; ok {
		t.Fatal("u3 不该出现在净增表里")
	}
	if _, ok := rec.NetToday()["u2"]; !ok {
		t.Fatal("u2 只有入账，也必须出现")
	}
}

// 落盘再读回：每日明细要一起持久化，否则重启后面板历史全空。
func TestFlushAndReloadKeepsAccountDays(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	rec := New(path)
	now := time.Now()
	rec.Record(Event{Time: now, UID: "u1", Account: "号一", Total: 100, Credits: 2})
	rec.AddIncome("u1", "号一", 30, now)
	if err := rec.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	again := New(path)
	days := again.AccountDays(7)
	if len(days) != 1 {
		t.Fatalf("重载后 AccountDays=%+v", days)
	}
	if days[0].Income != 30 || days[0].Credits != 2 {
		t.Fatalf("重载后明细错误: %+v", days[0])
	}
	if got := again.NetToday()["u1"]; got != 28 {
		t.Fatalf("重载后净增 = %v, want 28", got)
	}
}

// 扣费估算：每请求最低 1 分，其余按 0.25 分/千 token × 倍率（2026-12-22 受控实测）。
func TestEstimateCredits(t *testing.T) {
	cases := []struct {
		mult   float64
		tokens int64
		want   float64
	}{
		{1, 16, 1},          // 最低 1 分
		{1, 0, 1},           // 没 token 也是 1
		{1, 4000, 1},        // 4000/1000*0.25 = 1，正好等于下限
		{0.25, 500, 1},      // 默认模型倍率 x0.25：0.0625 → 抬到 1（账单里的常态）
		{0.25, 40000, 2.5},  // 0.25 × 0.25 × 40k/1000 = 2.5
		{0, 100000, 0},      // 限免模型不扣
		{0.75, 20000, 3.75}, // 20*0.25*0.75
	}
	for _, c := range cases {
		if got := EstimateCredits(c.mult, c.tokens); got != c.want {
			t.Errorf("EstimateCredits(%v,%d)=%v want %v", c.mult, c.tokens, got, c.want)
		}
	}
}

func TestMultiplierOf(t *testing.T) {
	cases := map[string]float64{"x1": 1, "x0.75": 0.75, "x0": 0, "": 1, "x2.5": 2.5, "abc": 1}
	for in, want := range cases {
		if got := MultiplierOf(in); got != want {
			t.Errorf("MultiplierOf(%q)=%v want %v", in, got, want)
		}
	}
}
