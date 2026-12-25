package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/upstream"
)

// accountTest 用一次真实对话测单个账号 + 指定模型能不能正常调用。
//
// 为什么需要它：列表上的「空闲 / 冷却 / 已禁用」都来自本地状态或历史请求，
// 一个刚导入、从没发过请求的号即使已被吊销也显示正常；更要紧的是**凭证有效
// 不等于模型可用**——对话域被限流（429/200109）时 user_info 照样 200。
// 只有真的发一次 chat 才能回答「这个模型现在能不能用」。
//
// 结论见 upstream.Probe*：只有明确拒绝才写本地状态，超时/代理故障一律不动
// state，否则一次网络抖动会让列表把好号标成「会话失效」。
func (p *Panel) accountTest(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "账号不存在")
		return
	}
	if p.cfg.Upstream == nil {
		writeErr(w, http.StatusNotImplemented, "未配置上游")
		return
	}
	var body struct {
		Model string `json:"model"`
	}
	// 空 body 是合法的：旧前端与 curl 都可能直接 POST，此时用面板默认模型。
	if raw, _ := readAll(r, 8<<10); len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON")
			return
		}
	}
	model := strings.TrimSpace(body.Model)
	if model == "" {
		model = strings.TrimSpace(p.cfg.DefaultModel)
	}
	if model == "" {
		writeErr(w, http.StatusBadRequest, "没有可测的模型：请求里带 model 或配置 default_model")
		return
	}
	// 60s：一次 16 token 的对话正常 1–20s，思考型模型首字曾测到 17s，
	// 再叠代理抖动；再长用户只会以为按钮卡死（前端有独立 toast 提示）。
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	res := p.cfg.Upstream.ProbeModel(ctx, a, model)

	switch res.State {
	case upstream.ProbeOK:
		// 探测成功就把「登录态失效」连续计数清零：用户刚手动验证过，比任何历史计数都新。
		p.cfg.Pool.Update(uid, func(st *pool.State) {
			st.SessionDead = 0
		})
	case upstream.ProbeDead:
		// 记一次而不是直接禁用：禁用阈值（连续 3 次）由池的失败路径判，
		// 探测只提供证据。反过来在这里自己禁用，会让「点一下测试」变成能停号的开关。
		p.cfg.Pool.Update(uid, func(st *pool.State) {
			st.SessionDead++
			st.LastError = res.Message
		})
	}
	writeJSON(w, http.StatusOK, res)
}
