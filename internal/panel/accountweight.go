// accountweight.go 账号权重与显示顺序的面板端点。
//
// 分工：
//   - 手写权重（weight_manual）与积分倍率（credit_mult）在 pool 里参与选号，
//     面板只做读写；
//   - 显示顺序只影响 overview 里的 accounts 数组顺序，绝不下发到池里
//     （池内 order 决定轮转起点，被展示偏好改动等于悄悄改了调度）。
package panel

import (
	"log"
	"net/http"
	"strconv"

	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/usage"
)

// accountView 是 overview 里的一行账号：池字段 + 今日聚合。
//
// 今日聚合不能塞进 pool.Entry：Entry 是**池**的状态（跨天、跨进程），
// 而「今天调了几次、赚/花了多少分」是 usage 的按天切片，混进 Entry 会让
// 池状态文件跟着用量一起膨胀，且清空用量后账号页还残留旧数字。
type accountView struct {
	pool.Entry
	TodayRequests int64   `json:"today_requests"`
	TodayCredits  float64 `json:"today_credits"`
	TodayNet      float64 `json:"today_net"`
	// TodaySpent 是今天**真实消耗**（恒为正值）；TodaySpentReal=false 表示还没有
	// 余额采样，前端要把它标成「估」并退回 TodayCredits。TodayIncome 是签到/礼包
	// 实际到账。TodayNet 是当天余额净增值（= TodayIncome - TodaySpent，有采样时
	// 直接取余额差）。
	TodaySpent     float64 `json:"today_spent"`
	TodaySpentReal bool    `json:"today_spent_real"`
	TodayIncome    float64 `json:"today_income"`
	// TodaySpentFrom 是余额开盘采样的时刻（HH:MM）。不是 00:00 时要告诉用户
	// 「这个消耗统计从几点起算」，否则会把半天前的消耗当成不存在。
	TodaySpentFrom string `json:"today_spent_from,omitempty"`
	// TodayUnique 是折叠重发后的「真正调用」次数，TodayRepeats 是被折叠掉的重发数。
	TodayUnique  int64 `json:"today_unique"`
	TodayRepeats int64 `json:"today_repeats"`
	// TodayLastAt 是当天最后一次调用的时刻（unix 秒，0 = 今天还没调过）。
	// 面板要显示「12 秒前 / 3 分钟前」，所以给时间戳而不是格式化字符串：
	// 相对时间由前端按当前时刻现算，页面放着不动也能自己走。
	TodayLastAt int64 `json:"today_last_at"`
	// SpeedTokPerSec / SpeedSamples 是账号最近的流式生成速率（tok/s 中位数与
	// 样本数）。数据来自 usage.Recorder 的纯内存采样环：重启即空，刻意不落盘，
	// 避免把瞬时性能当成历史账目。口径是「最近 10 次流式对话
	// completion÷上游生成耗时 的中位数」；生图与非流式调用不参与采样。
	SpeedTokPerSec float64 `json:"speed_tok_per_sec"`
	SpeedSamples   int     `json:"speed_samples"`
	// Phone 是完整手机号（明文）。用户明确要求不脱敏：昵称撞名时它是唯一
	// 一眼能分清是哪个号的信息。只随 overview 下发，不写日志、不入库。
	Phone string `json:"phone,omitempty"`
	// Note 是人工备注。为空时前端显示 uid（否则一行只剩手机号，老号没号就没标识）。
	Note string `json:"note,omitempty"`
	// HasPassword 表示账号保存了「账号密码登录」的可续期凭据（密码 + 手机号）：
	// 面板「续期凭证」会用它们重新登录换新票，页面据此解释按钮行为与有效期的
	// 可续期状态。只下发布尔值，密码本身永远不随接口下发。
	HasPassword bool `json:"has_password"`
	// Group 是账号所属分组（空串 = 未分组）。分组只影响面板展示与整组开关，
	// 不参与选号；存 panel DataDir 的 account-groups.json，不进凭证文件。
	Group string `json:"group,omitempty"`
}

// accountViews 把池条目按显示顺序排好并叠加今日用量。
func (p *Panel) accountViews(entries []pool.Entry) []accountView {
	today := map[string]usage.AccountDay{}
	var speed map[string]usage.SpeedStat
	if p.cfg.Usage != nil {
		today = p.cfg.Usage.TodayByUID()
		speed = p.cfg.Usage.SpeedByUID()
	}
	ordered := p.order.Apply(entries)
	out := make([]accountView, 0, len(ordered))
	for _, e := range ordered {
		v := accountView{Entry: e, Group: p.groups.Of(e.UID)}
		if d, ok := today[e.UID]; ok {
			v.TodayRequests = int64(d.Requests)
			v.TodayCredits = usage.Round2(d.Credits)
			v.TodayIncome = usage.Round2(d.Income)
			// 真实消耗 = 开盘后到账的收入 - 同时段余额净变化；无采样退回估算值。
			v.TodaySpent, v.TodaySpentReal = d.SpendReal()
			if v.TodaySpentReal && !d.BalanceOpenAt.IsZero() {
				v.TodaySpentFrom = d.BalanceOpenAt.Format("15:04")
			}
			// 净增值取余额差（有采样时最准）；无采样才用「收入 - 估算消耗」。
			v.TodayNet = d.NetChange()
			v.TodayUnique = d.UniqueRequests
			v.TodayRepeats = d.Repeats
			if !d.LastAt.IsZero() {
				v.TodayLastAt = d.LastAt.Unix()
			}
		}
		if st, ok := speed[e.UID]; ok {
			v.SpeedTokPerSec = st.TokPerSec
			v.SpeedSamples = st.Samples
		}
		if e.UID != "" {
			if a := p.cfg.Pool.AuthByUID(e.UID); a != nil {
				// 手机号与备注都随会话快照下发：面板不为它们单独请求一次。
				snap := a.Snapshot()
				v.Phone, v.Note = snap.Phone, snap.Note
				v.HasPassword = snap.Password != "" && snap.Phone != ""
			}
		}
		out = append(out, v)
	}
	return out
}

