package session

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

// newTestRouter 造一个不启动 GC goroutine 的 Router。
//
// 为什么不用 New：New 会起 gcLoop 并套 TTL/GCInterval 默认值，测试需要完全可控的
// 时间与容量，还要直接读写内部表（同包白盒）。手动构造避免后台 goroutine 干扰断言。
func newTestRouter(maxBindings int, ttl time.Duration) *Router {
	return &Router{
		cfg:         Config{TTL: ttl, GCInterval: time.Hour},
		maxBindings: normalizeMaxBindings(maxBindings),
		bindings:    map[string]binding{},
		prefixes:    map[string]time.Time{},
		stop:        make(chan struct{}),
	}
}

// TestSessionNormalizeMaxBindings 只测会话层的归零语义（契约 D12 分层：配置层拒负）。
func TestSessionNormalizeMaxBindings(t *testing.T) {
	cases := []struct{ in, want int }{
		{0, 4096},
		{-5, 4096},
		{7, 7},
	}
	for _, c := range cases {
		if got := normalizeMaxBindings(c.in); got != c.want {
			t.Fatalf("normalizeMaxBindings(%d)=%d want %d", c.in, got, c.want)
		}
	}
	if DefaultMaxBindings != 4096 {
		t.Fatalf("DefaultMaxBindings=%d want 4096", DefaultMaxBindings)
	}
}

// TestBindEvictsExpiredBeforeOldest：新键触顶时先清过期项，不先动最旧的活键。
func TestBindEvictsExpiredBeforeOldest(t *testing.T) {
	r := newTestRouter(3, time.Minute)
	now := time.Now()
	r.bindings["old"] = binding{uid: "u-old", expireAt: now.Add(time.Second)}     // 最旧活键
	r.bindings["exp1"] = binding{uid: "u1", expireAt: now.Add(-10 * time.Second)} // 已过期
	r.bindings["exp2"] = binding{uid: "u2", expireAt: now.Add(-5 * time.Second)}  // 已过期

	r.Bind("fresh", "u-fresh")

	if _, ok := r.bindings["exp1"]; ok {
		t.Fatal("exp1 已过期，应先被清理")
	}
	if _, ok := r.bindings["exp2"]; ok {
		t.Fatal("exp2 已过期，应先被清理")
	}
	if _, ok := r.bindings["old"]; !ok {
		t.Fatal("清掉两条过期后容量已够，最旧活键 old 不应被淘汰")
	}
	if _, ok := r.bindings["fresh"]; !ok {
		t.Fatal("fresh 刚写入不应被删")
	}
	if r.evicted != 2 {
		t.Fatalf("evicted=%d want 2（契约 D7：先清过期那一步也计入）", r.evicted)
	}
	if len(r.bindings) != 2 {
		t.Fatalf("bindings len=%d want 2", len(r.bindings))
	}
}

// TestBindEvictsOldestExpireAt：没有过期项时，按 expireAt 升序淘汰最旧的。
func TestBindEvictsOldestExpireAt(t *testing.T) {
	r := newTestRouter(3, time.Minute)
	now := time.Now()
	r.bindings["oldest"] = binding{uid: "a", expireAt: now.Add(1 * time.Second)}
	r.bindings["mid"] = binding{uid: "b", expireAt: now.Add(2 * time.Second)}
	r.bindings["newest"] = binding{uid: "c", expireAt: now.Add(3 * time.Second)}

	r.Bind("fresh", "u-fresh")

	if _, ok := r.bindings["oldest"]; ok {
		t.Fatal("oldest 的 expireAt 最小，应被淘汰")
	}
	for _, key := range []string{"mid", "newest", "fresh"} {
		if _, ok := r.bindings[key]; !ok {
			t.Fatalf("%s 应保留", key)
		}
	}
	if r.evicted != 1 {
		t.Fatalf("evicted=%d want 1", r.evicted)
	}
}

// TestBindNeverEvictsJustWrittenKey：即使新键的 expireAt 最旧，keep 也保它不被删。
func TestBindNeverEvictsJustWrittenKey(t *testing.T) {
	r := newTestRouter(3, time.Minute)
	now := time.Now()
	// 现存三条 expireAt 都远未来；新键 expireAt = bindNow+TTL(1min) 反而是最小的。
	r.bindings["a"] = binding{uid: "ua", expireAt: now.Add(5 * time.Minute)}
	r.bindings["b"] = binding{uid: "ub", expireAt: now.Add(6 * time.Minute)}
	r.bindings["c"] = binding{uid: "uc", expireAt: now.Add(7 * time.Minute)}

	r.Bind("fresh", "u-fresh")

	if _, ok := r.bindings["fresh"]; !ok {
		t.Fatal("fresh 刚写入，即便 expireAt 最旧也必须保留（keep 保护）")
	}
	if _, ok := r.bindings["a"]; ok {
		t.Fatal("a 是现存最旧 expireAt，应被淘汰")
	}
	for _, key := range []string{"b", "c"} {
		if _, ok := r.bindings[key]; !ok {
			t.Fatalf("%s 应保留", key)
		}
	}
	if r.evicted != 1 {
		t.Fatalf("evicted=%d want 1", r.evicted)
	}
}

