// Package pool 管理账号池：选号、在途上限、冷却、熔断、降权与状态持久化。
//
// 设计立场（与上游风控对齐）：
//
//   - **宁可漏判，不可误伤**。把参数错误判成额度不足，会让一个还能用的号白关
//     12 小时；把限流判成登录失效，连败几次就把号自动禁用了。所以「罚号」只在
//     证据明确时发生（见 upstream.Classify 的收窄判据）。
//   - **冷却不是禁用**。冷却只影响选号，账号仍然签到、续期、刷新余额；只有
//     人工禁用（Disabled）才真正退出池子。
//   - **状态要落盘**。重启后如果冷却/熔断状态全丢，一批刚被打满的号会立刻
//     重新投入使用，等于把风控窗口白送给上游。
package pool

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

// ErrNoAccount 池里没有可用账号（全部冷却/禁用/不可用）。
var ErrNoAccount = errors.New("没有可用账号")

// ErrNoCapacity 池里有账号，但全部达到了在途上限。
//
// 与 ErrNoAccount 分开是因为处置完全不同：前者要等（几百毫秒后就有位置），
// 后者等也没用（号在冷却/被禁用）。实测上游单账号并发超过 10-12 会回
// 429 limiter_request_error，所以宁可在这里排队，也别把请求打进上游换一个
// 60 秒冷却回来。
var ErrNoCapacity = errors.New("所有账号都在途已满")

// Strategy 是选号策略。
type Strategy string

const (
	// StrategyRoundRobin 在可用账号间轮转（默认）：均匀摊平额度消耗。
	StrategyRoundRobin Strategy = "round_robin"
	// StrategyPriority 按 priority 升序（数值越小越优先），同优先级内轮转。
	StrategyPriority Strategy = "priority"
	// StrategyWeighted 按权重随机：闲置越久权重越高（见 idle_weight_per_hour），
	// 冷却恢复的号会被优先补偿。
	StrategyWeighted Strategy = "weighted_random"
	// StrategyLeastInflight 优先选在途最少的号：慢请求场景下吞吐最好。
	StrategyLeastInflight Strategy = "least_inflight"
	// StrategySmoothWeighted 是平滑加权轮询（Nginx 的 smooth WRR，移植自
	// workbuddy-manager 的 grouppool._select_next_account）。
	//
	// 与 weighted_random 的区别：随机只保证「长期比例对」，短时间内会连续命中
	// 同一个号（小池子里尤其明显，看起来像打一个号往死里用）；平滑轮询把每个号
	// 的权重累加进 current，每次选 current 最大的再减去总权重，既精确按权重
	// 分配、又不会连续重复。权重口径与 weighted_random 完全一致（weightOf）。
	StrategySmoothWeighted Strategy = "smooth_weighted"
	// StrategyWeightPriority 按最终权重（weightOf：手写权重 × 到期/闲置加成）从高到低选，
	// 同权重内轮转。与 smooth_weighted 的「按比例分摊」不同：低权重号只在高权重号
	// 都不可用（在途满/冷却/禁用/被排除）时才会被选中——会话重新选号时优先挑权重高的。
	StrategyWeightPriority Strategy = "weight_priority"
)

// ParseStrategy 校验策略名。
func ParseStrategy(raw string) (Strategy, error) {
	switch Strategy(strings.ToLower(strings.TrimSpace(raw))) {
	case "", StrategyRoundRobin:
		return StrategyRoundRobin, nil
	case StrategyPriority:
		return StrategyPriority, nil
	case StrategyWeighted, "weighted", "random":
		return StrategyWeighted, nil
	case StrategySmoothWeighted, "smooth", "swrr":
		return StrategySmoothWeighted, nil
	case StrategyWeightPriority, "weighted_priority":
		return StrategyWeightPriority, nil
	// "least_in_flight" 是历史别名：旧面板的 <select> 曾把这个带下划线的值写进
	// config.json。它必须继续解析成功，否则旧配置升级即报「未知选号策略」；
	// 归一成规范值后，/status 与面板回显也就跟着变成 least_inflight 了。
	case StrategyLeastInflight, "least", "least_in_flight":
		return StrategyLeastInflight, nil
	}
	return StrategyRoundRobin, fmt.Errorf("未知选号策略 %q（可选 round_robin/priority/weighted_random/least_inflight/smooth_weighted/weight_priority）", raw)
}

// 到期积分分档的判档窗口与默认加成，移植自 workbuddy2api 的
// internal/pool（pick.go 的 weightOf 与 cooldown.go 的 dueTier）。
//
// 四档互斥：命中最近一档给固定加成，不看那批积分有多少，也不按「快过期积分 /
// 总余额」缩放——只要有一个批次落在更近的窗口里就吃更高权重。默认 12/8/5/3
// 是让 6 小时档压过闲置补偿上限（5）与相邻档差，否则紧迫度说了不算。
//
// 判档窗口固定不配：本仓手上只有「最早一批每日积分到期时刻」这一个快照
// （scheduler 从 bills 的 expire_at 反推，见 upstream.earliestBatchExpiry），
// 而每日积分有效期就是 7 天，四档窗口与它天然对齐。要改加成权重用
// pool.due_weight_6h/1d/3d/7d，要关某一档把它设 0。
const (
	dueWindow6H = 6 * time.Hour
	dueWindow1D = 24 * time.Hour
	dueWindow3D = 72 * time.Hour
	dueWindow7D = 168 * time.Hour

	// DefaultDueWeight* 是四档的出厂加成（config 未配时使用）。
	DefaultDueWeight6H = 12.0
	DefaultDueWeight1D = 8.0
	DefaultDueWeight3D = 5.0
	DefaultDueWeight7D = 3.0
)

