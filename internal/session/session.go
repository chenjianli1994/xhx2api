// Package session 实现会话粘性路由：同一段对话尽量打到同一个账号。
//
// 为什么需要：小浣熊的 chat 是无状态的，换号不影响正确性；但同一会话在多个
// 账号之间跳，会让上游看到「同一段上下文短时间内在多个登录态下出现」，这在
// 风控视角里很像共享/爬取流量。粘性把抖动压到「会话级」而不是「请求级」。
//
// 两个键来源：
//   - 客户端显式给了会话 id（x-session-id / conversation_id / prompt_cache_key）；
//   - 没给就用消息前缀指纹（system + 首条 user 的 hash）。
//
// 前缀指纹有个天然缺陷：客户端常把时间戳、工作目录写进 system，每次都变，
// 于是永远凑不成一对。所以面板同时暴露「前缀种数」与「新会话数」，让用户能
// 区分「样本不够」和「指纹不稳定」。
package session

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultMaxBindings 是绑定表与前缀表的默认容量上限。
//
// 为什么要上限：这两个表都以客户端可控的会话键/前缀为 key，长期运行会无界增长。
// 4096 足以覆盖正常并发会话，又不至于让单进程常驻几十万条。
const DefaultMaxBindings = 4096

// Config 是路由参数。
type Config struct {
	TTL        time.Duration // 绑定有效期
	GCInterval time.Duration // 清理周期
	// MaxBindings 是绑定表与前缀表共用的容量上限（契约 D3）；<=0 取 DefaultMaxBindings。
	// 不提供「无上限」语义（契约 D2）。
	MaxBindings int
}

// normalizeMaxBindings 把配置值归一到合法容量：<=0 一律回落默认值。
//
// 会话层归零、配置层拒负（契约 D12）——本函数只负责「会话层归零」，负数在
// 配置层 validate() 就会被拒绝，二者分层，互不冲突。
func normalizeMaxBindings(v int) int {
	if v <= 0 {
		return DefaultMaxBindings
	}
	return v
}

// binding 是一条会话 → 账号的绑定。
type binding struct {
	uid      string
	expireAt time.Time
}

// Router 是并发安全的粘性路由表。
type Router struct {
	cfg Config

	// maxBindings 是当归一后的容量，bindings 与 prefixes 共用（契约 D3）。
	maxBindings int

	mu       sync.Mutex
	bindings map[string]binding
	// prefixes 记录见过的前缀指纹及其最近一次出现时间（只记 key 与时间，不记内容）。
	// 值从 struct{} 改成 time.Time：淘汰需要 lastSeen 排序（契约 §2.3）。
	prefixes map[string]time.Time

	sessions int64
	hits     int64
	misses   int64

	// evicted / prefixesEvicted 是「因触顶清理被删」的累计条数（契约 D7：含先清过期那一步；
	// 周期 gc() 的到期清理不计）。
	evicted         int64
	prefixesEvicted int64

	stop     chan struct{}
	stopOnce sync.Once
}

// New 建路由表并起 GC。
func New(cfg Config) *Router {
	if cfg.TTL <= 0 {
		cfg.TTL = 30 * time.Minute
	}
	if cfg.GCInterval <= 0 {
		cfg.GCInterval = 5 * time.Minute
	}
	r := &Router{
		cfg:         cfg,
		maxBindings: normalizeMaxBindings(cfg.MaxBindings),
		bindings:    map[string]binding{},
		prefixes:    map[string]time.Time{},
		stop:        make(chan struct{}),
	}
	go r.gcLoop()
	return r
}

// Close 停止 GC。
func (r *Router) Close() {
	r.stopOnce.Do(func() { close(r.stop) })
}

func (r *Router) gcLoop() {
	ticker := time.NewTicker(r.cfg.GCInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			r.gc()
		}
	}
}

func (r *Router) gc() {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	// 绑定：过期的全删。
	for key, b := range r.bindings {
		if b.expireAt.Before(now) {
			delete(r.bindings, key)
		}
	}
	// 前缀：只删 2×TTL 未再出现的（契约 D7：这一步不计入 PrefixesEvicted）。
	// 前缀本身没有「过期」概念，只有长时间不再出现才回收。
	staleBefore := now.Add(-2 * r.cfg.TTL)
	for prefix, lastSeen := range r.prefixes {
		if lastSeen.Before(staleBefore) {
			delete(r.prefixes, prefix)
		}
	}
}

