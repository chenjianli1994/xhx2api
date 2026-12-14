package usage

import (
	"path/filepath"
	"testing"
	"time"
)

// 同一条消息被客户端重发 N 次时，Requests 要如实累加（计费口径），
// 而 UniqueRequests 只能 +1：面板「今日调用」显示的是后者。
func TestRepeatFingerprintCollapsed(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	now := time.Now()
	for i := 0; i < 5; i++ {
		rec.Record(Event{Time: now.Add(time.Duration(i) * time.Second), UID: "u1", Total: 10, FP: "abc123"})
	}
	d := rec.TodayByUID()["u1"]
	if d.Requests != 5 {
		t.Fatalf("Requests = %d, want 5（原始请求数不能丢）", d.Requests)
	}
	if d.UniqueRequests != 1 {
		t.Fatalf("UniqueRequests = %d, want 1", d.UniqueRequests)
	}
	if d.Repeats != 4 {
		t.Fatalf("Repeats = %d, want 4", d.Repeats)
	}
}

// 超出重发窗口就是用户又发了一遍，必须重新算一次调用。
func TestRepeatWindowExpires(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	// 固定到当天 12:00：repeatWindow 是 10 分钟，若测试恰在 23:50 之后运行，
	// now.Add(repeatWindow+1s) 会跨到次日，第二条事件落到第二天，断言必然假红。
	n := time.Now()
	now := time.Date(n.Year(), n.Month(), n.Day(), 12, 0, 0, 0, n.Location())
	rec.Record(Event{Time: now, UID: "u1", Total: 1, FP: "same"})
	rec.Record(Event{Time: now.Add(repeatWindow + time.Second), UID: "u1", Total: 1, FP: "same"})
	if d := rec.TodayByUID()["u1"]; d.UniqueRequests != 2 || d.Repeats != 0 {
		t.Fatalf("跨越窗口后应算两次调用: unique=%d repeats=%d", d.UniqueRequests, d.Repeats)
	}
}

// 不同 body 指纹是不同消息，各自算一次。
func TestDistinctFingerprintsCounted(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	now := time.Now()
	rec.Record(Event{Time: now, UID: "u1", FP: "a"})
	rec.Record(Event{Time: now.Add(time.Second), UID: "u1", FP: "b"})
	if d := rec.TodayByUID()["u1"]; d.UniqueRequests != 2 || d.Repeats != 0 {
		t.Fatalf("unique=%d repeats=%d", d.UniqueRequests, d.Repeats)
	}
}

// 空指纹（生图、健康检查）不去重：没有可比对的 body 就不能假设是重发。
func TestEmptyFingerprintNotDeduped(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	now := time.Now()
	rec.Record(Event{Time: now, UID: "u1"})
	rec.Record(Event{Time: now.Add(time.Second), UID: "u1"})
	if d := rec.TodayByUID()["u1"]; d.UniqueRequests != 2 || d.Repeats != 0 {
		t.Fatalf("unique=%d repeats=%d", d.UniqueRequests, d.Repeats)
	}
}

// 余额采样：第一次定开盘，之后覆盖最新；Spent = 开盘 - 最新。
// 余额是存量，重复采样不能累加（累加等于把同一个数字数了多遍）。
func TestNoteBalanceSpent(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	now := time.Now()
	rec.NoteBalance("u1", "号一", 9130, now)
	rec.NoteBalance("u1", "号一", 9123, now.Add(time.Minute))
	rec.NoteBalance("u1", "号一", 9110, now.Add(2*time.Minute))

	d := rec.TodayByUID()["u1"]
	if !d.HasBalance() {
		t.Fatal("应当有余额采样")
	}
	if d.BalanceOpen != 9130 || d.BalanceAt != 9110 {
		t.Fatalf("open=%v at=%v, want 9130/9110", d.BalanceOpen, d.BalanceAt)
	}
	if got := d.Spent(); got != 20 {
		t.Fatalf("Spent = %v, want 20", got)
	}
}

// 当天余额不降反升（签到到账 > 消耗）时 Spent 是负数，表示净涨。
func TestNoteBalanceRiseGivesNegativeSpent(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	now := time.Now()
	rec.NoteBalance("u1", "号一", 100, now)
	rec.NoteBalance("u1", "号一", 400, now.Add(time.Minute))
	if got := rec.TodayByUID()["u1"].Spent(); got != -300 {
		t.Fatalf("Spent = %v, want -300", got)
	}
}