// Config 是池的运行参数（main 从 config 注入，面板可热改一部分）。
type Config struct {
	Strategy      Strategy
	MaxInFlight   int           // 单账号在途上限，0 = 不限
	BreakerThresh int           // 连续失败达到该值触发熔断
	BreakerCool   time.Duration // 熔断初始冷却
	BreakerMax    time.Duration // 熔断冷却封顶（连续熔断指数放大）
	DegradeThresh int           // 连续失败达到该值开始降权
	DegradeCool   time.Duration // 降权持续时长
	SoftRateBase  time.Duration // 429 软冷却基数
	SoftRateMax   time.Duration // 软冷却封顶
	// LockCool / LockCoolMax 是账号级风控封禁（200109）的冷却与封顶。
	//
	// 与 SoftRate 分开是因为上游把话说死了：「限制将在几小时后自动解除，
	// 期间不支持提前恢复」。按限流退避（十几秒）去撞，等于每 15 秒自证一次
	// 异常调用；2026-12-10 实测封禁落地后 1.7 小时仍不可用。
	LockCool      time.Duration
	LockCoolMax   time.Duration
	PlanCool      time.Duration // 额度不足冷却（0 = 到次日 04:00）
	IdleWeightPer time.Duration // 每闲置多久权重 +1
	IdleWeightMax float64       // 权重上限
	// IdleWeightDisabled 关闭闲置补偿（config: pool.idle_weight_max=0）。裸构造
	// 收不到显式 0，只有 main 装配时才会置 true，避免把零值误当「关闭」。
	IdleWeightDisabled bool
	// DueWeight6H/1D/3D/7D 是到期积分四档的固定加成（config: pool.due_weight_*）。
	// 0 = 关闭该档（显式关掉是有效配置，不能用 <=0 当「未配置」吞掉）。
	DueWeight6H float64
	DueWeight1D float64
	DueWeight3D float64
	DueWeight7D float64
	StateFile   string
	// OnAccountLocked 在账号被判风控封禁时回调（告警用）。nil = 不告警。
	//
	// 回调在锁外异步执行：告警要发 HTTP，不能占着池锁阻塞其它请求。
	OnAccountLocked func(uid, nickname, note string)
}

// Entry 是对外（面板）的账号视图。
type Entry struct {
	UID           string `json:"uid"`
	Nickname      string `json:"nickname"`
	Disabled      bool   `json:"disabled"`
	Paused        bool   `json:"paused"`
	CooldownUntil int64  `json:"cooldown_until"` // unix 秒；0 = 不在冷却
	CooldownKind  string `json:"cooldown_kind,omitempty"`
	CooldownNote  string `json:"cooldown_note,omitempty"`
	BreakerUntil  int64  `json:"breaker_until"`
	DegradeUntil  int64  `json:"degrade_until"`
	FailCount     int    `json:"fail_count"`
	InFlight      int    `json:"in_flight"`
	Credits       int64  `json:"credits"`
	CreditAt      string `json:"credit_at,omitempty"`
	// CreditExpire / CreditExpirePoints 是「最近一批每日积分到期」的快照：
	// 到期时刻（unix 秒）与那一刻会作废的积分额（只算每日批次，不含奖励/充值）。
	// 上游 balance 不返回到期时间，只能从 bills 的 expire_at 反推，所以这里只是
	// 上一次刷新时的观测值——过期不清理，面板按 now 判断是否已过去。
	CreditExpire       int64  `json:"credit_expire,omitempty"`
	CreditExpirePoints int64  `json:"credit_expire_points,omitempty"`
	CheckedIn          string `json:"checked_in"`
	LastError          string `json:"last_error,omitempty"`
	LastErrorAt        int64  `json:"last_error_at,omitempty"`
	LastUsed           int64  `json:"last_used"`
	LastSuccess        int64  `json:"last_success"`
	Total              int64  `json:"total"`
	Success            int64  `json:"success"`
	Fail               int64  `json:"fail"`
	AvgLatencyMS       int64  `json:"avg_latency_ms"`
	SessionDead        int    `json:"session_dead"`
	// Weight 是当前生效的权重（闲置补偿 + 到期积分紧迫度加成 + 1 的底数，
	// 最后乘手写权重），weighted_random / smooth_weighted 两个策略都按它抽样/累加。
	Weight       float64 `json:"weight"`
	WeightManual float64 `json:"weight_manual"`
	// CreditDueTier 是当前命中的到期档位（0 = 未落档 / 无批次，6/24/72/168 小时），
	// 由 weightOf 用同一个 dueTier 判定，面板据此说明「为什么这个号权重更高」。
	CreditDueTier int    `json:"credit_due_tier"`
	ExpiresAt     int64  `json:"expires_at"`
	ImportedAt    string `json:"imported_at,omitempty"`
	FilePath      string `json:"file,omitempty"`
	HasRefresh    bool   `json:"has_refresh"`
	// RefreshedAt / SessionCapped 把 auth 侧的续期时刻与残票标记透传到面板，
	// 面板展示 Token 状态时无需回查账号文件或再次加锁。
	RefreshedAt   string `json:"refreshed_at,omitempty"`
	SessionCapped bool   `json:"session_capped,omitempty"`
	// DeviceBound 是上游可信设备绑定态：bound / unbound / ""（还没查过）。
	// 只有 bound 的号才会拿到每日积分，是「签到一直没分」的唯一解释。
	DeviceBound string `json:"device_bound,omitempty"`
	Realm       string `json:"realm"`
}

// Counts 是池的汇总计数（/status 与面板总览）。
type Counts struct {
	Total     int `json:"total"`
	Healthy   int `json:"healthy"`
	Cooling   int `json:"cooling"`
	Disabled  int `json:"disabled"`
	InFlight  int `json:"in_flight"`
	Available int `json:"available"`
}

// Pool 是并发安全的账号池。
type Pool struct {
	mu     sync.RWMutex
	cfg    Config
	auths  map[string]*auth.Auth
	order  []string // 稳定顺序（按导入顺序），决定轮转起点
	states map[string]*State
	cursor int

	dirtyMu sync.Mutex
	dirty   bool
}

// New 建池。
func New(cfg Config) *Pool {
	cfg = normalizeConfig(cfg)
	return &Pool{
		cfg:    cfg,
		auths:  map[string]*auth.Auth{},
		states: map[string]*State{},
	}
}

