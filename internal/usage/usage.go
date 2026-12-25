// Package usage 记录逐请求用量：token 数、耗时、账号归属与协议。
//
// 小浣熊按**积分**计费，而 token 数与积分之间没有公开的换算表（上游只在账单里
// 给结果）。所以 token 数是实测值，积分只做**估算**（Credits 字段），口径与面板
// 模型页一致：x1 倍率 0.25 分/千 token、每请求最低 1 分、倍率取上游 billing_multiplier。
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
	// FP 是外发 body 的指纹。客户端在失败后会把同一条消息原样重发，
	// 每次都是独立 HTTP 请求，网关不去重就只能看着「今日调用」翻 5 倍。
	// 空 = 不参与去重（生图、健康检查等）。
	FP string `json:"fp,omitempty"`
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
	// UniqueRequests / Repeats 把 Requests 拆成「真正不同的请求」与「同 body 重发」。
	//
	// 拆分理由：客户端（dsh 等）失败后按 retryPolicy 原样重发同一条消息，每次都是
	// 独立 HTTP 请求，网关如实计数就会让「今日调用」看起来翻好几倍。Requests 仍是
	// 真实收到的请求数（计费口径），UniqueRequests 才是「用户发了几句话」。
	UniqueRequests int64 `json:"unique_requests,omitempty"`
	Repeats        int64 `json:"repeats,omitempty"`
	// BalanceOpen / BalanceAt 是当天**第一次**拿到的真实余额与时刻；
	// BalanceSpent 是当天最后余额相对它的下降量（真实扣分），负数代表当天净涨。
	//
	// 为什么单开一组字段而不是修正 Credits：Credits 是「token × 假设单价」的估算，
	// 与上游实际扣费差一个数量级（实测同一天估算 635 分、余额只掉 7 分），而
	// 单价从未有证据。真实扣分只能从余额差读出来，两者口径不同不能互相覆盖。
	BalanceOpen   float64   `json:"balance_open,omitempty"`
	BalanceAt     float64   `json:"balance_at,omitempty"`
	BalanceOpenAt time.Time `json:"balance_open_at,omitempty"`
	BalanceTime   time.Time `json:"balance_time,omitempty"`
	// IncomeAtOpen 是「定开盘那一刻已经到账的累计收入」。
	//
	// 用途：开盘余额晚于零点时（进程当天才起、或账号刚导入），Income 里含开盘前
	// 到账的奖励，直接拿它减余额差会把开盘前的收入算成「这段时间的消耗」。扣掉
	// 这个基线，`Income - IncomeAtOpen` 才是开盘之后真正到账的部分。
	IncomeAtOpen float64 `json:"income_at_open,omitempty"`
	// LastAt 是当天最后一次收到请求的时刻（面板「最近 X 分钟前」）。
	//
	// 单独记在按天表里而不是复用 AccountStat.LastUsed：后者是跨天的，
	// 「今天还没调过」和「三天前调过」在按天视角下都是空，混用会显示错。
	LastAt time.Time `json:"last_at,omitempty"`
	// SpentBills / BillsAt 是「上游今日消费流水合计」的缓存。
	//
	// 为什么不能只靠余额差：SpendReal 用「收入差 − 余额差」，两个采样时刻错开时
	// 会互相抵消。2026-12-13 实测 8299378：今天领 300、真实扣 40，余额差算出
	// −260（领分记账与余额采样错位），钳零后消耗恒为 0，面板一直显示「耗 0」。
	// 流水是流量口径，与采样时刻无关，用它兜底才准。
	SpentBills float64   `json:"spent_bills,omitempty"`
	BillsAt    time.Time `json:"bills_at,omitempty"`
}

// Spent 返回余额下降量（正 = 扣分，负 = 当天净涨）；没有余额采样时为 0。
//
// 它是**存量**变化，不是「今天花了多少」：签到到账会让它变负。要算消耗请用
// SpendReal；也不要拿 Income - Spent 当净增，那会把收入算两遍。
func (d AccountDay) Spent() float64 {
	if !d.HasBalance() {
		return 0
	}
	return Round2(d.BalanceOpen - d.BalanceAt)
}

