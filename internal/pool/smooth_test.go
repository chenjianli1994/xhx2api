package pool

import (
	"math"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

// swrrFixedNow 是平滑轮询测试统一的「当前时刻」，刻意取整秒。
//
// 必须整秒：weightOf 用 now.Sub(time.Unix(st.LastUsed, 0)) 算闲置时长，LastUsed 只有
// 秒精度；带纳秒的 now 会给每个号凭空添几百毫秒闲置，权重比就不再是干净的 3:1，
// 比例断言的容差会被这点噪声吃掉。
var swrrFixedNow = time.Unix(1800000000, 0)

// newSWRRPool 建一个「全部账号 LastUsed 都等于 swrrFixedNow」的池子。
//
// 为什么要预置 LastUsed：weightOf 对「从未用过」（LastUsed==0）的号直接加满
// IdleWeightMax，那样手写权重 3:1 会被闲置项搅成 6:6，比例断言必红。
// 预置成同一秒后闲置补偿恒为 0，权重只剩「手写权重 × 倍率」，可复现。
func newSWRRPool(t *testing.T, weights map[string]float64) *Pool {
	t.Helper()
	uids := make([]string, 0, len(weights))
	for uid := range weights {
		uids = append(uids, uid)
	}
	sort.Strings(uids) // map 迭代无序，固定 order 才能谈「并列取最前者」
	p := newTestPool(t, uids...)
	for _, uid := range uids {
		if !p.SetWeight(uid, weights[uid]) {
			t.Fatalf("SetWeight(%s) 失败", uid)
		}
		p.Update(uid, func(st *State) { st.LastUsed = swrrFixedNow.Unix() })
	}
	return p
}

// swrrCurrent 读累加器当前值（副本，避免测试直接摸内部指针）。
func swrrCurrent(t *testing.T, p *Pool, uid string) float64 {
	t.Helper()
	st, ok := p.Get(uid)
	if !ok {
		t.Fatalf("账号 %s 不在池里", uid)
	}
	return st.SWRRCurrent
}

// maxRun 返回 uid 在序列里的最长连续出现次数。
func maxRun(seq []string, uid string) int {
	best, cur := 0, 0
	for _, v := range seq {
		if v == uid {
			cur++
			if cur > best {
				best = cur
			}
		} else {
			cur = 0
		}
	}
	return best
}

// TestPickSmoothWeightedProportion 守「长期分配严格按权重」。
//
// 直接调未导出方法而不是 Pick：pickLocked 会写 st.LastUsed（pool.go 的
// `st.LastUsed = now.Unix()`），而 weightOf 对「刚用过」给的是基础项 1，
// 对「从未用过」给 IdleWeightMax——一旦走 Pick，第二轮起权重就漂了，
// 3:1 的比例断言只能靠运气。
func TestPickSmoothWeightedProportion(t *testing.T) {
	p := newSWRRPool(t, map[string]float64{"a": 3, "b": 1})
	cands := []string{"a", "b"}
	count := map[string]int{}
	for i := 0; i < 400; i++ {
		count[p.pickSmoothWeighted(cands, swrrFixedNow)]++
	}
	// 3:1 下每 4 期正好是 3 次 a + 1 次 b，400 期 → 300/100。
	if count["a"] < 298 || count["a"] > 302 {
		t.Fatalf("a 被选 %d 次，契约要求 [298,302]: %v", count["a"], count)
	}
	if count["b"] < 98 || count["b"] > 102 {
		t.Fatalf("b 被选 %d 次，契约要求 [98,102]: %v", count["b"], count)
	}
}

// TestPickSmoothWeightedNoConsecutiveSame 守「不会连续重复」的准确口径。
//
// 3:1 下稳态周期是 a a b a，但跨周期拼接会出现 a a a（第 4/5/6 期），
// 所以 a 的最大连续是 3 而不是 2。cands 的顺序也必须固定成 a 在前：
// 第 2 期两个号累加器并列，严格 `>` 让 order 更靠前者胜出，若写成 b 在前
// 会退化成 a,b,a,… 的另一种相位，逐项断言必红。
func TestPickSmoothWeightedNoConsecutiveSame(t *testing.T) {
	p := newSWRRPool(t, map[string]float64{"a": 3, "b": 1})
	cands := []string{"a", "b"}
	seq := make([]string, 0, 40)
	for i := 0; i < 40; i++ {
		seq = append(seq, p.pickSmoothWeighted(cands, swrrFixedNow))
	}
	if got := maxRun(seq, "a"); got > 3 {
		t.Fatalf("a 最大连续 %d 次，契约要求 ≤3：%v", got, seq)
	}
	want := []string{"a", "a", "b", "a", "a", "a", "b", "a"}
	for i, w := range want {
		if seq[i] != w {
			t.Fatalf("前 8 期第 %d 项 = %q，契约要求 %q：%v", i+1, seq[i], w, seq[:8])
		}
	}
}

// TestPickSmoothWeightedEqualWeightsIsRoundRobin 守「等权时退化成严格轮转」。
//
// 这条是平滑轮询最有说服力的性质：权重全等时它不该表现出任何随机性，
// 否则「小池子连续命中同一号」的原始问题就没解决。
func TestPickSmoothWeightedEqualWeightsIsRoundRobin(t *testing.T) {
	p := newSWRRPool(t, map[string]float64{"a": 1, "b": 1, "c": 1})
	cands := []string{"a", "b", "c"}
	seq := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		seq = append(seq, p.pickSmoothWeighted(cands, swrrFixedNow))
	}
	for i := 0; i+3 <= len(seq); i += 3 {
		seen := map[string]int{}
		for _, uid := range seq[i : i+3] {
			seen[uid]++
		}
		if len(seen) != 3 {
			t.Fatalf("第 %d-%d 期不是 a/b/c 各一次：%v", i+1, i+3, seq[i:i+3])
		}
	}
}