// normalizeConfig 补齐默认值（非正值一律回落，不报错——参数写错不该让服务起不来）。
func normalizeConfig(cfg Config) Config {
	if cfg.Strategy == "" {
		cfg.Strategy = StrategyRoundRobin
	}
	if cfg.MaxInFlight <= 0 {
		cfg.MaxInFlight = 3
	}
	if cfg.BreakerThresh <= 0 {
		cfg.BreakerThresh = 3
	}
	if cfg.BreakerCool <= 0 {
		cfg.BreakerCool = 10 * time.Minute
	}
	if cfg.BreakerMax <= 0 {
		cfg.BreakerMax = 2 * time.Hour
	}
	if cfg.DegradeThresh <= 0 {
		cfg.DegradeThresh = 5
	}
	if cfg.DegradeCool <= 0 {
		cfg.DegradeCool = 10 * time.Minute
	}
	// 429 的恢复是秒级的：2026-12-10 直连实测，20 并发被拒后 1 秒，同号单请求
	// 即 200；429 在 0.2~0.6s 内返回，说明是入口限流器直接拒、没进推理。
	//
	// 所以基数取 3s、封顶 15s：够让限流窗口滑过，又不会把一次抖动放大成
	// 分钟级黑洞（单号部署下那等于全站 503）。旧默认 60s 起、2h 封顶是
	// 按「上游真的在惩罚这个号」假设定的，实测不成立。
	//
	// 但也不能不冷却：持续撞墙会让 429 计数累积，实测 10~22 个就升级成
	// 200109 封禁数小时——那是另一类错误（account_locked）要处理的事。
	if cfg.SoftRateBase <= 0 {
		cfg.SoftRateBase = 3 * time.Second
	}
	if cfg.SoftRateMax <= 0 {
		cfg.SoftRateMax = 15 * time.Second
	}
	// 风控封禁按上游自己的说法定：几小时后自动解除。4h 是下限而不是上限——
	// 宁可多等，也别在窗口内反复撞墙（撞一次就多一条异常调用记录）。
	if cfg.LockCool <= 0 {
		cfg.LockCool = 4 * time.Hour
	}
	if cfg.LockCoolMax <= 0 {
		cfg.LockCoolMax = 12 * time.Hour
	}
	if cfg.IdleWeightPer <= 0 {
		cfg.IdleWeightPer = 30 * time.Minute
	}
	if cfg.IdleWeightDisabled {
		cfg.IdleWeightMax = 0
	} else if cfg.IdleWeightMax <= 0 {
		cfg.IdleWeightMax = 5
	}
	// 到期档权重只挡负值：0 是「关闭该档」的有效配置（见 Config 字段注释），
	// 出厂正值由 cmd/server 的 defaults() 给，pool 裸构造时不参与加权。
	if cfg.DueWeight6H < 0 {
		cfg.DueWeight6H = DefaultDueWeight6H
	}
	if cfg.DueWeight1D < 0 {
		cfg.DueWeight1D = DefaultDueWeight1D
	}
	if cfg.DueWeight3D < 0 {
		cfg.DueWeight3D = DefaultDueWeight3D
	}
	if cfg.DueWeight7D < 0 {
		cfg.DueWeight7D = DefaultDueWeight7D
	}
	return cfg
}

// Config 返回当前参数快照。
func (p *Pool) Config() Config {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cfg
}

// Configure 热更新参数（面板保存配置后调用）。
func (p *Pool) Configure(fn func(*Config)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	before := p.cfg.Strategy
	fn(&p.cfg)
	p.cfg = normalizeConfig(p.cfg)
	// 策略变了就清平滑轮询的相位。累加器记的是「按旧权重各号还欠几次」，
	// 换成新策略后这笔账既对不上新权重、也没有复现价值；留着只会让切换后的
	// 前几轮选号被历史拖偏（面板上表现为「刚换成平滑轮询就连续打同一个号」）。
	if p.cfg.Strategy != before {
		p.resetSWRRLocked()
	}
}

// dueTier 把「最近一批积分还剩多久到期」折算成档位小时标签（6/24/72/168），
// 未落任何窗口返回 0。判档只有这一处：weightOf 的加成与面板 Entry.CreditDueTier
// 都从这里取，避免「页面说 1 天档、选号按 3 天档加权」这种两处各判一套的漂移。
//
// 窗口配 0（关档）时自然不命中：left 恒为正数，`left <= 0` 永假。
func (p *Pool) dueTier(left time.Duration) int {
	switch {
	case left <= 0:
		return 0
	case left <= dueWindow6H:
		return 6
	case left <= dueWindow1D:
		return 24
	case left <= dueWindow3D:
		return 72
	case left <= dueWindow7D:
		return 168
	}
	return 0
}

// dueLeftLocked 返回最近一批未过期积分的剩余时长（调用方持锁）。
//
// 只用 State.CreditExpire 这一个快照（scheduler 刷新时写入的最早一批每日积分
// 到期时刻）。已过期直接返回 ok=false 而不是负数：到期即作废，那笔积分不该
// 再抬权重，也不该因为「过期得最狠」把账号顶到最高档。
func (p *Pool) dueLeftLocked(st *State, now time.Time) (time.Duration, bool) {
	if st == nil || st.CreditExpire <= 0 {
		return 0, false
	}
	left := time.Unix(st.CreditExpire, 0).Sub(now)
	if left <= 0 {
		return 0, false
	}
	return left, true
}

// dueBonusLocked 是命中档位的固定加成（调用方持锁）。
func (p *Pool) dueBonusLocked(st *State, now time.Time) float64 {
	left, ok := p.dueLeftLocked(st, now)
	if !ok {
		return 0
	}
	switch p.dueTier(left) {
	case 6:
		return p.cfg.DueWeight6H
	case 24:
		return p.cfg.DueWeight1D
	case 72:
		return p.cfg.DueWeight3D
	case 168:
		return p.cfg.DueWeight7D
	}
	return 0
}

// SyncToDir 与 auths 目录对齐：新账号加入、已删除文件账号剔除（状态保留）。
//
// 状态保留是刻意的：用户把账号文件挪走再挪回来，冷却/统计不该重置——
// 否则「摘出去避风头再放回」就成了绕过冷却的后门。
func (p *Pool) SyncToDir(auths []*auth.Auth) (added, removed int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := map[string]bool{}
	for _, a := range auths {
		if a == nil || a.UID == "" {
			continue
		}
		seen[a.UID] = true
		if _, exists := p.auths[a.UID]; !exists {
			p.auths[a.UID] = a
			p.order = append(p.order, a.UID)
			added++
			if p.states[a.UID] == nil {
				p.states[a.UID] = newState(a)
			}
		} else {
			// 已存在：保留状态，换用最新的凭证对象（目录重载后 token 可能更新）。
			p.auths[a.UID] = a
			if st := p.states[a.UID]; st != nil {
				st.Nickname = a.Snapshot().Nickname
			}
		}
	}
	for uid := range p.auths {
		if !seen[uid] {
			delete(p.auths, uid)
			removed++
		}
	}
	if removed > 0 {
		kept := p.order[:0]
		for _, uid := range p.order {
			if _, ok := p.auths[uid]; ok {
				kept = append(kept, uid)
			}
		}
		p.order = kept
	}
	p.markDirtyLocked()
	return added, removed
}