// NetChange 是「今日净增值」= 今日到账 - 今日真实消耗，与面板副行的
// 「获 X · 耗 Y」严格自洽（X - Y 就是它）。
//
// 为什么不用余额差直接当净增：开盘采样常常晚于零点（进程当天才起、账号当天
// 才导入），那段余额差只覆盖「开盘→现在」，会把开盘前到账的奖励丢在净增之外
// ——用户看到「获 9,300 · 耗 0」却净增 0，会以为账算错了。用收入减消耗，
// 至少把「今天到底涨了多少」按已知的两项算出来；已知项本身不全（开盘前的
// 消耗没计入）这件事由面板的「自HH:MM」标注，不藏在数字里。
func (d AccountDay) NetChange() float64 {
	if !d.HasBalance() {
		return Round2(d.Income - d.Credits)
	}
	spend, _ := d.SpendReal()
	return Round2(d.Income - spend)
}

// SpendReal 返回「今日真实消耗」以及它是否来自余额采样。
//
// 口径：开盘之后到账的收入，减去同一时段的余额净变化。收入不是消耗，
// 所以必须先把收入从余额变化里剥出来：
//
//	消耗 = (Income - IncomeAtOpen) - (BalanceAt - BalanceOpen)
//
// 结果钳到 0：流水的到账时刻与余额采样时刻不可能严格同源，低个几分钱时
// 会算出负消耗，那没有意义。
func (d AccountDay) SpendReal() (float64, bool) {
	fromBills, hasBills := d.spendFromBills()
	if !d.HasBalance() {
		if hasBills {
			return fromBills, true
		}
		return Round2(d.Credits), false
	}
	income := d.Income - d.IncomeAtOpen
	spend := income - (d.BalanceAt - d.BalanceOpen)
	if spend < 0 {
		spend = 0
	}
	spend = Round2(spend)
	// 两个来源取大：余额差在「收入记账与余额采样错位」时会低估（甚至钳成 0），
	// 流水在「一天超过 100 条消费」时会低估（窗口只有 100 条）。谁更接近真实取谁。
	if hasBills && fromBills > spend {
		spend = fromBills
	}
	return spend, true
}

// spendFromBills 返回缓存的今日消费合计（未采样或已过期时 has=false）。
func (d AccountDay) spendFromBills() (float64, bool) {
	if d.BillsAt.IsZero() || time.Since(d.BillsAt) > billsFreshWindow {
		return 0, false
	}
	return Round2(d.SpentBills), true
}

// HasBalance 表示当天有真实余额采样。
func (d AccountDay) HasBalance() bool { return d.BalanceOpen > 0 }

// Net 是当天净增（收入 - 消耗）。
func (d AccountDay) Net() float64 { return Round2(d.Income - d.Credits) }

// billsFreshWindow 是「今日消费流水」缓存的保鲜期。
//
// 与余额刷新周期（默认 6 小时）对齐：超过它就认为这份合计过期，宁可回退到
// 余额差，也不拿半天前的数字冒充当前消耗。
const billsFreshWindow = 6 * time.Hour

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

// speedWindow 是每个 uid 保留的最近吞吐样本数。
//
// 取 10：单条样本会被上游抖动、模型切换和长短回复拉偏，取最近 10 条的中位数
// 既能抹平个别异常值，又能跟上一分钟级的账号快慢变化；窗口再大就会把换号/
// 换模型前的旧速率长时间留在面板上。
const speedWindow = 10

// SpeedStat 是某账号最近的流式生成速率（tok/s，中位数）。
type SpeedStat struct {
	TokPerSec float64 `json:"tok_per_sec"`
	Samples   int     `json:"samples"`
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
	// fpSeen 记「某天某账号某 body 指纹」最后一次出现时刻，用于把重发折叠出来。
	fpSeen map[string]time.Time
	// speed 按 uid 保留最近 speedWindow 个流式生成速率样本（tok/s）。
	// 仅内存：重启即空，不进入 flushFile，避免把瞬时性能数据当成历史账目。
	speed map[string][]float64
}

// 重发窗口：客户端重试通常在几秒内，超过这个时长就是用户自己又发了一遍。
const repeatWindow = 10 * time.Minute

const (
	maxRecent = 200
	maxDays   = 62
)

