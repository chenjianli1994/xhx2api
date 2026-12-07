// Package usage 记录逐请求用量：token 数、耗时、账号归属与协议。
//
// 小浣熊按**积分**计费，而 token 数与积分之间没有公开的换算表（上游只在账单里
// 给结果）。所以 token 数是实测值，积分只做**估算**（Credits 字段），口径与面板
// 模型页一致：x1 倍率 0.5 分/千 token、每请求最低 2 分、倍率取上游 billing_multiplier。
// 估算值一律标注「≈」，不要当账单用。
package usage

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// dayLoc 是日界时区。
//
// 上游账单（daily_grant 的 created_at）按东八区切日，面板也按用户本地日期显示；
// 若这里跟容器 TZ（常为 UTC）走，每天 00:00–08:00 的请求会落到「前一天」，
// 与积分页的「今日消耗」错开 8 小时，看起来就是数字对不上。固定东八区。
var dayLoc = time.FixedZone("CST", 8*3600)

// dayKey 把时刻折成东八区的 YYYY-MM-DD。
func dayKey(t time.Time) string { return t.In(dayLoc).Format("2006-01-02") }

// TodayKey 返回东八区的今天，供调用方对齐日界。
func TodayKey() string { return dayKey(time.Now()) }

// Event 是一次请求的用量记录。
type Event struct {
	Time       time.Time `json:"time"`
	UID        string    `json:"uid,omitempty"`
	Account    string    `json:"account,omitempty"`
	Model      string    `json:"model,omitempty"`
	Protocol   string    `json:"protocol,omitempty"` // chat / messages / responses
	Stream     bool      `json:"stream,omitempty"`
	Status     int       `json:"status"`
	ErrorKind  string    `json:"error_kind,omitempty"`
	Prompt     int64     `json:"prompt_tokens"`
	Completion int64     `json:"completion_tokens"`
	Total      int64     `json:"total_tokens"`
	DurationMS int64     `json:"duration_ms"`
	TTFBMS     int64     `json:"ttfb_ms,omitempty"`
	Attempts   int       `json:"attempts,omitempty"`
	// Credits 是本次请求的**估算**积分消耗（0 = 免费模型或不记录）。
	// 只用于「每日积分」趋势与账号权重分档，不作为对账依据。
	Credits float64 `json:"credits,omitempty"`
	// Multiplier 是本次用到的模型倍率（估算依据，排障时能看出为什么扣这么多）。
	Multiplier float64 `json:"multiplier,omitempty"`
}

// DayBucket 是按日聚合。
type DayBucket struct {
	Date       string `json:"date"`
	Requests   int64  `json:"requests"`
	Failures   int64  `json:"failures"`
	Prompt     int64  `json:"prompt_tokens"`
	Completion int64  `json:"completion_tokens"`
	Total      int64  `json:"total_tokens"`
	// Credits 是当天**估算**消耗的积分（请求侧）。
	Credits float64 `json:"credits"`
	// Income 是当天上游**实际**到账的积分（签到/礼包，见 AddIncome）。
	Income float64 `json:"income"`
}

// AccountDay 是「某账号某天」的聚合。
//
// 账号页要显示「今日调用次数」，每日积分要按账号拆分净增，只有 lifetime 的
// AccountStat 是不够的；单独一张 (date, uid) 维度的表最直接，也便于算权重。
type AccountDay struct {
	Date     string  `json:"date"`
	UID      string  `json:"uid"`
	Account  string  `json:"account,omitempty"`
	Requests int64   `json:"requests"`
	Failures int64   `json:"failures"`
	Total    int64   `json:"total_tokens"`
	Credits  float64 `json:"credits"`
	Income   float64 `json:"income"`
}

// Net 是当天净增（收入 - 消耗）。
func (d AccountDay) Net() float64 { return Round2(d.Income - d.Credits) }

// Round2 保留两位小数：积分是整数分，估算值带一长串小数只会让表格难读。
func Round2(v float64) float64 { return math.Round(v*100) / 100 }

// AccountStat 是按账号聚合。
type AccountStat struct {
	UID        string `json:"uid"`
	Account    string `json:"account,omitempty"`
	Requests   int64  `json:"requests"`
	Failures   int64  `json:"failures"`
	Prompt     int64  `json:"prompt_tokens"`
	Completion int64  `json:"completion_tokens"`
	Total      int64  `json:"total_tokens"`
	LastUsed   string `json:"last_used,omitempty"`
	// Credits 是该账号累计**估算**消耗的积分。
	Credits float64 `json:"credits"`
}

// Recorder 是并发安全的用量记录器。
type Recorder struct {
	mu   sync.RWMutex
	path string
	// lifetime 是进程启动以来的累计（面板顶部大数字）。
	lifetime AccountStat
	// accounts 按 uid 聚合。
	accounts map[string]*AccountStat
	// days 按日期聚合（保留 62 天，够看两个月趋势）。
	days map[string]*DayBucket
	// accDays 是 (date, uid) 维度：账号页「今日调用」与权重分档的数据源。
	accDays map[string]map[string]*AccountDay
	// recent 是最近 200 条明细（面板「用量明细」）。
	recent []Event
	dirty  bool
}