// TestPickSmoothWeightedDeterministicTie 守「并列取候选里最靠前者」，且比较是严格 `>`。
//
// 并列时若用 `>=`，胜者会变成最后遍历到的那个，选号顺序依赖遍历方向；
// 线上表现为「同样的配置，重启后流量倾斜方向变了」，排障时无从复现。
func TestPickSmoothWeightedDeterministicTie(t *testing.T) {
	p := newSWRRPool(t, map[string]float64{"a": 1, "b": 1})
	equalize := func() {
		p.Update("a", func(st *State) { st.SWRRCurrent = 2.5 })
		p.Update("b", func(st *State) { st.SWRRCurrent = 2.5 })
	}
	// 每轮重新摆平相位，避免上一轮扣减影响下一轮的「并列」前提。
	for i := 0; i < 5; i++ {
		equalize()
		if got := p.pickSmoothWeighted([]string{"a", "b"}, swrrFixedNow); got != "a" {
			t.Fatalf("第 %d 轮并列时应取候选最前者 a，got %q", i+1, got)
		}
		equalize()
		// 候选顺序反过来时胜者也跟着换：并列裁决看的是 candidates 顺序，
		// 不是池内 order——这条钉住实现细节，免得以后改成「按 order 排序」把语义改掉。
		if got := p.pickSmoothWeighted([]string{"b", "a"}, swrrFixedNow); got != "b" {
			t.Fatalf("第 %d 轮并列时应取候选最前者 b，got %q", i+1, got)
		}
	}
}

// TestConfigureResetsSWRR 守「策略变化时相位归零、策略没变时相位保留」。
//
// 归零是必要的：累加器记的是「按旧权重各号还欠几次」，换策略后这笔账对不上新权重。
// 反过来「没换策略也归零」同样是 bug——面板改个超时时间就把平滑相位清掉，
// 用户会看到选号顺序莫名重排。
func TestConfigureResetsSWRR(t *testing.T) {
	p := newSWRRPool(t, map[string]float64{"a": 1, "b": 1})
	p.Configure(func(c *Config) { c.Strategy = StrategySmoothWeighted })
	for i := 0; i < 3; i++ {
		p.pickSmoothWeighted([]string{"a", "b"}, swrrFixedNow)
	}
	if swrrCurrent(t, p, "a") == 0 && swrrCurrent(t, p, "b") == 0 {
		t.Fatal("前置条件不成立：跑了 3 轮之后累加器不该还是 0")
	}
	// 非策略变更：相位必须保留。
	beforeA := swrrCurrent(t, p, "a")
	p.Configure(func(c *Config) { c.SoftRateBase = 7 * time.Second })
	if got := swrrCurrent(t, p, "a"); got != beforeA {
		t.Fatalf("策略未变却把相位清了：%v → %v", beforeA, got)
	}
	// 策略切换：全部归零。
	p.Configure(func(c *Config) { c.Strategy = StrategyWeighted })
	for _, uid := range []string{"a", "b"} {
		if got := swrrCurrent(t, p, uid); got != 0 {
			t.Fatalf("切策略后 %s 的累加器 = %v，期望 0", uid, got)
		}
	}
}