// 没有采样时 HasBalance=false，调用方要退回估算值而不是显示 0。
func TestNoBalanceMeansUnknown(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	rec.Record(Event{Time: time.Now(), UID: "u1", Total: 100, Credits: 3})
	d := rec.TodayByUID()["u1"]
	if d.HasBalance() {
		t.Fatal("没有采样不该报 HasBalance")
	}
	if d.Spent() != 0 {
		t.Fatalf("Spent = %v, want 0", d.Spent())
	}
}

// 余额采样要跟着落盘走，否则重启后「今日积分」退回估算。
func TestNoteBalancePersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	rec := New(path)
	now := time.Now()
	rec.NoteBalance("u1", "号一", 500, now)
	rec.NoteBalance("u1", "号一", 480, now.Add(time.Minute))
	if err := rec.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	again := New(path)
	if got := again.TodayByUID()["u1"].Spent(); got != 20 {
		t.Fatalf("重载后 Spent = %v, want 20", got)
	}
}

// 旧用量文件没有 unique_requests：加载时要把历史请求全部计成独立调用，
// 而且这个迁移必须幂等（补完恒有 unique+repeats == requests）。
func TestLoadBackfillsLegacyUnique(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	rec := New(path)
	now := time.Now()
	day := rec.accountDayLocked(dayKey(now), "u1", "号一")
	day.Requests = 9
	day.UniqueRequests = 1
	day.Repeats = 2
	rec.dirty = true // 直接改字段不会置脏，Flush 只在脏时落盘
	if err := rec.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	first := New(path).TodayByUID()["u1"]
	if first.UniqueRequests != 7 || first.Repeats != 2 {
		t.Fatalf("首次迁移 unique=%d repeats=%d, want 7/2", first.UniqueRequests, first.Repeats)
	}
	again := New(path).TodayByUID()["u1"]
	if again.UniqueRequests != 7 || again.Repeats != 2 {
		t.Fatalf("重复迁移不应累加: unique=%d repeats=%d", again.UniqueRequests, again.Repeats)
	}
}

func TestNoteBalanceResetWhenOpenAtMissing(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	now := time.Now()
	day := rec.accountDayLocked(dayKey(now), "u1", "号一")
	day.BalanceOpen = 9000 // 模拟旧版本写下的、没有时刻的开盘值
	day.BalanceAt = 9000
	rec.NoteBalance("u1", "号一", 8800, now)
	got := rec.TodayByUID()["u1"]
	if got.BalanceOpen != 8800 || got.BalanceOpenAt.IsZero() {
		t.Fatalf("open=%v openAt=%v, want 8800/非零", got.BalanceOpen, got.BalanceOpenAt)
	}
}

// 只领奖、不消耗时：余额涨了 2300，净增必须是 +2300，而不是 2300+(2300) = 4600。
// 面板曾把「Spent（余额下降量）」直接当消耗用，负值又拿去和收入相加，于是收入
// 被算了两遍（用户截图 +4,600 / 获 2,300 · 耗 +2,300 就是这个）。
func TestSpendRealDoesNotDoubleCountIncome(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	start := time.Now()
	rec.NoteBalance("u1", "号一", 5000, start)
	rec.AddIncome("u1", "号一", 2300, start.Add(time.Minute))
	rec.NoteBalance("u1", "号一", 7300, start.Add(2*time.Minute))

	d := rec.TodayByUID()["u1"]
	if got := d.NetChange(); got != 2300 {
		t.Fatalf("NetChange = %v, want +2300（开盘 5000 → 最新 7300）", got)
	}
	if spend, real := d.SpendReal(); !real || spend != 0 {
		t.Fatalf("SpendReal = %v/%v, want 0/true（只有到账、没有消耗）", spend, real)
	}
}

