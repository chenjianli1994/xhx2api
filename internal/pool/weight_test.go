package pool

import (
	"math"
	"testing"
)

func weightOfUID(t *testing.T, p *Pool, uid string) Entry {
	t.Helper()
	for _, e := range p.List() {
		if e.UID == uid {
			return e
		}
	}
	t.Fatalf("账号 %s 不在池里", uid)
	return Entry{}
}

// 手写权重与积分倍率相乘生效：5（闲置上限）× 3（手写）× 2（净增 plus）= 30。
//
// 关键回归点：闲置项必须**先**按 IdleWeightMax 钳制再乘另外两个因子，
// 否则手写权重 10 会被 5 的上限吃掉，面板上「设了没反应」。
func TestWeightFactorsMultiply(t *testing.T) {
	p := newTestPool(t, "a", "b")
	p.SetCreditMultiplier(func(uid string) float64 {
		if uid == "a" {
			return 2 // 今日净增为正 → plus
		}
		return 0.5 // 净流出 → minus
	})
	if !p.SetWeight("a", 3) {
		t.Fatal("SetWeight 应当成功")
	}
	a := weightOfUID(t, p, "a")
	b := weightOfUID(t, p, "b")

	if math.Abs(a.Weight-30) > 1e-9 {
		t.Fatalf("a.Weight=%v want 30", a.Weight)
	}
	if math.Abs(a.WeightManual-3) > 1e-9 || math.Abs(a.CreditMult-2) > 1e-9 {
		t.Fatalf("a 明细=%+v", a)
	}
	if math.Abs(b.Weight-2.5) > 1e-9 {
		t.Fatalf("b.Weight=%v want 2.5（5 × 1 × 0.5）", b.Weight)
	}
}

// 未设过手写权重 = 1（不干预），不是 0（0 会让加权随机的总量变 0 而退化成轮转）。
func TestDefaultManualWeightIsOne(t *testing.T) {
	p := newTestPool(t, "a")
	if e := weightOfUID(t, p, "a"); math.Abs(e.WeightManual-1) > 1e-9 {
		t.Fatalf("默认手写权重=%v want 1", e.WeightManual)
	}
}

func TestNormalizeWeight(t *testing.T) {
	cases := map[float64]float64{
		0: 1, -2: 1, 0.001: MinManualWeight, 1: 1,
		MinManualWeight: MinManualWeight, MaxManualWeight: MaxManualWeight,
		999: MaxManualWeight,
	}
	for in, want := range cases {
		if got := NormalizeWeight(in); got != want {
			t.Errorf("NormalizeWeight(%v)=%v want %v", in, got, want)
		}
	}
}

// 不存在的账号不能静默成功。
func TestSetWeightUnknownUID(t *testing.T) {
	p := newTestPool(t, "a")
	if p.SetWeight("不存在", 2) {
		t.Fatal("未知 uid 应当返回 false")
	}
}
