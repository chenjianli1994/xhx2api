package usage

import (
	"path/filepath"
	"testing"
	"time"
)

// 旧版本先定开盘基线、后记入账，会把已含在开盘余额里的入账额算成消耗。
// 载入时只修证据齐全的记录：余额未动且上游流水采样为 0。
func TestLoadHealsIncomeBookedAsSpendAfterOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	rec := New(path)
	now := time.Now()
	d := rec.accountDayLocked(dayKey(now), "u1", "号一")
	d.Income = 300
	d.BalanceOpen = 9300
	d.BalanceAt = 9300
	d.BalanceOpenAt = now
	d.BalanceTime = now
	d.BillsAt = now
	d.SpentBills = 0
	rec.dirty = true
	if err := rec.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	got := New(path).TodayByUID()["u1"]
	if got.IncomeAtOpen != 300 {
		t.Fatalf("IncomeAtOpen = %v, want 300（入账已含在开盘余额里）", got.IncomeAtOpen)
	}
	if spend, real := got.SpendReal(); !real || spend != 0 {
		t.Fatalf("SpendReal = %v/%v, want 0/true", spend, real)
	}
}

// 入账 300 与真实消费 300 恰好抵消时余额也持平，但流水非 0；
// 这种记录不能被当成「入账全在开盘前」而抹掉消耗。
func TestLoadKeepsSpendWhenIncomeOffsetByBills(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	rec := New(path)
	now := time.Now()
	d := rec.accountDayLocked(dayKey(now), "u1", "号一")
	d.Income = 300
	d.BalanceOpen = 9300
	d.BalanceAt = 9300
	d.BalanceOpenAt = now
	d.BalanceTime = now
	d.BillsAt = now
	d.SpentBills = 300
	rec.dirty = true
	if err := rec.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	got := New(path).TodayByUID()["u1"]
	if got.IncomeAtOpen != 0 {
		t.Fatalf("IncomeAtOpen = %v, want 0（不能吞掉与入账抵消的真实消耗）", got.IncomeAtOpen)
	}
	if spend, real := got.SpendReal(); !real || spend != 300 {
		t.Fatalf("SpendReal = %v/%v, want 300/true", spend, real)
	}
}