const (
	maxRecent = 200
	maxDays   = 62
)

// New 建记录器；path 为空 = 不落盘（测试/裸用）。
func New(path string) *Recorder {
	r := &Recorder{
		path: path, accounts: map[string]*AccountStat{}, days: map[string]*DayBucket{},
		accDays: map[string]map[string]*AccountDay{},
	}
	if path != "" {
		_ = r.load()
	}
	return r
}

// Record 记一笔。并发安全；落盘由 Flush 周期做。
func (r *Recorder) Record(ev Event) {
	if r == nil {
		return
	}
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lifetime.Requests++
	r.lifetime.Prompt += ev.Prompt
	r.lifetime.Completion += ev.Completion
	r.lifetime.Total += ev.Total
	r.lifetime.Credits += ev.Credits
	if ev.Status >= 400 || ev.ErrorKind != "" {
		r.lifetime.Failures++
	}
	if ev.UID != "" {
		stat := r.accounts[ev.UID]
		if stat == nil {
			stat = &AccountStat{UID: ev.UID, Account: ev.Account}
			r.accounts[ev.UID] = stat
		}
		stat.Requests++
		stat.Prompt += ev.Prompt
		stat.Completion += ev.Completion
		stat.Total += ev.Total
		stat.Credits += ev.Credits
		stat.LastUsed = ev.Time.Format(time.RFC3339)
		if ev.Status >= 400 || ev.ErrorKind != "" {
			stat.Failures++
		}
	}
	day := dayKey(ev.Time)
	bucket := r.days[day]
	if bucket == nil {
		bucket = &DayBucket{Date: day}
		r.days[day] = bucket
		r.pruneDaysLocked()
	}
	bucket.Requests++
	bucket.Prompt += ev.Prompt
	bucket.Completion += ev.Completion
	bucket.Total += ev.Total
	bucket.Credits += ev.Credits
	if ev.Status >= 400 || ev.ErrorKind != "" {
		bucket.Failures++
	}
	if ev.UID != "" {
		ad := r.accountDayLocked(day, ev.UID, ev.Account)
		ad.Requests++
		ad.Total += ev.Total
		ad.Credits += ev.Credits
		if ev.Status >= 400 || ev.ErrorKind != "" {
			ad.Failures++
		}
	}
	r.recent = append(r.recent, ev)
	if len(r.recent) > maxRecent {
		r.recent = r.recent[len(r.recent)-maxRecent:]
	}
	r.dirty = true
}

// accountDayLocked 取（或建）某账号某天的聚合；调用方已持锁。
func (r *Recorder) accountDayLocked(day, uid, account string) *AccountDay {
	m := r.accDays[day]
	if m == nil {
		m = map[string]*AccountDay{}
		r.accDays[day] = m
	}
	ad := m[uid]
	if ad == nil {
		ad = &AccountDay{Date: day, UID: uid, Account: account}
		m[uid] = ad
	}
	return ad
}