// Add 加入一个账号（面板导入成功后调用）。
func (p *Pool) Add(a *auth.Auth) {
	if a == nil || a.UID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.auths[a.UID]; !exists {
		p.order = append(p.order, a.UID)
	}
	p.auths[a.UID] = a
	if p.states[a.UID] == nil {
		p.states[a.UID] = newState(a)
	} else {
		// 重新导入同一个号：清掉「登录态失效」标记（用户显然刚重新登录过），
		// 但保留额度冷却——重新登录不会让上游的额度恢复。
		st := p.states[a.UID]
		st.SessionDead = 0
		st.Disabled = false
		st.LastError = ""
		st.LastErrorAt = 0
		if st.CooldownKind == "session_dead" {
			st.CooldownUntil = 0
			st.CooldownKind = ""
		}
	}
	p.markDirtyLocked()
}

// Remove 从池里移除账号（不删文件）。
func (p *Pool) Remove(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.auths, uid)
	kept := p.order[:0]
	for _, id := range p.order {
		if id != uid {
			kept = append(kept, id)
		}
	}
	p.order = kept
	p.markDirtyLocked()
}

// AuthByUID 取凭证对象。
func (p *Pool) AuthByUID(uid string) *auth.Auth {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.auths[uid]
}

// FirstAvailable 取一个「不冷却、不禁用」的账号（不占用在途），用于拉目录/查余额
// 这类一次性动作。没有可用号时返回 nil。
func (p *Pool) FirstAvailable() *auth.Auth {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	for _, uid := range p.order {
		if p.availableLocked(uid, now) {
			return p.auths[uid]
		}
	}
	return nil
}

// availableLocked 判断账号当前是否可承接新请求（不看在途）。
func (p *Pool) availableLocked(uid string, now time.Time) bool {
	a := p.auths[uid]
	st := p.states[uid]
	if a == nil || st == nil {
		return false
	}
	if st.Disabled || st.Paused {
		return false
	}
	ts := now.Unix()
	if st.CooldownUntil > ts || st.BreakerUntil > ts {
		return false
	}
	return true
}

// Lease 是一次选号的租约：调用方必须在请求结束时 Release，否则在途计数会泄漏，
// 该账号会在 max_in_flight 次之后永久不可用。
type Lease struct {
	UID     string
	Started time.Time
	pool    *Pool
	once    sync.Once
}

// Auth 返回租约对应的凭证。
func (l *Lease) Auth() *auth.Auth {
	if l == nil || l.pool == nil {
		return nil
	}
	return l.pool.AuthByUID(l.UID)
}

// PickUID 选指定的账号（会话粘性用）。账号不可用时返回 ErrNoAccount，
// 由调用方决定是回退到普通 Pick 还是换号。
func (p *Pool) PickUID(uid string) (*Lease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if !p.availableLocked(uid, now) {
		return nil, ErrNoAccount
	}
	st := p.states[uid]
	st.InFlight++
	st.LastUsed = now.Unix()
	return &Lease{UID: uid, Started: now, pool: p}, nil
}

// Pick 选一个可用账号并占用一个在途名额。
//
// exclude 是本次请求已经失败过的 uid（换号重试时排除，避免在同一个号上打转）。
// minCredits > 0 时跳过已知余额不足的号（额度冷却还没生效时的兜底）。
func (p *Pool) Pick(exclude map[string]bool, minCredits int64) (*Lease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pickLocked(exclude, minCredits, false)
}