// TestBindUpdateExistingDoNotEvict：更新已存在的键只续期，不触发淘汰。
func TestBindUpdateExistingDoNotEvict(t *testing.T) {
	r := newTestRouter(2, time.Minute)
	r.Bind("s1", "u1")
	r.Bind("s2", "u2")
	// 此时 len == max == 2；再 Bind 已存在的 s1 只应刷新，不动 s2。
	r.Bind("s1", "u1b")

	if _, ok := r.bindings["s2"]; !ok {
		t.Fatal("更新已有键不应把其它键淘汰掉")
	}
	if b := r.bindings["s1"]; b.uid != "u1b" {
		t.Fatalf("s1.uid=%q want u1b（应被覆盖）", b.uid)
	}
	if r.evicted != 0 {
		t.Fatalf("evicted=%d want 0（更新已有键不淘汰）", r.evicted)
	}
	if len(r.bindings) != 2 {
		t.Fatalf("bindings len=%d want 2", len(r.bindings))
	}
}

// TestLookupRefreshKeepsSessionAlive：Lookup 命中后滑动续期，把临近过期的绑定推后。
func TestLookupRefreshKeepsSessionAlive(t *testing.T) {
	r := newTestRouter(8, time.Hour)
	near := time.Now().Add(2 * time.Second)
	r.bindings["s"] = binding{uid: "u1", expireAt: near}

	uid, ok := r.Lookup("s")
	if !ok || uid != "u1" {
		t.Fatalf("Lookup 应命中 u1，got uid=%q ok=%v", uid, ok)
	}
	refreshed := r.bindings["s"].expireAt
	if !refreshed.After(near) {
		t.Fatalf("Lookup 应把 expireAt 续期到更晚：near=%v refreshed=%v", near, refreshed)
	}
	if refreshed.Before(time.Now().Add(30 * time.Minute)) {
		t.Fatalf("续期应按 TTL(1h) 延长，refreshed=%v 太近", refreshed)
	}
	if r.hits != 1 {
		t.Fatalf("hits=%d want 1", r.hits)
	}
}

// TestPrefixesCappedAndEvictedOldest：前缀表触顶按 lastSeen 升序淘汰最久未出现的。
func TestPrefixesCappedAndEvictedOldest(t *testing.T) {
	r := newTestRouter(3, time.Hour)
	now := time.Now()
	r.prefixes["p1"] = now.Add(-3 * time.Minute)
	r.prefixes["p2"] = now.Add(-2 * time.Minute)
	r.prefixes["p3"] = now.Add(-1 * time.Minute)

	r.NotePrefix("p4") // lastSeen≈now，len=4 > 3

	if _, ok := r.prefixes["p1"]; ok {
		t.Fatal("p1 最久未见，应被淘汰")
	}
	for _, p := range []string{"p2", "p3", "p4"} {
		if _, ok := r.prefixes[p]; !ok {
			t.Fatalf("%s 应保留", p)
		}
	}
	if r.prefixesEvicted != 1 {
		t.Fatalf("prefixesEvicted=%d want 1", r.prefixesEvicted)
	}
	if len(r.prefixes) != 3 {
		t.Fatalf("prefixes len=%d want 3", len(r.prefixes))
	}
}

// TestPrefixTouchingRefreshesRecency：再次触碰的 prefix 刷新 lastSeen，免于被当最旧淘汰。
func TestPrefixTouchingRefreshesRecency(t *testing.T) {
	r := newTestRouter(3, time.Hour)
	now := time.Now()
	r.prefixes["p1"] = now.Add(-3 * time.Minute)
	r.prefixes["p2"] = now.Add(-2 * time.Minute)
	r.prefixes["p3"] = now.Add(-1 * time.Minute)

	r.NotePrefix("p1") // 刷新 p1 到最新，len 仍 3
	if len(r.prefixes) != 3 {
		t.Fatalf("触碰 p1 不应改变长度，got %d", len(r.prefixes))
	}

	r.NotePrefix("p4") // len=4 > 3，此时最久未见是 p2（p1 已被刷新）

	if _, ok := r.prefixes["p1"]; !ok {
		t.Fatal("p1 刚被触碰，应保留")
	}
	if _, ok := r.prefixes["p2"]; ok {
		t.Fatal("p2 现在最久未见，应被淘汰")
	}
	for _, p := range []string{"p3", "p4"} {
		if _, ok := r.prefixes[p]; !ok {
			t.Fatalf("%s 应保留", p)
		}
	}
	if r.prefixesEvicted != 1 {
		t.Fatalf("prefixesEvicted=%d want 1", r.prefixesEvicted)
	}
}