// AddIncome 记一笔上游**实际**到账的积分（签到 daily_grant、礼包等）。
//
// 与 Record 分开是因为它不是请求：没有 token、没有账号耗时，只有「哪天到账多少」。
// 幂等由调用方保证（上游按天只发一次），这里只累加。
func (r *Recorder) AddIncome(uid, account string, credits float64, at time.Time) {
	if r == nil || uid == "" || credits == 0 {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	day := dayKey(at)
	r.mu.Lock()
	defer r.mu.Unlock()
	if bucket := r.days[day]; bucket != nil {
		bucket.Income += credits
	} else {
		r.days[day] = &DayBucket{Date: day, Income: credits}
		r.pruneDaysLocked()
	}
	r.accountDayLocked(day, uid, account).Income += credits
	r.dirty = true
}

// pruneDaysLocked 只留最近 maxDays 天（按日期字符串排序即时间序）。
func (r *Recorder) pruneDaysLocked() {
	if len(r.days) <= maxDays {
		return
	}
	keys := make([]string, 0, len(r.days))
	for k := range r.days {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys[:len(keys)-maxDays] {
		delete(r.days, k)
		delete(r.accDays, k)
	}
}

// Snapshot 是面板用的整体视图。
type Snapshot struct {
	Lifetime   AccountStat   `json:"lifetime"`
	Accounts   []AccountStat `json:"accounts"`
	Days       []DayBucket   `json:"days"`
	AccountDay []AccountDay  `json:"account_days"`
	Recent     []Event       `json:"recent"`
}

// Snapshot 取当前快照（按请求数降序）。
func (r *Recorder) Snapshot() Snapshot {
	if r == nil {
		return Snapshot{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := Snapshot{Lifetime: r.lifetime}
	for _, stat := range r.accounts {
		out.Accounts = append(out.Accounts, *stat)
	}
	sort.Slice(out.Accounts, func(i, j int) bool { return out.Accounts[i].Requests > out.Accounts[j].Requests })
	for _, d := range r.days {
		out.Days = append(out.Days, *d)
	}
	sort.Slice(out.Days, func(i, j int) bool { return out.Days[i].Date < out.Days[j].Date })
	out.AccountDay = r.accountDaysLocked(0)
	out.Recent = append(out.Recent, r.recent...)
	if len(out.Recent) > maxRecent {
		out.Recent = out.Recent[len(out.Recent)-maxRecent:]
	}
	return out
}

// AccountDays 返回最近 days 天（<=0 = 全部）的 (日期, 账号) 聚合，按日期升序。
func (r *Recorder) AccountDays(days int) []AccountDay {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.accountDaysLocked(days)
}

// accountDaysLocked 是 AccountDays 的实现；调用方已持锁。
//
// 单独拆出来是因为 Snapshot 已在 RLock 里：Go 的 RWMutex 不可重入，
// 持读锁再 RLock 一次会在有写者排队时死锁。
func (r *Recorder) accountDaysLocked(days int) []AccountDay {
	keys := make([]string, 0, len(r.accDays))
	for k := range r.accDays {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if days > 0 && len(keys) > days {
		keys = keys[len(keys)-days:]
	}
	// 空结果也给 []：JSON 里 null 会让「按长度渲染」的前端直接抛错。
	out := []AccountDay{}
	for _, k := range keys {
		m := r.accDays[k]
		uids := make([]string, 0, len(m))
		for uid := range m {
			uids = append(uids, uid)
		}
		sort.Strings(uids)
		for _, uid := range uids {
			out = append(out, *m[uid])
		}
	}
	return out
}

// Today 返回东八区今天的每个账号聚合（账号页「今日调用」与权重分档用）。
func (r *Recorder) Today() []AccountDay {
	if r == nil {
		return nil
	}
	today := TodayKey()
	r.mu.RLock()
	defer r.mu.RUnlock()
	m := r.accDays[today]
	out := make([]AccountDay, 0, len(m))
	for _, ad := range m {
		out = append(out, *ad)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UID < out[j].UID })
	return out
}

// TodayByUID 返回东八区今天 uid → 聚合（含 0 值缺失即没有请求）。
func (r *Recorder) TodayByUID() map[string]AccountDay {
	out := map[string]AccountDay{}
	for _, ad := range r.Today() {
		out[ad.UID] = ad
	}
	return out
}

// NetToday 返回东八区今天每个账号的净增积分（收入 - 消耗），缺失账号不出现在表里。
func (r *Recorder) NetToday() map[string]float64 {
	out := map[string]float64{}
	for uid, ad := range r.TodayByUID() {
		out[uid] = ad.Net()
	}
	return out
}

// Reset 清空统计（面板「重置用量」）。
func (r *Recorder) Reset() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.lifetime = AccountStat{}
	r.accounts = map[string]*AccountStat{}
	r.days = map[string]*DayBucket{}
	r.accDays = map[string]map[string]*AccountDay{}
	r.recent = nil
	r.dirty = true
	r.mu.Unlock()
	_ = r.Flush()
}

// flushFile 是落盘结构。
type flushFile struct {
	SavedAt  time.Time                          `json:"saved_at"`
	Lifetime AccountStat                        `json:"lifetime"`
	Accounts map[string]*AccountStat            `json:"accounts"`
	Days     map[string]*DayBucket              `json:"days"`
	AccDays  map[string]map[string]*AccountDay  `json:"account_days"`
}

// flushMu 串行化落盘（退出信号与周期 flusher 可能同时进来）。
var flushMu sync.Mutex

// Flush 落盘（脏才写）。
func (r *Recorder) Flush() error {
	if r == nil || r.path == "" {
		return nil
	}
	flushMu.Lock()
	defer flushMu.Unlock()
	r.mu.Lock()
	if !r.dirty {
		r.mu.Unlock()
		return nil
	}
	payload := flushFile{
		SavedAt: time.Now(), Lifetime: r.lifetime, Accounts: r.accounts,
		Days: r.days, AccDays: r.accDays,
	}
	r.dirty = false
	r.mu.Unlock()
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o700); err != nil {
		return err
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, r.path)
}

// load 从磁盘恢复累计。
func (r *Recorder) load() error {
	raw, err := os.ReadFile(r.path)
	if err != nil {
		return err
	}
	var payload flushFile
	if err := json.Unmarshal(raw, &payload); err != nil {
		return err
	}
	r.lifetime = payload.Lifetime
	if payload.Accounts != nil {
		r.accounts = payload.Accounts
	}
	if payload.Days != nil {
		r.days = payload.Days
	}
	if payload.AccDays != nil {
		r.accDays = payload.AccDays
	}
	return nil
}

// StartFlusher 周期落盘。
func (r *Recorder) StartFlusher(stop <-chan struct{}, interval time.Duration) {
	if r == nil || r.path == "" {
		return
	}
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				// 同 pool.StartFlusher：最后一次落盘由停机流程负责。
				return
			case <-ticker.C:
				_ = r.Flush()
			}
		}
	}()
}