// PickWait 与 Pick 相同，但「全部账号在途已满」时最多等 wait 再软回退。
//
// 这段时间不是空转：等的是别的请求结束、把在途名额还回来。
// ctx 取消立刻返回（客户端断开时不要继续占位）。
func (p *Pool) PickWait(ctx context.Context, exclude map[string]bool, minCredits int64, wait time.Duration) (*Lease, error) {
	if wait <= 0 {
		return p.Pick(exclude, minCredits)
	}
	deadline := time.Now().Add(wait)
	for {
		p.mu.Lock()
		lease, err := p.pickLocked(exclude, minCredits, true)
		p.mu.Unlock()
		if err == nil {
			return lease, nil
		}
		if !errors.Is(err, ErrNoCapacity) {
			return nil, err
		}
		if time.Now().After(deadline) {
			// 等不到了：按老行为软回退（多排一个），宁可慢也别拒。
			return p.Pick(exclude, minCredits)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
}

// pickLocked 是选号的真实实现（调用方持锁）。
//
// requireUnder=true 时，所有账号都在途满会返回 ErrNoCapacity，由 PickWait 决定等不等。
func (p *Pool) pickLocked(exclude map[string]bool, minCredits int64, requireUnder bool) (*Lease, error) {
	now := time.Now()
	candidates := make([]string, 0, len(p.order))
	inflight := map[string]int{}
	for _, uid := range p.order {
		if exclude != nil && exclude[uid] {
			continue
		}
		if !p.availableLocked(uid, now) {
			continue
		}
		st := p.states[uid]
		if minCredits > 0 && st.Credits > 0 && st.Credits < minCredits {
			continue
		}
		inflight[uid] = st.InFlight
		candidates = append(candidates, uid)
	}
	if len(candidates) == 0 {
		return nil, ErrNoAccount
	}
	// 在途上限：先按上限过滤。
	//
	// 这里是**软**上限：全都满了还是挑一个（多排一个总比直接拒好）。
	// 硬性等待在 PickWait 里做——因为上游确实有并发限制：2026-11-01 三账号
	// 两个模型实测，单账号**第 6 个**在途请求起就 429（0.1s 内、不排队），
	// 且额度按账号算、跨模型共享。超发不会「多挤一个」，只会把号打进去。
	under := candidates[:0]
	for _, uid := range candidates {
		if inflight[uid] < p.cfg.MaxInFlight {
			under = append(under, uid)
		}
	}
	if len(under) > 0 {
		candidates = under
	} else if requireUnder {
		return nil, ErrNoCapacity
	}

	var chosen string
	switch p.cfg.Strategy {
	case StrategyPriority:
		chosen = p.pickPriority(candidates)
	case StrategyWeighted:
		chosen = p.pickWeighted(candidates, now)
	case StrategySmoothWeighted:
		chosen = p.pickSmoothWeighted(candidates, now)
	case StrategyWeightPriority:
		chosen = p.pickWeightPriority(candidates, now)
	case StrategyLeastInflight:
		chosen = p.pickLeastInflight(candidates, inflight)
	default:
		chosen = p.pickRoundRobin(candidates)
	}
	st := p.states[chosen]
	st.InFlight++
	st.LastUsed = now.Unix()
	return &Lease{UID: chosen, Started: now, pool: p}, nil
}

// pickRoundRobin 从游标位置起找第一个候选，保证「每个号轮流用」而不是随机。
func (p *Pool) pickRoundRobin(candidates []string) string {
	if len(candidates) == 0 {
		return ""
	}
	// 以 order 里的位置做游标扫描；候选是 order 的子集，所以扫一遍一定能命中。
	for i := 0; i < len(p.order); i++ {
		idx := (p.cursor + i) % len(p.order)
		uid := p.order[idx]
		for _, c := range candidates {
			if c == uid {
				p.cursor = (idx + 1) % len(p.order)
				return uid
			}
		}
	}
	return candidates[0]
}

// pickPriority 按 priority（存在 State.Priority）升序，同优先级内轮转。
func (p *Pool) pickPriority(candidates []string) string {
	best := candidates[0]
	for _, uid := range candidates[1:] {
		if p.states[uid].Priority < p.states[best].Priority {
			best = uid
		}
	}
	// 同优先级的多个号之间仍走轮转，避免总是打死第一个。
	same := candidates[:0]
	for _, uid := range candidates {
		if p.states[uid].Priority == p.states[best].Priority {
			same = append(same, uid)
		}
	}
	if len(same) > 1 {
		return p.pickRoundRobin(same)
	}
	return best
}

// pickWeighted 按「闲置补偿」权重随机。
func (p *Pool) pickWeighted(candidates []string, now time.Time) string {
	weights := make([]float64, len(candidates))
	var total float64
	for i, uid := range candidates {
		w := p.weightOf(p.states[uid], now)
		weights[i] = w
		total += w
	}
	if total <= 0 {
		return p.pickRoundRobin(candidates)
	}
	r := rand.Float64() * total
	for i, w := range weights {
		r -= w
		if r <= 0 {
			return candidates[i]
		}
	}
	return candidates[len(candidates)-1]
}

// swrrFloorWeight 是平滑轮询权重的下限，与 weightOf 的钳位同值。
//
// 它同时充当 NaN 闸门：NaN 与任何数比较都为 false，一次坏倍率（除零、上游返回
// 异常值）就能把这个号的累加器永久污染成 NaN——之后它每次比较都输，等于从池子里
// 静默消失。权重在 weightOf 里已经钳到 ≥0.05，这里再拦一次是因为 weightOf 的
// 钳位对 NaN 同样不生效（NaN < 0.05 也是 false）。
const swrrFloorWeight = 0.05

// pickSmoothWeighted 是平滑加权轮询（Nginx smooth WRR）：每个候选先把权重加到
// 自己的 current 上，选 current 最大者，再让它减去本轮总权重。
//
// 为什么不是加权随机：随机只保证长期比例，小池子里会连续命中同一个号（三次里两次
// 打到同一个，看起来像把号往死里用）。平滑轮询既按权重分配、又不会连续重复，
// 权重口径与 weighted_random 完全一致（同一个 weightOf）。
//
// 调用方持锁；now 由调用方给（测试要固定时间，生产传 pickLocked 的 now）。
func (p *Pool) pickSmoothWeighted(candidates []string, now time.Time) string {
	if len(candidates) == 0 {
		return ""
	}
	total := 0.0
	best := candidates[0]
	bestScore := math.Inf(-1)
	for _, uid := range candidates {
		st := p.states[uid]
		w := p.weightOf(st, now)
		if math.IsNaN(w) || w < swrrFloorWeight {
			w = swrrFloorWeight
		}
		st.SWRRCurrent += w
		total += w
		// 严格大于：并列时保留先遍历到的那个。生产路径上 candidates 是按 p.order
		// 生成的，等价于「池内更靠前的号赢」；换 >= 就会变成最后遍历到的赢，选号方向
		// 依赖遍历方向，同样的配置重启后倾斜方向会变，排障时无从复现。
		if st.SWRRCurrent > bestScore {
			bestScore = st.SWRRCurrent
			best = uid
		}
	}
	p.states[best].SWRRCurrent -= total
	return best
}

// pickWeightPriority 取当前 weightOf 最大的候选；并列时走轮转，避免同等权重的
// 账号里永远只选池内靠前的那个。权重口径与 smooth_weighted 相同。
//
// 与 smooth_weighted 的语义差别：smooth 给每个号按比例分流量（9:4 交错），
// 本函数是「先用满权重最高的那一档，不可用时才让位给下一档」。
func (p *Pool) pickWeightPriority(candidates []string, now time.Time) string {
	if len(candidates) == 0 {
		return ""
	}
	best := math.Inf(-1)
	for _, uid := range candidates {
		w := p.weightOf(p.states[uid], now)
		if math.IsNaN(w) {
			// NaN 与任何数比较都为 false，不拦会让整个号在比较里消失。
			w = swrrFloorWeight
		}
		if w > best {
			best = w
		}
	}
	tied := make([]string, 0, len(candidates))
	for _, uid := range candidates {
		w := p.weightOf(p.states[uid], now)
		if math.IsNaN(w) {
			w = swrrFloorWeight
		}
		if w >= best-1e-9 {
			tied = append(tied, uid)
		}
	}
	return p.pickRoundRobin(tied)
}

// resetSWRRLocked 把全部账号的平滑轮询累加器归零（调用方持锁）。
func (p *Pool) resetSWRRLocked() {
	for _, st := range p.states {
		if st != nil {
			st.SWRRCurrent = 0
		}
	}
}

// pickLeastInflight 取在途最少的号（相同则轮转）。
func (p *Pool) pickLeastInflight(candidates []string, inflight map[string]int) string {
	least := inflight[candidates[0]]
	for _, uid := range candidates[1:] {
		if inflight[uid] < least {
			least = inflight[uid]
		}
	}
	tied := candidates[:0]
	for _, uid := range candidates {
		if inflight[uid] == least {
			tied = append(tied, uid)
		}
	}
	return p.pickRoundRobin(tied)
}

// weightOf 计算权重，公式与 workbuddy2api 的 internal/pool（pick.go weightOf）同口径：
//
//	weight = (1 + 到期积分档加成 + 闲置补偿) × 手写权重
//
// 为什么是加法：到期档表达的是「谁更紧迫」的相对排序。乘进手写权重的话，
// 手写 0.1 的号即使 6 小时内到期也会被压到比闲置号还低，紧迫度等于白算。
// 底数 1.0 保证全员无积分无闲置时权重也不为 0（否则抽签退化）。
//
// 与上游的两处刻意差异：
//   - 上游还有「余额项 = credits/maxCredits × credit_weight（出厂 10）」。不移植：
//     余额多不多已经由管理员的手写权重与日常消耗体现，再叠一个能压过档位差的
//     余额项，就会出现「快过期的号反而不被选中」——那正是上游 10.0 出厂值的成因。
//   - 上游没有「今日积分净增倍率」，本仓原本有，2026-12-08 按要求移除：净增高
//     说明这个号刚被大量使用，与「到期优先」的目标正好相反。
//
// 降权期（DegradeUntil）×0.2 放在最后：它表达「这个号最近在连败」，应压过一切
// 正向加成。闲置项单独按 IdleWeightMax 封顶（与上游一致），不是把总量钳到 5。
func (p *Pool) weightOf(st *State, now time.Time) float64 {
	idle := 0.0
	if !p.cfg.IdleWeightDisabled {
		if st.LastUsed > 0 {
			if d := now.Sub(time.Unix(st.LastUsed, 0)); d > 0 {
				idle = float64(d) / float64(p.cfg.IdleWeightPer)
			}
		} else {
			idle = p.cfg.IdleWeightMax // 从未用过的号给满闲置补偿，尽快试水
		}
	}
	if idle > p.cfg.IdleWeightMax {
		idle = p.cfg.IdleWeightMax
	}
	if idle < 0 {
		idle = 0
	}

	w := 1 + p.dueBonusLocked(st, now) + idle
	w *= NormalizeWeight(st.WeightManual)
	if now.Unix() < st.DegradeUntil {
		w *= 0.2
	}
	if limit := (1 + p.cfg.IdleWeightMax + maxDueWeight(p.cfg)) * MaxManualWeight; w > limit {
		w = limit
	}
	if w < 0.05 {
		w = 0.05
	}
	return w
}

// maxDueWeight 是四档加成里的最大值，用于算权重上界（防配置填出天文数字）。
func maxDueWeight(cfg Config) float64 {
	m := 0.0
	for _, v := range []float64{cfg.DueWeight6H, cfg.DueWeight1D, cfg.DueWeight3D, cfg.DueWeight7D} {
		if v > m {
			m = v
		}
	}
	return m
}

// Release 结算一次请求。
//
// kind 是错误分类；nil 表示成功。latency 只用于面板统计。
// 这是**唯一**的埋点汇聚处：流式/非流式、成功/失败都走这里，两条口径不会漂移。
func (l *Lease) Release(kind *ErrKind, message string, latency time.Duration) {
	if l == nil || l.pool == nil {
		return
	}
	l.once.Do(func() {
		l.pool.release(l.UID, kind, message, latency, l.Started)
	})
}

// ReleaseSuccess 是 Release(nil) 的语义糖。
func (l *Lease) ReleaseSuccess(latency time.Duration) { l.Release(nil, "", latency) }

// ErrKind 是 pool 对 upstream.ErrKind 的最小依赖（避免循环 import）。
//
// upstream 不依赖 pool，pool 也不 import upstream；两者用这个别名在 main 里桥接。
type ErrKind = string

func (p *Pool) release(uid string, kind *ErrKind, message string, latency time.Duration, started time.Time) {
	// 告警必须在锁外发：它要打 HTTP，占着池锁会把所有请求一起卡住。
	// defer 是 LIFO，先注册的告警在后面的 Unlock 之后执行。
	var (
		notifyFn                    func(string, string, string)
		lockUID, lockNick, lockNote string
	)
	defer func() {
		if notifyFn != nil {
			go notifyFn(lockUID, lockNick, lockNote)
		}
	}()
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[uid]
	if st == nil {
		return
	}
	if st.InFlight > 0 {
		st.InFlight--
	}
	now := time.Now()
	// client / none 不是账号的问题：客户端传错参数（400）或无法归类的错误，
	// 只留 last_error 供排障，**整条不进账号统计**——不计 Total/Fail/FailCount、
	// 不参与平均延迟、不触发降权。否则下游一个错参数就能把好号喂到
	// DegradeThresh，账号页的成功率也失去意义（2026-11-02 线上：16 条
	// temperature 400 给 5 个号各记了失败，成功率被拖到 21%-35%）。
	if kind != nil && (*kind == "client" || *kind == "none") {
		st.LastError = truncateText(message, 200)
		st.LastErrorAt = now.Unix()
		p.markDirtyLocked()
		return
	}
	st.Total++
	// 滑动平均延迟（面板看趋势用；首次直接取样本）。
	if latency > 0 {
		ms := latency.Milliseconds()
		if st.AvgLatencyMS == 0 {
			st.AvgLatencyMS = ms
		} else {
			st.AvgLatencyMS = (st.AvgLatencyMS*4 + ms) / 5
		}
	}
	if kind == nil {
		st.Success++
		st.FailCount = 0
		st.SessionDead = 0
		st.LastSuccess = now.Unix()
		st.LastError = ""
		st.LastErrorAt = 0
		st.SoftRateLevel = 0
		st.LockCount = 0
		st.CooldownUntil = 0
		st.CooldownKind = ""
		st.CooldownNote = ""
		st.BreakerUntil = 0
		st.DegradeUntil = 0
		p.markDirtyLocked()
		return
	}
	st.Fail++
	// soft_rate 不计「连续失败」：上游入口限流器拒的是「这一秒的请求」，
	// 不是「这个号不行」。计入 FailCount 会让高并发下的一次抖动把好号
	// 喂到 DegradeThresh（默认 5 次），触发降权——那是为「号真的坏了」
	// 准备的机制，不该被限流消费。
	//
	// Fail 仍然 ++：对调用方而言这次请求确实失败了，成功率要如实反映。
	if *kind != "soft_rate" {
		st.FailCount++
	}
	st.LastError = truncateText(message, 200)
	st.LastErrorAt = now.Unix()
	if p.applyPenaltyLocked(st, *kind, now) {
		notifyFn = p.cfg.OnAccountLocked
		lockUID, lockNick, lockNote = uid, st.Nickname, st.CooldownNote
	}
	p.markDirtyLocked()
}

// applyPenaltyLocked 按错误类别决定惩罚。这里是「不误伤」原则的落点：
// 只有 plan_limit / soft_rate / account_locked / session_dead(累计) /
// server(熔断) 会真正影响选号。
// 返回值表示这次惩罚是否属于「账号级风控封禁」，调用方据此发告警。
//
// 向上取整并保证至少 1 秒：State 里存的是秒级时间戳，500ms 的冷却直接取
// Unix() 会得到「现在就到期」，等于没冷却（实测踩过：15s 以下都正常，但测试里
// 用毫秒级值会静默失效）。
func cooldownUntil(now time.Time, d time.Duration) int64 {
	secs := int64(d / time.Second)
	if d%time.Second != 0 {
		secs++
	}
	if secs < 1 {
		secs = 1
	}
	return now.Unix() + secs
}

func (p *Pool) applyPenaltyLocked(st *State, kind ErrKind, now time.Time) bool {
	switch ErrKind(kind) {
	case "plan_limit":
		cool := p.cfg.PlanCool
		if cool <= 0 {
			st.CooldownUntil = NextPlanReset(now).Unix()
			st.CooldownKind = "plan_limit"
			st.CooldownNote = "额度不足（冷却至次日 04:00）"
			return false
		}
		st.CooldownUntil = cooldownUntil(now, cool)
		st.CooldownKind = "plan_limit"
		st.CooldownNote = "额度不足"
	case "soft_rate":
		// 指数退避：3s → 6s → 12s …，封顶 soft_rate_max（默认 15s）。
		// 基数这么小是实测结论：200103 被拒后 1 秒同号即恢复 200，
		// 按分钟级退避等于自己废号。
		st.SoftRateLevel++
		cool := p.cfg.SoftRateBase << minInt(st.SoftRateLevel-1, 10)
		if cool > p.cfg.SoftRateMax || cool <= 0 {
			cool = p.cfg.SoftRateMax
		}
		st.CooldownUntil = cooldownUntil(now, cool)
		st.CooldownKind = "soft_rate"
		st.CooldownNote = fmt.Sprintf("限流，冷却 %s（第 %d 级退避）", shortDur(cool), st.SoftRateLevel)
	case "account_locked":
		// 上游风控封禁：冷却按小时算，且**不走 soft_rate 的指数退避**——
		// 那是为秒级限流器设计的，套到「几小时不可提前恢复」上等于每 15 秒
		// 去撞一次已经关上的门，每撞一次都给风控画像加一分。
		//
		// 重复封禁说明这个号已被重点标记，退避翻倍；成功一次即清零重来。
		st.LockCount++
		cool := p.cfg.LockCool << minInt(st.LockCount-1, 4)
		if cool > p.cfg.LockCoolMax || cool <= 0 {
			cool = p.cfg.LockCoolMax
		}
		st.CooldownUntil = cooldownUntil(now, cool)
		st.CooldownKind = "account_locked"
		// 文案要短：账号表的「状态」列窄，超过十来个字就被截断，而
		// 真正要读的是「第几次 + 多久」。完整说明放在 last_error 里。
		st.CooldownNote = fmt.Sprintf("风控封禁（第 %d 次），%s 后重试", st.LockCount, shortDur(cool))
		return true
	case "session_dead":
		st.SessionDead++
		// 单次 401 可能只是 token 恰好过期（续期还能救）。连续 3 次才认为真失效。
		if st.SessionDead >= 3 {
			st.Disabled = true
			st.CooldownNote = "登录态连续失效，已自动禁用"
		} else {
			st.CooldownUntil = cooldownUntil(now, 2*time.Minute)
			st.CooldownKind = "session_dead"
			st.CooldownNote = fmt.Sprintf("登录态失效（第 %d 次），等待续期或重新登录", st.SessionDead)
		}
	case "server":
		if st.FailCount >= p.cfg.BreakerThresh {
			// 连续熔断：每次翻倍，封顶 BreakerMax。
			level := st.FailCount - p.cfg.BreakerThresh
			cool := p.cfg.BreakerCool << minInt(level, 8)
			if cool > p.cfg.BreakerMax || cool <= 0 {
				cool = p.cfg.BreakerMax
			}
			st.BreakerUntil = cooldownUntil(now, cool)
			st.CooldownKind = "server"
			st.CooldownNote = fmt.Sprintf("连续上游异常，熔断 %s", shortDur(cool))
		}
	case "gateway":
		// 网关超时/502：换号，但不罚号（这是链路问题，不是账号问题）。
		st.CooldownUntil = cooldownUntil(now, 15*time.Second)
		st.CooldownKind = "gateway"
		st.CooldownNote = "上游网关超时，短暂回避"
	case "busy":
		// 排队：换号，不罚号。
		st.CooldownUntil = cooldownUntil(now, 45*time.Second)
		st.CooldownKind = "busy"
		st.CooldownNote = "上游模型排队，短暂回避"
	case "not_found":
		st.CooldownUntil = cooldownUntil(now, time.Minute)
		st.CooldownKind = "not_found"
		st.CooldownNote = "上游 404，短暂回避"
	default:
		// client / none / reasoning_loop：不罚号，只累计降权观察。
		if st.FailCount >= p.cfg.DegradeThresh {
			st.DegradeUntil = cooldownUntil(now, p.cfg.DegradeCool)
		}
	}
	return false
}

// List 返回全部账号视图（按池内顺序）。
func (p *Pool) List() []Entry {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	out := make([]Entry, 0, len(p.order))
	for _, uid := range p.order {
		a := p.auths[uid]
		st := p.states[uid]
		if a == nil || st == nil {
			continue
		}
		snap := a.Snapshot()
		entry := Entry{
			UID: uid, Nickname: firstNonEmpty(snap.Nickname, uid),
			Disabled: st.Disabled, Paused: st.Paused,
			CooldownUntil: st.CooldownUntil, CooldownKind: st.CooldownKind, CooldownNote: st.CooldownNote,
			BreakerUntil: st.BreakerUntil, DegradeUntil: st.DegradeUntil,
			FailCount: st.FailCount, InFlight: st.InFlight,
			Credits: firstNonZero(st.Credits, snap.Credit), CreditAt: snap.CreditAt,
			CreditExpire: st.CreditExpire, CreditExpirePoints: st.CreditExpirePoints,
			CheckedIn: snap.CheckedIn, LastError: st.LastError, LastErrorAt: st.LastErrorAt,
			LastUsed: st.LastUsed, LastSuccess: st.LastSuccess,
			Total: st.Total, Success: st.Success, Fail: st.Fail,
			AvgLatencyMS: st.AvgLatencyMS, SessionDead: st.SessionDead,
			Weight:       round2(p.weightOf(st, now)),
			WeightManual: NormalizeWeight(st.WeightManual),
			CreditDueTier: func() int {
				left, ok := p.dueLeftLocked(st, now)
				if !ok {
					return 0
				}
				return p.dueTier(left)
			}(),
			ExpiresAt: snap.ExpiresAt, ImportedAt: snap.ImportedAt,
			FilePath: a.FilePath, HasRefresh: a.CanRefresh(),
			RefreshedAt: snap.RefreshedAt, SessionCapped: snap.SessionCapped,
			DeviceBound: snap.DeviceBound,
			Realm:       auth.RealmCN,
		}
		out = append(out, entry)
	}
	return out
}

// Counts 汇总池状态。
func (p *Pool) Counts() Counts {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	var c Counts
	c.Total = len(p.order)
	for _, uid := range p.order {
		st := p.states[uid]
		if st == nil {
			continue
		}
		c.InFlight += st.InFlight
		if st.Disabled {
			c.Disabled++
			continue
		}
		if st.CooldownUntil > now.Unix() || st.BreakerUntil > now.Unix() || st.Paused {
			c.Cooling++
			continue
		}
		c.Healthy++
	}
	c.Available = c.Healthy
	return c
}

// UIDs 返回池内全部 uid（快照）。
func (p *Pool) UIDs() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, len(p.order))
	copy(out, p.order)
	return out
}

