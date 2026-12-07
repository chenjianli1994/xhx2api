// Package creditweight 把「今日积分净增」折成账号权重倍率。
//
// 移植自 codearts-manager 的 weightfeed：上游每个账号每天到账的积分（签到、礼包）
// 是「这个号还活着、还能赚钱」最直接的信号，而消耗积分是「这个号在被用」的信号。
// 净增为正 → 说明额度在补给，可以多喂（倍率 2.0）；净增为负且超过阈值 → 说明
// 在净流出，少喂（倍率 0.5）。
//
// 为什么阈值是 5 而不是 0：每日签到一般 50–100 分，一天用量几十到几百，
// ±5 以内基本等于「没变化」，把它当信号会让权重在 2.0/0.5 之间乱跳。
// 5 也是上游 credit_minus 会话迁移的同一条线——面板显示 2.0 的号不该同时被迁移。
package creditweight

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rsfree/xhx2api/internal/usage"
)

// 档位与倍率。
const (
	TierPlus   = "plus"
	TierMinus  = "minus"
	PlusMult   = 2.0
	MinusMult  = 0.5
	DefaultPlusFrom = 5.0
)

// Plan 是权重计划（面板可改）。
type Plan struct {
	// Enabled=false 时所有账号倍率恒为 1，等于关掉这套逻辑。
	Enabled  bool    `json:"enabled"`
	PlusFrom float64 `json:"plus_from"`
}

// DefaultPlan 是首次启动的默认值。
func DefaultPlan() Plan { return Plan{Enabled: true, PlusFrom: DefaultPlusFrom} }

// Normalize 把脏值收回合法范围：阈值必须是 [0, 1e6] 的有限数。
func Normalize(p Plan) Plan {
	if p.PlusFrom < 0 || p.PlusFrom > 1e6 || p.PlusFrom != p.PlusFrom {
		p.PlusFrom = DefaultPlusFrom
		p.Enabled = false // 阈值坏了就关掉，别拿脏参数去改选号
	}
	return p
}

// AccountWeight 是单账号的权重视图。
type AccountWeight struct {
	UID  string  `json:"uid"`
	Net  float64 `json:"net"`
	Tier string  `json:"tier"`
	Mult float64 `json:"mult"`
}

// Snapshot 是面板「权重」页的数据。
type Snapshot struct {
	UpdatedAt string          `json:"updated_at"`
	Plan      Plan            `json:"plan"`
	Tier      map[string]float64 `json:"tier"`
	Accounts  []AccountWeight `json:"accounts"`
}

// Feed 是带磁盘持久化的权重计划 + 实时计算。
type Feed struct {
	mu   sync.RWMutex
	path string
	u    *usage.Recorder
	plan Plan

	// cache 是 Multiplier 的热路径缓存：选号每次都要问，不能每次都全量扫 usage。
	cacheAt time.Time
	cache   map[string]float64
}

// NewFeed 建 Feed 并从 path 读计划（文件不存在 = 默认计划）。
func NewFeed(path string, u *usage.Recorder) *Feed {
	f := &Feed{path: path, u: u, plan: DefaultPlan()}
	if path != "" {
		if raw, err := os.ReadFile(path); err == nil {
			var p Plan
			if json.Unmarshal(raw, &p) == nil {
				f.plan = Normalize(p)
			}
		}
	}
	return f
}

// Plan 返回当前计划副本。
func (f *Feed) Plan() Plan {
	if f == nil {
		return DefaultPlan()
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.plan
}

// SetPlan 更新并落盘（原子替换：读侧永远看不到半截 JSON）。
func (f *Feed) SetPlan(p Plan) error {
	if f == nil {
		return nil
	}
	p = Normalize(p)
	f.mu.Lock()
	f.plan = p
	f.cacheAt = time.Time{}
	f.mu.Unlock()
	if f.path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
		return err
	}
	tmp := f.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f.path)
}

// tierOf 按净增给档位。
func tierOf(net float64, p Plan) string {
	if net >= p.PlusFrom {
		return TierPlus
	}
	return TierMinus
}

// multOf 把档位折成倍率（计划关闭时恒 1）。
func multOf(net float64, p Plan) float64 {
	if !p.Enabled {
		return 1
	}
	if tierOf(net, p) == TierPlus {
		return PlusMult
	}
	return MinusMult
}

// Multiplier 返回 uid 当前倍率（选号热路径；5 秒缓存）。
func (f *Feed) Multiplier(uid string) float64 {
	if f == nil {
		return 1
	}
	f.mu.RLock()
	cached := f.cache
	fresh := time.Since(f.cacheAt) < 5*time.Second
	f.mu.RUnlock()
	if !fresh || cached == nil {
		cached = f.buildCache()
	}
	if m, ok := cached[uid]; ok {
		return m
	}
	// 今天没有记录（没被用、也没到账）→ 按「无变化」处理，倍率 1，
	// 不要因为「没有数据」就判成 minus 把它打入冷宫。
	return 1
}

// buildCache 一次性算出全部账号倍率并缓存。
func (f *Feed) buildCache() map[string]float64 {
	p := f.Plan()
	nets := f.u.NetToday()
	out := make(map[string]float64, len(nets))
	if p.Enabled {
		for uid, net := range nets {
			out[uid] = multOf(net, p)
		}
	}
	f.mu.Lock()
	f.cache, f.cacheAt = out, time.Now()
	f.mu.Unlock()
	return out
}

// Snapshot 生成面板视图：每个「今天有记录」的账号一行。
func (f *Feed) Snapshot() Snapshot {
	p := f.Plan()
	nets := f.u.NetToday()
	snap := Snapshot{
		UpdatedAt: time.Now().In(usageLoc()).Format(time.RFC3339),
		Plan:      p,
		Tier:      map[string]float64{TierPlus: PlusMult, TierMinus: MinusMult},
		// 空结果给 []，别给 null：面板按长度渲染，null 会打断渲染分支。
		Accounts: []AccountWeight{},
	}
	for uid, net := range nets {
		snap.Accounts = append(snap.Accounts, AccountWeight{
			UID: uid, Net: usage.Round2(net), Tier: tierOf(net, p), Mult: multOf(net, p),
		})
	}
	sortWeights(snap.Accounts)
	return snap
}

// usageLoc 与 usage 包的日界保持一致（东八区）。
func usageLoc() *time.Location { return time.FixedZone("CST", 8*3600) }

// sortWeights 按净增降序，净增相同按 uid。
func sortWeights(list []AccountWeight) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0; j-- {
			if list[j].Net > list[j-1].Net || (list[j].Net == list[j-1].Net && list[j].UID < list[j-1].UID) {
				list[j], list[j-1] = list[j-1], list[j]
				continue
			}
			break
		}
	}
}
