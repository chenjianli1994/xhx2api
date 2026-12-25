package scheduler

import (
	"context"
	"testing"
	"time"
)

// TestNormalizeGapClamp 覆盖间隔配置的兜底规则。
//
// 负值归零；上限小于下限时以上限=下限收口（而不是静默改 0——那会让把上下限
// 填反的人以为间隔生效了，实际一次都不停）。
func TestNormalizeGapClamp(t *testing.T) {
	cases := []struct {
		name             string
		in               Config
		wantMin, wantMax int
	}{
		{"默认不动", Config{CheckinGapMinSeconds: 20, CheckinGapMaxSeconds: 30}, 20, 30},
		{"负数归零", Config{CheckinGapMinSeconds: -5, CheckinGapMaxSeconds: 10}, 0, 10},
		{"填反了", Config{CheckinGapMinSeconds: 40, CheckinGapMaxSeconds: 10}, 40, 40},
		{"全 0 表示不停", Config{}, 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := normalize(c.in)
			if got.CheckinGapMinSeconds != c.wantMin || got.CheckinGapMaxSeconds != c.wantMax {
				t.Fatalf("normalize = %d/%d，期望 %d/%d",
					got.CheckinGapMinSeconds, got.CheckinGapMaxSeconds, c.wantMin, c.wantMax)
			}
		})
	}
}

// TestPauseBetweenAccountsZeroIsInstant 确认 0 间隔真的不停（否则「关掉间隔」
// 会变成「每个号白等 20 秒」）。
func TestPauseBetweenAccountsZeroIsInstant(t *testing.T) {
	s := New(nil, nil, Config{})
	start := time.Now()
	s.pauseBetweenAccounts(context.Background())
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("0 间隔却等了 %v", d)
	}
}

// TestPauseBetweenAccountsHonorsContext 确认取消能打断等待（面板关页面/任务超时时
// 不该还抱着锁睡 30 秒）。
func TestPauseBetweenAccountsHonorsContext(t *testing.T) {
	s := New(nil, nil, Config{CheckinGapMinSeconds: 30, CheckinGapMaxSeconds: 30})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	s.pauseBetweenAccounts(ctx)
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("ctx 已取消却等了 %v", d)
	}
}