// TestGCPrunesStalePrefixes：gc 只清 2×TTL 未见的前缀，且不计 PrefixesEvicted（D7）。
func TestGCPrunesStalePrefixes(t *testing.T) {
	r := newTestRouter(10, time.Minute)
	now := time.Now()
	r.prefixes["stale"] = now.Add(-3 * time.Minute) // < now-2min
	r.prefixes["fresh"] = now
	r.bindings["bexp"] = binding{uid: "e", expireAt: now.Add(-time.Minute)}
	r.bindings["blive"] = binding{uid: "l", expireAt: now.Add(time.Minute)}

	r.gc()

	if _, ok := r.prefixes["stale"]; ok {
		t.Fatal("stale 超过 2×TTL 未见，应被 gc 清理")
	}
	if _, ok := r.prefixes["fresh"]; !ok {
		t.Fatal("fresh 刚出现，不应被清理")
	}
	if _, ok := r.bindings["bexp"]; ok {
		t.Fatal("bexp 已过期，应被 gc 清理")
	}
	if _, ok := r.bindings["blive"]; !ok {
		t.Fatal("blive 未过期，不应被清理")
	}
	if r.prefixesEvicted != 0 {
		t.Fatalf("prefixesEvicted=%d want 0（gc 的前缀清理不计淘汰数）", r.prefixesEvicted)
	}
}

// TestStatsExposeCapacityAndMarshal：Stats 暴露容量与淘汰计数，序列化含三个新字段名。
func TestStatsExposeCapacityAndMarshal(t *testing.T) {
	r := newTestRouter(2, time.Minute)
	r.Bind("s1", "u1")
	r.Bind("s2", "u2")
	r.Bind("s3", "u3") // 触顶，evicted 至少 1

	r.NotePrefix("a")
	r.NotePrefix("b")
	r.NotePrefix("c") // 触顶，prefixesEvicted 至少 1

	st := r.Stats()
	if st.MaxBindings != 2 {
		t.Fatalf("Stats.MaxBindings=%d want 2", st.MaxBindings)
	}
	if st.Evicted != 1 {
		t.Fatalf("Stats.Evicted=%d want 1", st.Evicted)
	}
	if st.PrefixesEvicted != 1 {
		t.Fatalf("Stats.PrefixesEvicted=%d want 1", st.PrefixesEvicted)
	}

	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal Stats: %v", err)
	}
	s := string(raw)
	for _, key := range []string{`"max_bindings"`, `"evicted"`, `"prefixes_evicted"`} {
		if !strings.Contains(s, key) {
			t.Fatalf("Stats JSON 缺少字段 %s：%s", key, s)
		}
	}
}

// TestStatsShapeZeroValueMarshals：零值 Stats{} 的 JSON 必须含 "max_bindings":0。
//
// 这是 JSON 形状契约，不是 Router 行为——Router.Stats() 恒 Enabled:true 且
// normalizeMaxBindings(<=0) 归 4096，所以 max_bindings:0 的形态只存在于 Stats{} 零值。
// 它守的是「字段存在且无 omitempty」，不是任何运行时路径。
func TestStatsShapeZeroValueMarshals(t *testing.T) {
	raw, err := json.Marshal(Stats{})
	if err != nil {
		t.Fatalf("marshal zero Stats: %v", err)
	}
	if !strings.Contains(string(raw), `"max_bindings":0`) {
		t.Fatalf("零值 Stats JSON 应含 \"max_bindings\":0，got %s", raw)
	}
}

// TestEvictionDoesNotAffectHitRate：淘汰只动 bindings 长度，不动 hits/misses 计数。
func TestEvictionDoesNotAffectHitRate(t *testing.T) {
	r := newTestRouter(2, time.Minute)
	r.Bind("s1", "u1")
	if uid, ok := r.Lookup("s1"); !ok || uid != "u1" {
		t.Fatal("s1 应命中 u1")
	}
	r.Bind("s2", "u2")
	r.Bind("s3", "u3") // 触顶淘汰（s1 的 expireAt 最早，会被淘汰）
	if _, ok := r.Lookup("s2"); !ok {
		t.Fatal("s2 应仍命中（淘汰不应影响其它活键）")
	}
	r.Lookup("missing") // 记一次 miss

	st := r.Stats()
	if st.Evicted < 1 {
		t.Fatalf("Evicted=%d，本用例应至少淘汰 1 条", st.Evicted)
	}
	if st.Hits != 2 {
		t.Fatalf("Hits=%d want 2（淘汰不应改命中计数）", st.Hits)
	}
	if st.Misses != 1 {
		t.Fatalf("Misses=%d want 1", st.Misses)
	}
	want := 2.0 / 3.0
	if math.Abs(st.HitRate-want) > 1e-9 {
		t.Fatalf("HitRate=%v want %v", st.HitRate, want)
	}
}