// 有消耗也有到账：开盘 8800、领 300、最新 8000。
// 净变化 -800，真实消耗 300+800 = 1100——收入必须先剥离再算消耗。
func TestSpendRealStripsIncomeFromNetChange(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	start := time.Now()
	rec.NoteBalance("u1", "号一", 8800, start)
	rec.AddIncome("u1", "号一", 300, start.Add(time.Minute))
	rec.NoteBalance("u1", "号一", 8000, start.Add(2*time.Minute))

	d := rec.TodayByUID()["u1"]
	if got := d.NetChange(); got != -800 {
		t.Fatalf("NetChange = %v, want -800", got)
	}
	if spend, real := d.SpendReal(); !real || spend != 1100 {
		t.Fatalf("SpendReal = %v/%v, want 1100/true", spend, real)
	}
}

// 开盘晚于到账时刻时，开盘前的奖励已经体现在开盘余额里，不能再算成
// 「开盘后的收入」。否则余额没变的一天会被算出一笔凭空的消耗。
func TestSpendRealIgnoresIncomeBeforeOpen(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	start := time.Now()
	rec.AddIncome("u1", "号一", 9300, start)
	rec.NoteBalance("u1", "号一", 18000, start.Add(time.Minute))
	rec.NoteBalance("u1", "号一", 18000, start.Add(2*time.Minute))

	d := rec.TodayByUID()["u1"]
	if d.IncomeAtOpen != 9300 {
		t.Fatalf("IncomeAtOpen = %v, want 9300", d.IncomeAtOpen)
	}
	if spend, real := d.SpendReal(); !real || spend != 0 {
		t.Fatalf("SpendReal = %v/%v, want 0/true", spend, real)
	}
	if got := d.NetChange(); got != 9300 {
		t.Fatalf("NetChange = %v, want +9300（到账 9300、没消耗）", got)
	}
}

// 没有余额采样时只能退回估算，并把「不真实」这个事实交给调用方标注。
func TestSpendRealFallsBackToEstimate(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	rec.Record(Event{UID: "u1", Total: 1000})

	d := rec.TodayByUID()["u1"]
	spend, real := d.SpendReal()
	if real {
		t.Fatal("没有余额采样时 SpendReal 必须报 false")
	}
	if spend != d.Credits {
		t.Fatalf("SpendReal = %v, want 估算值 %v", spend, d.Credits)
	}
	if got, want := d.NetChange(), Round2(d.Income-d.Credits); got != want {
		t.Fatalf("NetChange = %v, want %v", got, want)
	}
}

// 旧记录没有 income_at_open：加载时把所有收入当作开盘前到账，否则
// 「收入 9300、余额没动」会被算成消耗 9300，看上去像白花了九千分。
func TestLoadBackfillsIncomeAtOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	rec := New(path)
	now := time.Now()
	d := rec.accountDayLocked(dayKey(now), "u1", "号一")
	d.Income = 9300
	d.BalanceOpen = 18000
	// 旧版本记录没有 BalanceOpenAt，迁移才允许把 IncomeAtOpen 拉平成当前收入。
	d.BalanceAt = 18000
	rec.dirty = true
	if err := rec.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	got := New(path).TodayByUID()["u1"]
	if got.IncomeAtOpen != 9300 {
		t.Fatalf("IncomeAtOpen = %v, want 9300（存量记录按开盘前处理）", got.IncomeAtOpen)
	}
	if spend, real := got.SpendReal(); !real || spend != 0 {
		t.Fatalf("SpendReal = %v/%v, want 0/true", spend, real)
	}
	if got.NetChange() != 9300 {
		t.Fatalf("NetChange = %v, want 9300（不能把开盘前的奖励从净增里丢掉）", got.NetChange())
	}
}

// 「最近一次调用」必须取较新的一条：回放或补录的旧事件晚到时不能把时间往回拨。
func TestRecordTracksTodayLastAt(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	// 显式用东八区：测试机 TZ 是 UTC 时，time.Local 会把日界算错。
	cst := time.FixedZone("CST", 8*3600)
	n := time.Now()
	base := time.Date(n.Year(), n.Month(), n.Day(), 10, 0, 0, 0, cst)
	rec.Record(Event{Time: base, UID: "u1", Account: "号一", Total: 10})
	rec.Record(Event{Time: base.Add(3 * time.Minute), UID: "u1", Account: "号一", Total: 10})
	rec.Record(Event{Time: base.Add(time.Minute), UID: "u1", Account: "号一", Total: 10})

	d := rec.TodayByUID()["u1"]
	if !d.LastAt.Equal(base.Add(3 * time.Minute)) {
		t.Fatalf("LastAt = %v, want 10:03（取最新，旧事件不能回拨）", d.LastAt)
	}
	if d.Requests != 3 {
		t.Fatalf("Requests = %d, want 3", d.Requests)
	}
}