// SetDisabled 人工禁用/解禁（禁用 = 完全退出选号，但保号任务仍会执行）。
func (p *Pool) SetDisabled(uid string, disabled bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[uid]
	if st == nil {
		return false
	}
	st.Disabled = disabled
	if !disabled {
		st.CooldownUntil = 0
		st.CooldownKind = ""
		st.CooldownNote = ""
		st.BreakerUntil = 0
		st.SessionDead = 0
		st.LastError = ""
		st.LastErrorAt = 0
	}
	p.markDirtyLocked()
	return true
}

// SetPaused 人工暂停（临时摘流量：仍在池里，签到/续期照常）。
func (p *Pool) SetPaused(uid string, paused bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[uid]
	if st == nil {
		return false
	}
	st.Paused = paused
	p.markDirtyLocked()
	return true
}

// Revive 解冻：清掉所有冷却/熔断/降权/失效计数。
func (p *Pool) Revive(uid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[uid]
	if st == nil {
		return false
	}
	st.Disabled = false
	st.Paused = false
	st.CooldownUntil = 0
	st.CooldownKind = ""
	st.CooldownNote = ""
	st.BreakerUntil = 0
	st.DegradeUntil = 0
	st.FailCount = 0
	st.SessionDead = 0
	st.LastError = ""
	st.LastErrorAt = 0
	p.markDirtyLocked()
	return true
}