// TestPickSmoothWeightedNaNWeightDoesNotPoison 守「一个坏权重不会让账号从池里消失」。
//
// NaN 与任何数比较都是 false：累加器一旦变成 NaN，该号此后每轮都输，等于静默退出
// 调度。weightOf 末尾的 NaN 闸门是最后一道防线，这里直接往 State 塞一个 NaN
// 手写权重（坏数据的等价形态）来验证它确实生效。
func TestPickSmoothWeightedNaNWeightDoesNotPoison(t *testing.T) {
	p := newSWRRPool(t, map[string]float64{"a": 1, "b": 1, "c": 1})
	p.mu.Lock()
	p.states["a"].WeightManual = math.NaN()
	p.mu.Unlock()
	cands := []string{"a", "b", "c"}
	count := map[string]int{}
	for i := 0; i < 30; i++ {
		count[p.pickSmoothWeighted(cands, swrrFixedNow)]++
	}
	for _, uid := range cands {
		if count[uid] < 1 {
			t.Fatalf("NaN 权重下 %s 一次都没被选中: %v", uid, count)
		}
		if v := swrrCurrent(t, p, uid); math.IsNaN(v) || math.IsInf(v, 0) {
			t.Fatalf("%s 的累加器被污染成 %v", uid, v)
		}
	}
}