// 跨天时「最近调用」按天各算各的：昨天的调用不能算进今天的最近一次。
func TestLastAtIsPerDay(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	cst := time.FixedZone("CST", 8*3600)
	yesterday := time.Date(2026, 12, 7, 23, 50, 0, 0, cst)
	today := time.Date(2026, 12, 8, 0, 5, 0, 0, cst)
	rec.Record(Event{Time: yesterday, UID: "u1", Account: "号一", Total: 10})
	rec.Record(Event{Time: today, UID: "u1", Account: "号一", Total: 10})

	days := rec.AccountDays(7)
	byDate := map[string]AccountDay{}
	for _, d := range days {
		byDate[d.Date] = d
	}
	if got := byDate[dayKey(yesterday)]; !got.LastAt.Equal(yesterday) {
		t.Fatalf("昨天 LastAt = %v, want %v", got.LastAt, yesterday)
	}
	if got := byDate[dayKey(today)]; !got.LastAt.Equal(today) {
		t.Fatalf("今天 LastAt = %v, want %v", got.LastAt, today)
	}
}

// 有开盘时刻的新记录，重启时不能把 IncomeAtOpen 拉平：开盘时确实还没到账，
// 拉平会让「收入差」恒为 0，而余额差是涨的，消耗被钳成 0（2026-12-13 线上现象）。
func TestLoadKeepsIncomeAtOpenWhenOpenAtPresent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	rec := New(path)
	now := time.Now()
	d := rec.accountDayLocked(dayKey(now), "u1", "号一")
	d.Income = 300
	d.BalanceOpen = 18087
	d.BalanceOpenAt = now
	d.BalanceAt = 18347
	rec.dirty = true
	if err := rec.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got := New(path).TodayByUID()["u1"]; got.IncomeAtOpen != 0 {
		t.Fatalf("IncomeAtOpen = %v, want 0（有开盘时刻的记录不该被拉平）", got.IncomeAtOpen)
	}
}

// 余额差被「收入记账与采样错位」抵消时，用上游流水兜底。
func TestSpendRealPrefersBillsWhenBalanceWindowMismatched(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	n := time.Now()
	now := time.Date(n.Year(), n.Month(), n.Day(), 10, 0, 0, 0, n.Location())
	// 开盘 18087 → 之后到账 300 → 18347：余额差是「涨 260」，钳零后消耗为 0
	rec.NoteBalance("u1", "号一", 18087, now)
	rec.NoteBalance("u1", "号一", 18347, now.Add(time.Minute))
	rec.NoteBillsSpent("u1", "号一", 40, time.Now())

	d := rec.TodayByUID()["u1"]
	if spend, real := d.SpendReal(); !real || spend != 40 {
		t.Fatalf("SpendReal = %v/%v, want 40/true（余额差低估时必须用流水兜底）", spend, real)
	}
	if want := Round2(d.Income - 40); d.NetChange() != want {
		t.Fatalf("NetChange = %v, want %v", d.NetChange(), want)
	}
}

// 流水缓存过期（超过 6 小时没刷新）就回退到余额差。
func TestSpendRealIgnoresStaleBills(t *testing.T) {
	rec := New(filepath.Join(t.TempDir(), "usage.json"))
	n := time.Now()
	now := time.Date(n.Year(), n.Month(), n.Day(), 8, 0, 0, 0, n.Location())
	rec.NoteBalance("u1", "号一", 1000, now)
	rec.NoteBalance("u1", "号一", 900, now.Add(time.Minute))
	rec.NoteBillsSpent("u1", "号一", 500, time.Now().Add(-billsFreshWindow-time.Minute))

	if spend, _ := rec.TodayByUID()["u1"].SpendReal(); spend != 100 {
		t.Fatalf("SpendReal = %v, want 100（过期的流水缓存必须被忽略）", spend)
	}
}
