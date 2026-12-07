package creditweight

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/usage"
)

// 净增跨过阈值就换档：这正是「今天赚得多 → 多喂」的判据。
func TestMultiplierTiers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	rec := usage.New(path)
	now := time.Now()
	rec.Record(usage.Event{Time: now, UID: "rich", Total: 1000, Credits: 10})
	rec.AddIncome("rich", "rich", 100, now)
	rec.AddIncome("poor", "poor", 0, now)
	rec.Record(usage.Event{Time: now, UID: "poor", Total: 1000, Credits: 20})
	rec.AddIncome("flat", "flat", 0, now)
	rec.Record(usage.Event{Time: now, UID: "flat", Total: 1000, Credits: 5})
	rec.AddIncome("flat", "flat", 5, now) // 净增恰好 0

	f := NewFeed(filepath.Join(t.TempDir(), "plan.json"), rec)
	if got := f.Multiplier("rich"); got != PlusMult {
		t.Fatalf("rich mult=%v want %v", got, PlusMult)
	}
	if got := f.Multiplier("poor"); got != MinusMult {
		t.Fatalf("poor mult=%v want %v", got, MinusMult)
	}
	// 净增 0 → 低于阈值 → minus（与 codearts 口径一致：只有明确净增才加权）
	if got := f.Multiplier("flat"); got != MinusMult {
		t.Fatalf("flat mult=%v want %v", got, MinusMult)
	}
	// 没有记录的账号按「无变化」→ 1，不能被打成 minus。
	if got := f.Multiplier("unknown"); got != 1 {
		t.Fatalf("unknown mult=%v want 1", got)
	}
}

// 计划关闭后所有倍率恒 1（面板一眼能看出「我关了」）。
func TestDisabledPlanGivesOne(t *testing.T) {
	rec := usage.New(filepath.Join(t.TempDir(), "usage.json"))
	now := time.Now()
	rec.Record(usage.Event{Time: now, UID: "poor", Total: 1, Credits: 100})
	f := NewFeed("", rec)
	if err := f.SetPlan(Plan{Enabled: false, PlusFrom: DefaultPlusFrom}); err != nil {
		t.Fatalf("SetPlan: %v", err)
	}
	if got := f.Multiplier("poor"); got != 1 {
		t.Fatalf("关闭后 mult=%v want 1", got)
	}
}

// 阈值必须可持久化，且脏值回落（阈值坏了要关掉，别拿脏参数改选号）。
func TestPlanPersistAndNormalize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credit-weight-plan.json")
	f := NewFeed(path, usage.New(filepath.Join(t.TempDir(), "usage.json")))
	if err := f.SetPlan(Plan{Enabled: true, PlusFrom: 12.5}); err != nil {
		t.Fatalf("SetPlan: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("计划未落盘: %v", err)
	}
	again := NewFeed(path, usage.New(filepath.Join(t.TempDir(), "usage.json")))
	if p := again.Plan(); !p.Enabled || p.PlusFrom != 12.5 {
		t.Fatalf("重载计划=%+v", p)
	}

	// 负数阈值 → 回落默认并关闭。
	again.SetPlan(Plan{Enabled: true, PlusFrom: -3})
	if p := again.Plan(); p.Enabled || p.PlusFrom != DefaultPlusFrom {
		t.Fatalf("脏阈值未回落: %+v", p)
	}
}

// Snapshot 是面板「每日积分」页的数据源：字段齐全且按净增降序。
func TestSnapshotShape(t *testing.T) {
	rec := usage.New(filepath.Join(t.TempDir(), "usage.json"))
	now := time.Now()
	rec.AddIncome("a", "账号A", 100, now)
	rec.Record(usage.Event{Time: now, UID: "b", Account: "账号B", Total: 1, Credits: 40})
	f := NewFeed("", rec)
	s := f.Snapshot()
	if s.Tier[TierPlus] != PlusMult || s.Tier[TierMinus] != MinusMult {
		t.Fatalf("tier 档位=%+v", s.Tier)
	}
	if len(s.Accounts) != 2 || s.Accounts[0].UID != "a" {
		t.Fatalf("排序/条数错误: %+v", s.Accounts)
	}
	if s.Accounts[0].Mult != PlusMult {
		t.Fatalf("a 应为 plus: %+v", s.Accounts[0])
	}
}