// New 建记录器；path 为空 = 不落盘（测试/裸用）。
func New(path string) *Recorder {
	r := &Recorder{
		path: path, accounts: map[string]*AccountStat{}, days: map[string]*DayBucket{},
		accDays: map[string]map[string]*AccountDay{},
		speed:   map[string][]float64{},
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
		// 取较新的一条：回放/补录的旧事件可能晚到，不能把「最近调用」往回拨。
		if ev.Time.After(ad.LastAt) {
			ad.LastAt = ev.Time
		}
		if ev.Status >= 400 || ev.ErrorKind != "" {
			ad.Failures++
		}
		// 同一条消息的重发只算一次「调用」：客户端失败重试会把同 body 打 N 遍。
		if ev.FP == "" {
			ad.UniqueRequests++
		} else {
			key := day + "\x00" + ev.UID + "\x00" + ev.FP
			if r.fpSeen == nil {
				r.fpSeen = map[string]time.Time{}
			}
			if last, ok := r.fpSeen[key]; ok && ev.Time.Sub(last) <= repeatWindow {
				ad.Repeats++
			} else {
				ad.UniqueRequests++
			}
			r.fpSeen[key] = ev.Time
			// 指纹表只服务 10 分钟窗口，攒到一定规模就顺手清一次过期项，
			// 否则长跑进程会把它养成第二张全量索引。
			if len(r.fpSeen) > 8192 {
				cutoff := ev.Time.Add(-repeatWindow)
				for k, t := range r.fpSeen {
					if t.Before(cutoff) {
						delete(r.fpSeen, k)
					}
				}
			}
		}
	}
	r.noteSpeedLocked(ev)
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

// noteSpeedLocked 把一次成功的流式生成速率记入对应 uid 的滑动窗口；调用方已持 r.mu 写锁。
//
// 分母是「生成耗时」= DurationMS − TTFBMS：2026-12-21 修掉 peekReader 抽干上游流的
// 缺陷后，上游恢复增量推送，TTFBMS 只是首帧延迟（数百毫秒），不再等于整段生成时间；
// 用它当分母会把速率算成几百 tok/s。DurationMS 含选号等待与重试，全用它又会把速率
// 算低，两者相减才是「模型真正在吐 token」的那段。DurationMS 缺失时退回 TTFBMS（兼容旧事件）。
// 生图（images）与非流式（TTFBMS==0）不具备该口径，不入样。
//
// 真实链路里失败请求走不到 Record：serveStream 失败直接 return，不调 recordUsage；
// recordUsage 固定写 Status 200 且不设 ErrorKind。所以下面状态/错误两项是防御性的，
// 只为兜住将来别的调用方把失败 Event 送进来，别当成当前会有失败事件流经此处。
func (r *Recorder) noteSpeedLocked(ev Event) {
	if r.speed == nil {
		r.speed = map[string][]float64{}
	}
	if ev.UID == "" || ev.Status < 200 || ev.Status >= 400 || ev.ErrorKind != "" || ev.Completion <= 0 || ev.TTFBMS <= 0 {
		return
	}
	if ev.Protocol != "chat" && ev.Protocol != "messages" && ev.Protocol != "responses" {
		return
	}
	genMS := ev.DurationMS - ev.TTFBMS
	if genMS <= 0 {
		genMS = ev.TTFBMS
	}
	tokPerSec := float64(ev.Completion) * 1000 / float64(genMS)
	samples := append(r.speed[ev.UID], tokPerSec)
	if len(samples) > speedWindow {
		samples = append([]float64(nil), samples[len(samples)-speedWindow:]...)
	}
	r.speed[ev.UID] = samples
}

// SpeedByUID 返回各 uid 的速率中位数（tok/s，保留 1 位小数）；无样本的 uid 不出现在 map 中。
func (r *Recorder) SpeedByUID() map[string]SpeedStat {
	out := map[string]SpeedStat{}
	if r == nil {
		return out
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for uid, samples := range r.speed {
		n := len(samples)
		if n == 0 {
			continue
		}
		sorted := append([]float64(nil), samples...)
		sort.Float64s(sorted)
		var med float64
		if n%2 == 1 {
			med = sorted[n/2]
		} else {
			med = (sorted[n/2-1] + sorted[n/2]) / 2
		}
		out[uid] = SpeedStat{TokPerSec: math.Round(med*10) / 10, Samples: n}
	}
	return out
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

// NoteBalance 记一次真实余额采样（余额刷新、签到回包都算）。
//
// 当天第一次采样定「开盘余额」，之后每次覆盖「最新余额」；同一天重复采样不累加，
// 因为余额是**存量**不是流量——累加等于把同一天的余额数了一遍又一遍。
func (r *Recorder) NoteBalance(uid, account string, balance float64, at time.Time) {
	if r == nil || uid == "" || balance < 0 {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	day := dayKey(at)
	r.mu.Lock()
	defer r.mu.Unlock()
	ad := r.accountDayLocked(day, uid, account)
	// BalanceOpenAt 为零说明这条记录来自「还没记开盘时刻」的旧版本：
	// 开盘值本身就不可信（可能是半天前采的），必须按新开盘重来，
	// 否则会算出 spent=0 却让用户以为今天没花积分。
	if ad.BalanceOpen == 0 || ad.BalanceOpenAt.IsZero() {
		ad.BalanceOpen = balance
		ad.BalanceOpenAt = at
		// 同一时刻把已到账的收入记成基线：这一天的收入若在开盘前就领过，
		// 它已经体现在开盘余额里，不能再算进开盘之后的消耗。
		ad.IncomeAtOpen = ad.Income
	}
	ad.BalanceAt = balance
	ad.BalanceTime = at
	r.dirty = true
}

// NoteBillsSpent 记一次「上游今日消费流水合计」的采样。
//
// 与 NoteBalance 分开存：余额是存量、流水是流量，两者的误差方向不同（余额差会
// 因采样时刻错位而低估，流水会因 100 条窗口打满而低估），面板需要同时拿到才能
// 取大，见 SpendReal。
func (r *Recorder) NoteBillsSpent(uid, account string, spent float64, at time.Time) {
	if r == nil || uid == "" || spent < 0 {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	day := dayKey(at)
	r.mu.Lock()
	defer r.mu.Unlock()
	ad := r.accountDayLocked(day, uid, account)
	ad.SpentBills = spent
	ad.BillsAt = at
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
	r.fpSeen = nil
	r.speed = map[string][]float64{}
	r.dirty = true
	r.mu.Unlock()
	_ = r.Flush()
}

// flushFile 是落盘结构。
type flushFile struct {
	SavedAt  time.Time                         `json:"saved_at"`
	Lifetime AccountStat                       `json:"lifetime"`
	Accounts map[string]*AccountStat           `json:"accounts"`
	Days     map[string]*DayBucket             `json:"days"`
	AccDays  map[string]map[string]*AccountDay `json:"account_days"`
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
	// 迁移：unique_requests/repeats 是后加的字段。旧记录里两者都是 0，
	// 而历史请求无法折叠（归档不含正文，没有指纹可比），必须把它们计成
	// 「独立调用」——否则面板会从「323 次」突然变成「1 次」，看起来像
	// 历史数据丢了。判据是「已折叠数少于原始请求数」时把差额补进 unique，
	// 补完恒有 unique+repeats == requests，因此可重复执行不会累加。
	for _, byUID := range r.accDays {
		for _, d := range byUID {
			if d == nil {
				continue
			}
			if missing := d.Requests - d.UniqueRequests - d.Repeats; missing > 0 {
				d.UniqueRequests += missing
			}
			// 迁移：income_at_open 也是后加的字段。旧记录里它是 0，直接算
			// 「开盘后收入 = Income」会把当天所有到账都当成开盘后新增，配合
			// 余额差就凭空多出一笔消耗。存量数据已经无法区分到账与开盘的先后，
			// 只能保守地全部当作开盘前（消耗算少，不会虚高）；写回后不为 0，
			// 因此这条迁移只对升级当天的旧记录生效一次。
			// 必须同时满足「没有开盘时刻」：新记录一定有 BalanceOpenAt，此时
			// IncomeAtOpen=0 是真实值（开盘时确实还没到账），不能拉平成当前收入。
			// 2026-12-13 踩过：重启后这条把 IncomeAtOpen 从 0 改成 300，导致
			// 收入差恒 0、余额差为涨，消耗被钳成 0。
			if d.IncomeAtOpen == 0 && d.Income > 0 && d.HasBalance() && d.BalanceOpenAt.IsZero() {
				d.IncomeAtOpen = d.Income
			}
			// 修复 2026-12-23 前「先定基线、后记入账」写坏的记录：首次刷新时
			// 入账已包含在开盘余额里，却没进 IncomeAtOpen，SpendReal 便把它当成消耗。
			// 只认证据齐全的：余额自开盘未变、且上游流水确实采样为 0；余额下降但
			// 被入账抵消成持平的记录（流水非 0）不能改，否则会吞掉真实消耗。
			if d.IncomeAtOpen == 0 && d.Income > 0 && d.HasBalance() &&
				!d.BillsAt.IsZero() && d.SpentBills == 0 &&
				d.BalanceAt == d.BalanceOpen {
				d.IncomeAtOpen = d.Income
				r.dirty = true
			}
		}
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
