package scheduler

import (
	"path/filepath"
	"testing"

	"github.com/rsfree/xhx2api/internal/usage"
)

// 新号入池领奖后池里已有余额（如 9000），签到/礼包到账后首次刷新拿到 9300。
// 这 300 已含在开盘余额里，不能再被 SpendReal 算成「今日消耗」。
func TestNoteCreditsFirstRefreshDoesNotBookIncomeAsSpend(t *testing.T) {
	s, p := newScheduler(t, nil, "u1")
	p.NoteCredits("u1", 9000)
	rec := usage.New(filepath.Join(t.TempDir(), "usage.json"))
	s.SetCreditHook(rec)

	s.noteCredits("u1", 9300)
	d := rec.TodayByUID()["u1"]
	if d.Income != 300 || d.IncomeAtOpen != 300 {
		t.Fatalf("Income=%v IncomeAtOpen=%v, want 300/300", d.Income, d.IncomeAtOpen)
	}
	if d.BalanceOpen != 9300 || d.BalanceAt != 9300 {
		t.Fatalf("open=%v at=%v, want 9300/9300", d.BalanceOpen, d.BalanceAt)
	}
	if spend, real := d.SpendReal(); !real || spend != 0 {
		t.Fatalf("SpendReal=%v/%v, want 0/true（首次刷新不得虚报消耗）", spend, real)
	}

	// 后续真实扣分仍然只按余额下降量记，不受基线修正影响。
	s.noteCredits("u1", 9280)
	d = rec.TodayByUID()["u1"]
	if spend, real := d.SpendReal(); !real || spend != 20 {
		t.Fatalf("SpendReal=%v/%v, want 20/true", spend, real)
	}
}