// Lookup 查会话绑定的账号；未绑定/已过期返回空。
func (r *Router) Lookup(sessionKey string) (string, bool) {
	if sessionKey == "" {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.bindings[sessionKey]
	if !ok || b.expireAt.Before(time.Now()) {
		if ok {
			delete(r.bindings, sessionKey)
		}
		r.misses++
		return "", false
	}
	b.expireAt = time.Now().Add(r.cfg.TTL) // 滑动续期
	r.bindings[sessionKey] = b
	r.hits++
	return b.uid, true
}

// Bind 把会话绑到账号（已有绑定则覆盖）。
func (r *Router) Bind(sessionKey, uid string) {
	if sessionKey == "" || uid == "" {
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	// 「键是否已存在」的判断必须与写入、淘汰在同一个临界区内完成（契约硬约束）：
	// 锁外先查长度再进锁，会造出并发窗口，让淘汰把并发写入的键误删。
	_, existed := r.bindings[sessionKey]
	r.bindings[sessionKey] = binding{uid: uid, expireAt: now.Add(r.cfg.TTL)}
	r.sessions++
	// 已存在的键只续期、不触发淘汰（契约 §2.3 / 禁止项）；只有新键写入后可能触顶。
	if !existed && len(r.bindings) > r.maxBindings {
		r.evicted += int64(r.pruneBindingsLocked(now, sessionKey))
	}
}

// pruneBindingsLocked 在 holding r.mu 的前提下把绑定表压回 maxBindings。
//
// 三步（契约 D7，返回值为本次删除条数，含先清过期的部分）：
//  1. 先删已过期的——它们本就不该占容量，尽早回收，且优先于淘汰最旧活键；
//  2. 仍超限则按 expireAt 升序淘汰最旧的；
//  3. expireAt 相等时按 key 字典序，保证同一毫秒写入多条时可复现（不 flaky）。
//
// keep 是刚刚写入的键，永不删除。
func (r *Router) pruneBindingsLocked(now time.Time, keep string) int {
	removed := 0
	for key, b := range r.bindings {
		if key == keep {
			continue
		}
		if b.expireAt.Before(now) {
			delete(r.bindings, key)
			removed++
		}
	}
	if len(r.bindings) <= r.maxBindings {
		return removed
	}
	type kv struct {
		key      string
		expireAt time.Time
	}
	cands := make([]kv, 0, len(r.bindings))
	for key, b := range r.bindings {
		if key == keep {
			continue
		}
		cands = append(cands, kv{key: key, expireAt: b.expireAt})
	}
	sort.Slice(cands, func(i, j int) bool {
		if !cands[i].expireAt.Equal(cands[j].expireAt) {
			return cands[i].expireAt.Before(cands[j].expireAt)
		}
		return cands[i].key < cands[j].key
	})
	for _, c := range cands {
		if len(r.bindings) <= r.maxBindings {
			break
		}
		delete(r.bindings, c.key)
		removed++
	}
	return removed
}

// prunePrefixesLocked 在 holding r.mu 的前提下把前缀表压回 maxBindings。
//
// 与绑定不同，前缀没有 expireAt，用 lastSeen 近似：
//  1. 先删 2×TTL 未再出现的（与 gc 同口径）；
//  2. 仍超限则按 lastSeen 升序淘汰最久未出现的；
//  3. lastSeen 相等时按 prefix 字典序，保证同一毫秒写入多条时可复现（契约 S14）。
//
// keep 是本次刚触碰的 prefix，永不删除。返回值本次删除条数。
func (r *Router) prunePrefixesLocked(now time.Time, keep string) int {
	removed := 0
	staleBefore := now.Add(-2 * r.cfg.TTL)
	for prefix, lastSeen := range r.prefixes {
		if prefix == keep {
			continue
		}
		if lastSeen.Before(staleBefore) {
			delete(r.prefixes, prefix)
			removed++
		}
	}
	if len(r.prefixes) <= r.maxBindings {
		return removed
	}
	type kv struct {
		prefix   string
		lastSeen time.Time
	}
	cands := make([]kv, 0, len(r.prefixes))
	for prefix, lastSeen := range r.prefixes {
		if prefix == keep {
			continue
		}
		cands = append(cands, kv{prefix: prefix, lastSeen: lastSeen})
	}
	sort.Slice(cands, func(i, j int) bool {
		if !cands[i].lastSeen.Equal(cands[j].lastSeen) {
			return cands[i].lastSeen.Before(cands[j].lastSeen)
		}
		return cands[i].prefix < cands[j].prefix
	})
	for _, c := range cands {
		if len(r.prefixes) <= r.maxBindings {
			break
		}
		delete(r.prefixes, c.prefix)
		removed++
	}
	return removed
}

// Forget 解除会话绑定（账号冷却/失败换号时调用）。
func (r *Router) Forget(sessionKey string) {
	if sessionKey == "" {
		return
	}
	r.mu.Lock()
	delete(r.bindings, sessionKey)
	r.mu.Unlock()
}

// NotePrefix 记录一个前缀指纹（用于「前缀种数」观测）。
//
// 它是 prefixes 唯一的淘汰触发点（契约 B3）：只有这里写入新前缀后可能触顶，
// 因此淘汰逻辑集中在此，Lookup/Bind 等每请求热点不动前缀表。
func (r *Router) NotePrefix(prefix string) {
	if prefix == "" {
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.prefixes[prefix] = now
	if len(r.prefixes) > r.maxBindings {
		r.prefixesEvicted += int64(r.prunePrefixesLocked(now, prefix))
	}
}

// Stats 返回观测数据。
type Stats struct {
	Bindings   int     `json:"bindings"`
	Prefixes   int     `json:"prefixes"`
	Sessions   int64   `json:"sessions"`
	Hits       int64   `json:"hits"`
	Misses     int64   `json:"misses"`
	HitRate    float64 `json:"hit_rate"`
	TTLSeconds int     `json:"ttl_seconds"`
	Enabled    bool    `json:"enabled"`

	// 以下三个是新增的 JSON 契约字段（契约 §2.7），都不带 omitempty：
	// 面板/`/status` 靠它们渲染容量与淘汰计数，缺字段会被前端当作「无数据」。
	MaxBindings     int   `json:"max_bindings"` // 未启用时为 0（零值形态），Router 恒为归一后的容量
	Evicted         int64 `json:"evicted"`
	PrefixesEvicted int64 `json:"prefixes_evicted"`
}

// Stats 取当前观测。
func (r *Router) Stats() Stats {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := Stats{
		Bindings: len(r.bindings), Prefixes: len(r.prefixes),
		Sessions: r.sessions, Hits: r.hits, Misses: r.misses,
		TTLSeconds: int(r.cfg.TTL.Seconds()), Enabled: true,
		MaxBindings: r.maxBindings, Evicted: r.evicted, PrefixesEvicted: r.prefixesEvicted,
	}
	if total := r.hits + r.misses; total > 0 {
		st.HitRate = float64(r.hits) / float64(total)
	}
	return st
}

// Key 从请求与请求体推导会话键。
//
// 优先级：显式头 > 请求体里的 conversation/prompt_cache_key > 消息前缀指纹。
// 显式头优先，是因为客户端自己最清楚「哪些请求属于同一个会话」；前缀指纹只是
// 没头可用时的启发式。
func Key(headers func(string) string, body []byte) (key string, prefix string) {
	for _, name := range []string{"X-Session-Id", "X-Conversation-Id", "Conversation-Id"} {
		if v := strings.TrimSpace(headers(name)); v != "" {
			return "sid:" + v, ""
		}
	}
	var payload map[string]any
	if len(body) > 0 && json.Unmarshal(body, &payload) == nil {
		for _, field := range []string{"prompt_cache_key", "conversation_id", "session_id", "user"} {
			if v, ok := payload[field].(string); ok && strings.TrimSpace(v) != "" {
				return "sid:" + strings.TrimSpace(v), ""
			}
		}
		if messages, ok := payload["messages"].([]any); ok {
			return "", prefixKey(messages)
		}
		// Responses API 用 input 而不是 messages。
		if input, ok := payload["input"]; ok {
			return "", "p:" + hashJSON(input)
		}
	}
	return "", ""
}

// prefixKey 用「system + 前两条消息」做指纹。
//
// 只取前两条：再往后每次都会变（用户新的问题），取进来等于没有指纹；
// system 与首轮问题在同一次对话里是稳定的。
func prefixKey(messages []any) string {
	var sb strings.Builder
	count := 0
	for _, raw := range messages {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)
		content := flattenContent(msg["content"])
		sb.WriteString(role)
		sb.WriteString("\x00")
		sb.WriteString(content)
		sb.WriteString("\x00")
		count++
		if count >= 2 {
			break
		}
	}
	if sb.Len() == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(sb.String()))
	return "p:" + hex.EncodeToString(sum[:8])
}

// flattenContent 把 content（字符串或多模态数组）拍平成文本用于哈希。
func flattenContent(v any) string {
	switch typed := v.(type) {
	case string:
		return typed
	case []any:
		var sb strings.Builder
		for _, item := range typed {
			part, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if t, ok := part["text"].(string); ok {
				sb.WriteString(t)
			}
			if t, ok := part["type"].(string); ok {
				sb.WriteString(t)
			}
		}
		return sb.String()
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// hashJSON 把任意值哈希成短指纹。
func hashJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}