// TestFlushStateJSONHasNoSWRRKey 守 state.json 里不出现累加器。
//
// 局限（写清楚免得误解）：它守的是 struct tag（`json:"-"`），不是 Flush 里
// `cp.SWRRCurrent = 0` 那一行——两者都能让这条测试过。想单独钉住那一行就得把
// tag 去掉，而 tag 本身才是契约（json:"-"），所以这里只断言落盘文本。
func TestFlushStateJSONHasNoSWRRKey(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/state.json"
	p := New(Config{StateFile: path, Strategy: StrategySmoothWeighted})
	p.SyncToDir([]*auth.Auth{
		{Data: auth.Data{UID: "a", AccessToken: "t"}},
		{Data: auth.Data{UID: "b", AccessToken: "t"}},
	})
	for i := 0; i < 6; i++ {
		p.pickSmoothWeighted([]string{"a", "b"}, swrrFixedNow)
	}
	if err := p.Flush(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if low := strings.ToLower(string(raw)); strings.Contains(low, "swrr") {
		t.Fatalf("state.json 里出现了累加器键：\n%s", raw)
	}
}

// TestRestoreIgnoresSWRRKey 守「手工塞进 state.json 的累加器不被采信」。
//
// 现实场景：有人把旧版/调试版的 state.json 拷回来，里面带了累加器。相位是
// 「按当前权重还欠几次」的记账，恢复一个来自另一套权重的相位，只会让重启后的
// 前几轮选号歪掉。所以 Restore 显式归零，而不是信任磁盘。
func TestRestoreIgnoresSWRRKey(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/state.json"
	raw := `{"saved_at":"2026-01-01T00:00:00Z","pool":[` +
		`{"uid":"a","SWRRCurrent":99,"swrr_current":99}]}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	p := New(Config{StateFile: path, Strategy: StrategySmoothWeighted})
	p.SyncToDir([]*auth.Auth{{Data: auth.Data{UID: "a", AccessToken: "t"}}})
	if _, err := p.Restore(path); err != nil {
		t.Fatal(err)
	}
	if got := swrrCurrent(t, p, "a"); got != 0 {
		t.Fatalf("Restore 采信了磁盘上的累加器：%v, want 0", got)
	}
}

// TestSmoothWeightedSkipsMissingCandidate 守「遍历范围就是 candidates」。
//
// exclude 不在这里测：pickSmoothWeighted 没有 exclude 参数，排除发生在 pickLocked
// 筛 candidates 的阶段，拿到这里测只会测出一堆恒真断言。
func TestSmoothWeightedSkipsMissingCandidate(t *testing.T) {
	p := newSWRRPool(t, map[string]float64{"a": 1, "b": 1})

	// ① 空候选：返回空串且不 panic（方法自身要能守住，别依赖调用方保证非空）。
	if got := p.pickSmoothWeighted(nil, swrrFixedNow); got != "" {
		t.Fatalf("空候选应返回空串，got %q", got)
	}
	if got := p.pickSmoothWeighted([]string{}, swrrFixedNow); got != "" {
		t.Fatalf("空候选应返回空串，got %q", got)
	}

	// ② 不在候选里的号：既不加权重也不参与比较，累加器保持 0。
	for i := 0; i < 20; i++ {
		if got := p.pickSmoothWeighted([]string{"a"}, swrrFixedNow); got != "a" {
			t.Fatalf("只有一个候选时应选中它，got %q", got)
		}
	}
	if got := swrrCurrent(t, p, "b"); got != 0 {
		t.Fatalf("b 不在候选却被改动：SWRRCurrent = %v, want 0", got)
	}

	// ③ 只传子集时，子集内比例仍按权比走。
	p2 := newSWRRPool(t, map[string]float64{"a": 3, "b": 1, "c": 1})
	count := map[string]int{}
	for i := 0; i < 400; i++ {
		count[p2.pickSmoothWeighted([]string{"a", "b"}, swrrFixedNow)]++
	}
	if count["a"] < 298 || count["a"] > 302 || count["b"] < 98 || count["b"] > 102 {
		t.Fatalf("子集内的权比不对: %v（want a∈[298,302], b∈[98,102]）", count)
	}
	if got := swrrCurrent(t, p2, "c"); got != 0 {
		t.Fatalf("c 不在候选却被改动：SWRRCurrent = %v, want 0", got)
	}
}

// TestParseStrategyAliases 守「所有历史别名都还认得」。
//
// 断言全部用字符串字面量（c.want）而不是 StrategyRoundRobin 这类常量：常量与
// ParseStrategy 的 case 分支引用的是同一个值，拿常量比对等于让代码自证——常量本身
// 写错时测试照样绿。别名口径来自契约 D6：旧面板发过 least_in_flight / weighted /
// random / least，这些值可能还躺在 config.json 里，升级不能把它们变成启动错误。
func TestParseStrategyAliases(t *testing.T) {
	cases := []struct {
		raw  string
		want string // 规范值字面量
		bad  bool
	}{
		{"round_robin", "round_robin", false},
		{"", "round_robin", false}, // 空串按现有语义：默认轮转，不算错
		{"priority", "priority", false},
		{"weighted_random", "weighted_random", false},
		{"weighted", "weighted_random", false},
		{"random", "weighted_random", false},
		{"smooth_weighted", "smooth_weighted", false},
		{"smooth", "smooth_weighted", false},
		{"swrr", "smooth_weighted", false},
		{"least_inflight", "least_inflight", false},
		{"least", "least_inflight", false},
		{"least_in_flight", "least_inflight", false},
		{"  Smooth  ", "smooth_weighted", false}, // 大小写与首尾空白都要归一
		{"bogus", "", true},
	}
	for _, c := range cases {
		got, err := ParseStrategy(c.raw)
		if c.bad {
			if err == nil {
				t.Fatalf("ParseStrategy(%q) 应当报错，got %q", c.raw, got)
			}
			// 错误文案要能自助排障：可选值列全，其中必须有这次新加的 smooth_weighted。
			if !strings.Contains(err.Error(), "smooth_weighted") {
				t.Fatalf("错误文案应列出可选值（含 smooth_weighted），got: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseStrategy(%q) 意外报错: %v", c.raw, err)
		}
		if string(got) != c.want {
			t.Fatalf("ParseStrategy(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}
