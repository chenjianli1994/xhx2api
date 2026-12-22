package pool

import "testing"

// TestParseStrategyWeightPriority 守新策略名与别名都能解析，且不会被当成未知值回落轮转。
func TestParseStrategyWeightPriority(t *testing.T) {
	for _, in := range []string{"weight_priority", "  Weight_Priority ", "weighted_priority"} {
		got, err := ParseStrategy(in)
		if err != nil || got != StrategyWeightPriority {
			t.Fatalf("ParseStrategy(%q) = %q, %v；期望 weight_priority", in, got, err)
		}
	}
}

// TestPickWeightPriorityPrefersHighest 守「高权重先用满」：只要 9 还在候选里就永远选 9，
// 不出现 smooth_weighted 那种 9、4 交错按比例分摊的情况。
func TestPickWeightPriorityPrefersHighest(t *testing.T) {
	p := newSWRRPool(t, map[string]float64{"a": 9, "b": 4})
	cands := []string{"a", "b"}
	for i := 0; i < 50; i++ {
		if got := p.pickWeightPriority(cands, swrrFixedNow); got != "a" {
			t.Fatalf("第 %d 次选中 %q；权重 9 可用时不应选权重 4", i+1, got)
		}
	}
	if got := p.pickWeightPriority([]string{"b"}, swrrFixedNow); got != "b" {
		t.Fatalf("只剩 b 时应选 b，got %q", got)
	}
	// 空候选不能 panic。
	if got := p.pickWeightPriority(nil, swrrFixedNow); got != "" {
		t.Fatalf("空候选应返回空串，got %q", got)
	}
}

// TestWeightPriorityTiesRoundRobin 守同权重并列时轮转，不总是压到池内靠前的那个。
func TestWeightPriorityTiesRoundRobin(t *testing.T) {
	p := newSWRRPool(t, map[string]float64{"a": 4, "b": 4, "c": 4})
	count := map[string]int{}
	for i := 0; i < 300; i++ {
		count[p.pickWeightPriority([]string{"a", "b", "c"}, swrrFixedNow)]++
	}
	for _, uid := range []string{"a", "b", "c"} {
		if count[uid] != 100 {
			t.Fatalf("同权重并列轮转不均: %v (want each 100)", count)
		}
	}
}

// TestPickWeightPriorityFallsBackWhenBusy 走完整 Pick 链路：权重 9 的号在途满后，
// 新请求自动让位给权重 4 的号；释放后立刻回到高权重号。
func TestPickWeightPriorityFallsBackWhenBusy(t *testing.T) {
	p := newTestPool(t, "a", "b")
	p.Configure(func(c *Config) {
		c.Strategy = StrategyWeightPriority
		c.MaxInFlight = 1
		c.IdleWeightDisabled = true
	})
	p.SetWeight("a", 9)
	p.SetWeight("b", 4)

	l1, err := p.Pick(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if l1.UID != "a" {
		t.Fatalf("首次应选权重最高的 a，got %s", l1.UID)
	}
	l2, err := p.Pick(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if l2.UID != "b" {
		t.Fatalf("a 在途已满时应让位给 b，got %s", l2.UID)
	}
	l1.ReleaseSuccess(0)
	l2.ReleaseSuccess(0)

	l3, err := p.Pick(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if l3.UID != "a" {
		t.Fatalf("a 释放后应重新优先选 a，got %s", l3.UID)
	}
	l3.ReleaseSuccess(0)
}
