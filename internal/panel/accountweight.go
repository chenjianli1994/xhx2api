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

	"github.com/rsfree/xhx2api/internal/creditweight"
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
}

// accountViews 把池条目按显示顺序排好并叠加今日用量。
func (p *Panel) accountViews(entries []pool.Entry) []accountView {
	today := map[string]usage.AccountDay{}
	if p.cfg.Usage != nil {
		today = p.cfg.Usage.TodayByUID()
	}
	ordered := p.order.Apply(entries)
	out := make([]accountView, 0, len(ordered))
	for _, e := range ordered {
		v := accountView{Entry: e}
		if d, ok := today[e.UID]; ok {
			v.TodayRequests = int64(d.Requests)
			v.TodayCredits = usage.Round2(d.Credits)
			v.TodayNet = usage.Round2(d.Net())
		}
		out = append(out, v)
	}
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

// weightPlanGet 读权重计划。
func (p *Panel) weightPlanGet(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Credit == nil {
		writeJSON(w, http.StatusOK, creditweight.DefaultPlan())
		return
	}
	writeJSON(w, http.StatusOK, p.cfg.Credit.Plan())
}

// weightPlanSet 改权重计划（enabled / plus_from）。
func (p *Panel) weightPlanSet(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Credit == nil {
		writeErr(w, http.StatusNotImplemented, "权重计划未启用")
		return
	}
	var payload struct {
		Enabled  *bool    `json:"enabled"`
		PlusFrom *float64 `json:"plus_from"`
	}
	if err := decodeJSON(r, &payload); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	plan := p.cfg.Credit.Plan()
	if payload.Enabled != nil {
		plan.Enabled = *payload.Enabled
	}
	if payload.PlusFrom != nil {
		// 阈值越界直接拒。Normalize 的兜底是「回落 5 并关闭计划」——
		// 那是为读坏文件准备的，不是为接用户输入：把用户的输入静默改成
		// 「关掉功能」，现象会是「改了阈值，倍率全变 1」。
		if *payload.PlusFrom < 0 || *payload.PlusFrom > 1e6 {
			writeErr(w, http.StatusBadRequest, "阈值必须在 0 到 1000000 之间")
			return
		}
		plan.PlusFrom = *payload.PlusFrom
	}
	if err := p.cfg.Credit.SetPlan(plan); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存权重计划失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, p.cfg.Credit.Plan())
}

// accountsDaily 返回最近 N 天的每日积分与调用（默认 14 天）。
//
// 参数 days 走 query：面板上「近 7 天 / 近 30 天」只是换个数字，
// 不必为每个跨度开一个端点。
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
	if p.cfg.Credit != nil {
		payload["weights"] = p.cfg.Credit.Snapshot()
	}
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