// NoteCredits 更新已知积分（余额刷新/拒绝报文里拿到的值）。
func (p *Pool) NoteCredits(uid string, credits int64) {
	if credits < 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if st := p.states[uid]; st != nil {
		st.Credits = credits
		p.markDirtyLocked()
	}
}

// NoteCreditExpiry 记录「最近一批每日积分的到期时刻与额度」（余额刷新时拿到）。
//
// expire<=0 表示上游这次没给出任何未过期批次（例如今天还没发分），此时清掉旧值：
// 留着上一次的旧时刻会让面板在批次已经作废后继续报「即将到期」。
func (p *Pool) NoteCreditExpiry(uid string, expire, points int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.states[uid]
	if st == nil {
		return
	}
	if expire <= 0 {
		st.CreditExpire, st.CreditExpirePoints = 0, 0
	} else {
		st.CreditExpire, st.CreditExpirePoints = expire, points
	}
	p.markDirtyLocked()
}

// NoteRegistered 记录「上游确认该号今天有每日发放」等外部事实。
func (p *Pool) NoteCheckedIn(uid string, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if st := p.states[uid]; st != nil {
		st.CheckedInAt = at.Format("2006-01-02")
		p.markDirtyLocked()
	}
}

// AvailableUIDs 返回当前可承接请求的 uid 列表（按池内顺序）。
func (p *Pool) AvailableUIDs() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	out := make([]string, 0, len(p.order))
	for _, uid := range p.order {
		if p.availableLocked(uid, now) {
			out = append(out, uid)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// 辅助

func newState(a *auth.Auth) *State {
	snap := a.Snapshot()
	return &State{
		UID: snap.UID, Nickname: snap.Nickname,
		Credits: snap.Credit, CreditAt: snap.CreditAt, CheckedInAt: snap.CheckedIn,
		Priority: 100,
		// 显式写 0 而不是靠零值：累加器一旦被谁误抄成持久化字段，
		// 这里就是「新建账号从零相位起跑」的唯一注解。
		SWRRCurrent: 0,
	}
}

// NextPlanReset 返回下一个额度重置时刻（次日 04:00，东八区）。
//
// 为什么是 04:00 而不是 00:00：上游每日积分在 00:00 发放，但账单/限流状态
// 在零点前后仍有几分钟的抖动窗口。把解冻推迟到 04:00，避免刚过零点就
// 拿一个还没恢复额度的号去撞墙（撞一次就是再关 12 小时）。
func NextPlanReset(now time.Time) time.Time {
	loc := shanghai()
	local := now.In(loc)
	reset := time.Date(local.Year(), local.Month(), local.Day(), 4, 0, 0, 0, loc)
	if !reset.After(local) {
		reset = reset.Add(24 * time.Hour)
	}
	return reset
}

func shanghai() *time.Location {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.FixedZone("CST", 8*3600)
}

func shortDur(d time.Duration) string {
	if d >= time.Hour {
		return fmt.Sprintf("%.1fh", d.Hours())
	}
	if d >= time.Minute {
		return fmt.Sprintf("%.0fm", d.Minutes())
	}
	return fmt.Sprintf("%.0fs", d.Seconds())
}

func truncateText(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func firstNonZero(values ...int64) int64 {
	for _, v := range values {
		if v != 0 {
			return v
		}
	}
	return 0
}

func round2(v float64) float64 {
	return float64(int(v*100+0.5)) / 100
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// hashUID 把 uid 稳定映射到 [0,n)，供分片/分组用（egress、A/B）。
func hashUID(uid string, n int) int {
	if n <= 0 {
		return 0
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(uid))
	return int(h.Sum32() % uint32(n))
}

// SortedUIDs 返回排序后的 uid（面板稳定展示）。
func (p *Pool) SortedUIDs() []string {
	uids := p.UIDs()
	sort.Strings(uids)
	return uids
}
