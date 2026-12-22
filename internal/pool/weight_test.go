package pool

import (
	"math"
	"testing"
	"time"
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

// 权重 = (1 + 到期档加成 + 闲置补偿) × 手写权重。
//
// 从未用过的号闲置项给满（IdleWeightMax 默认 5），所以基础是 1+5=6；
// 手写 3 之后是 18。关键回归点：手写权重是**乘数**而不是被闲置上限吃掉
// （旧实现把总量钳到 5，设 10 等于设 5）。
func TestWeightBaseIdleAndManual(t *testing.T) {
	p := newTestPool(t, "a", "b")
	if !p.SetWeight("a", 3) {
		t.Fatal("SetWeight 应当成功")
	}
	a := weightOfUID(t, p, "a")
	b := weightOfUID(t, p, "b")

	if math.Abs(a.Weight-18) > 1e-9 {
		t.Fatalf("a.Weight=%v want 18（(1+0+5)×3）", a.Weight)
	}
	if math.Abs(a.WeightManual-3) > 1e-9 {
		t.Fatalf("a.WeightManual=%v want 3", a.WeightManual)
	}
	if math.Abs(b.Weight-6) > 1e-9 {
		t.Fatalf("b.Weight=%v want 6（(1+0+5)×1）", b.Weight)
	}
	if a.CreditDueTier != 0 || b.CreditDueTier != 0 {
		t.Fatalf("没有到期快照时档位应为 0，得到 a=%d b=%d", a.CreditDueTier, b.CreditDueTier)
	}
}

// 到期积分四档加成：命中最近一档加固定分，四档互斥不叠加。
// 出厂 12/8/5/3；基准 6（1 + 满闲置 5），所以期望值 18/14/11/9。
func TestDueWeightTiers(t *testing.T) {
	cases := []struct {
		name string
		left time.Duration
		want float64
		tier int
	}{
		{"6 小时内", 3 * time.Hour, 18, 6},
		{"1 天内", 20 * time.Hour, 14, 24},
		{"3 天内", 50 * time.Hour, 11, 72},
		{"7 天内", 100 * time.Hour, 9, 168},
		{"7 天外", 200 * time.Hour, 6, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newTestPool(t, "a")
			p.Configure(func(pc *Config) {
				pc.DueWeight6H = DefaultDueWeight6H
				pc.DueWeight1D = DefaultDueWeight1D
				pc.DueWeight3D = DefaultDueWeight3D
				pc.DueWeight7D = DefaultDueWeight7D
			})
			setCreditExpire(t, p, "a", time.Now().Add(c.left))
			e := weightOfUID(t, p, "a")
			if math.Abs(e.Weight-c.want) > 1e-9 {
				t.Fatalf("left=%v weight=%v want %v", c.left, e.Weight, c.want)
			}
			if e.CreditDueTier != c.tier {
				t.Fatalf("left=%v tier=%d want %d", c.left, e.CreditDueTier, c.tier)
			}
		})
	}
}

// 0 = 关闭该档（显式配置的有效值），不能当成「未配置」救回默认。
func TestDueWeightZeroDisablesTier(t *testing.T) {
	p := newTestPool(t, "a")
	p.Configure(func(pc *Config) {
		pc.DueWeight6H = 0
		pc.DueWeight1D = 0
		pc.DueWeight3D = 0
		pc.DueWeight7D = 0
	})
	setCreditExpire(t, p, "a", time.Now().Add(2*time.Hour))
	if e := weightOfUID(t, p, "a"); math.Abs(e.Weight-6) > 1e-9 {
		t.Fatalf("全档关闭后应当只剩底数+闲置=6，得到 %v", e.Weight)
	}
}

// 已过期的批次不再抬权重：到期即作废，不该因为「过期得最狠」把号顶到最高档。
func TestDueWeightExpiredIgnored(t *testing.T) {
	p := newTestPool(t, "a")
	p.Configure(func(pc *Config) { pc.DueWeight6H = DefaultDueWeight6H; pc.DueWeight7D = DefaultDueWeight7D })
	setCreditExpire(t, p, "a", time.Now().Add(-time.Minute))
	e := weightOfUID(t, p, "a")
	if math.Abs(e.Weight-6) > 1e-9 {
		t.Fatalf("过期批次不该参与加权，得到 %v", e.Weight)
	}
	if e.CreditDueTier != 0 {
		t.Fatalf("过期档位应为 0，得到 %d", e.CreditDueTier)
	}
}

// 关闭闲置补偿后，权重只看到期积分档位；从未使用与长期闲置的同档账号等权。
func TestIdleWeightDisabledOnlyDue(t *testing.T) {
	p := newTestPool(t, "fresh", "idle")
	p.Configure(func(pc *Config) {
		pc.IdleWeightDisabled = true
		pc.IdleWeightMax = 0
		pc.DueWeight6H = DefaultDueWeight6H
		pc.DueWeight1D = DefaultDueWeight1D
		pc.DueWeight3D = DefaultDueWeight3D
		pc.DueWeight7D = DefaultDueWeight7D
	})
	now := time.Now()
	p.mu.Lock()
	p.states["idle"].LastUsed = now.Add(-72 * time.Hour).Unix()
	p.mu.Unlock()

	cases := []struct {
		name string
		left time.Duration
		want float64
	}{
		{"6 小时内", 3 * time.Hour, 13},
		{"24 小时内", 20 * time.Hour, 9},
		{"3 天内", 50 * time.Hour, 6},
		{"7 天内", 100 * time.Hour, 4},
		{"7 天外", 200 * time.Hour, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setCreditExpire(t, p, "fresh", now.Add(c.left))
			setCreditExpire(t, p, "idle", now.Add(c.left))
			for _, uid := range []string{"fresh", "idle"} {
				if e := weightOfUID(t, p, uid); math.Abs(e.Weight-c.want) > 1e-9 {
					t.Fatalf("%s left=%v weight=%v want %v（关闭闲置后只看到期档）", uid, c.left, e.Weight, c.want)
				}
			}
		})
	}
}

func setCreditExpire(t *testing.T, p *Pool, uid string, at time.Time) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[uid]
	if st == nil {
		t.Fatalf("账号 %s 没有状态", uid)
	}
	st.CreditExpire = at.Unix()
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