// creditSummary 是账号页顶部「今日消耗积分」卡的聚合口径。
//
// 只要有账号拿到了真实采样（余额差 / 上游今日消费流水），主数字就只合计这些
// 真实值；估算值按 token 假设单价算，实测可能偏一个数量级，不能混进真实合计。
// 覆盖账号数一并下发，避免把「只有 1 个号有采样」误读成全池全天只花了这么多。
// 一个真实采样都没有时才退回估算合计，并由 Real=false 让前端标成「估算」。
type creditSummary struct {
	Spent         float64 `json:"spent"`
	Real          bool    `json:"real"`
	RealAccounts  int     `json:"real_accounts"`
	TotalAccounts int     `json:"total_accounts"`
}

func summarizeCreditSpend(accounts []accountView) creditSummary {
	out := creditSummary{TotalAccounts: len(accounts)}
	var estimated float64
	for _, a := range accounts {
		if a.TodaySpentReal {
			out.RealAccounts++
			out.Spent += a.TodaySpent
			continue
		}
		estimated += a.TodayCredits
	}
	if out.RealAccounts > 0 {
		out.Real = true
		out.Spent = usage.Round2(out.Spent)
		return out
	}
	out.Spent = usage.Round2(estimated)
	return out
}

// accountWeight 设置手写权重。
func (p *Panel) accountWeight(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	var payload struct {
		Weight float64 `json:"weight"`
	}
	if err := decodeJSON(r, &payload); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// 非法值直接拒，不「顺手」改成 1：0 或负数多半是界面传错或人写错，
	// 静默当成「不干预」会让人以为设置生效了，权重却根本没变。
	if payload.Weight <= 0 || payload.Weight > pool.MaxManualWeight {
		writeErr(w, http.StatusBadRequest, "权重必须在 0.1 到 10 之间（1 = 不干预）")
		return
	}
	weight := pool.NormalizeWeight(payload.Weight)
	if !p.cfg.Pool.SetWeight(uid, weight) {
		writeErr(w, http.StatusNotFound, "账号不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "weight": weight})
}

// accountsWeights 返回每个账号的权重明细（手写 / 倍率 / 今日净增 / 最终权重）。
func (p *Panel) accountsWeights(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, p.cfg.Pool.List())
}

func (p *Panel) accountsDaily(w http.ResponseWriter, r *http.Request) {
	days := 14
	if v := r.URL.Query().Get("days"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 62 {
			days = n
		}
	}
	payload := map[string]any{"days": days}
	// 空结果也要给 []，不能给 null：前端按长度渲染「暂无数据」，
	// null 会让表格渲染分支直接抛错。
	daily := []usage.AccountDay{}
	if p.cfg.Usage != nil {
		daily = p.cfg.Usage.AccountDays(days)
	}
	payload["daily"] = daily
	writeJSON(w, http.StatusOK, payload)
}

// accountsOrder 读显示顺序。
func (p *Panel) accountsOrder(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"uids": p.order.List()})
}

// accountsOrderSet 整份覆盖显示顺序。
func (p *Panel) accountsOrderSet(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		UIDs []string `json:"uids"`
	}
	if err := decodeJSON(r, &payload); err != nil {
		writeErr(w, http.StatusBadRequest, "uids 必须是 uid 数组")
		return
	}
	clean, err := p.order.Set(payload.UIDs)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "保存显示顺序失败: "+err.Error())
		return
	}
	log.Printf("panel: 账号显示顺序已更新（%d 个 uid）", len(clean))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uids": clean})
}

// accountsOrderMove 把某个账号上移/下移一位。
func (p *Panel) accountsOrderMove(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		UID   string `json:"uid"`
		Delta int    `json:"delta"`
	}
	if err := decodeJSON(r, &payload); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if payload.UID == "" || (payload.Delta != 1 && payload.Delta != -1) {
		writeErr(w, http.StatusBadRequest, "uid 不能为空，delta 只能是 1 或 -1")
		return
	}
	entries := p.cfg.Pool.List()
	all := make([]string, 0, len(entries))
	for _, e := range entries {
		all = append(all, e.UID)
	}
	uids, err := p.order.Move(all, payload.UID, payload.Delta)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "保存显示顺序失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uids": uids})
}
