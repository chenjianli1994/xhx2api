package panel

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/upstream"
)

// accountRefreshToken 手动续期单个账号的凭证，不等临期窗口：
//   - 账号密码登录的账号：用本机保存的账号密码重新登录一次换新票（密码登录签发的
//     IAM 票另外没有可用的独立 refresh_token，这是唯一能续期的路）；
//   - 其余账号：用独立 refresh_token 向上游换一次票，写内存与落盘由
//     upstream.Client.refresh 完成。
//
// 只有带独立 refresh_token（与 access_token 不同）的账号能真正换出新票（上游可能
// 同时轮换 refresh_token）。2026-12-21 真机复核：浏览器授权 login_with_authorization_code
// 换票返回的 refresh_token 与 access_token 是同一串，/refresh 原样退回，也不能续期。
// 同串占位串不是续期凭证，upstream.refresh 会以 ErrClient 拒绝并返回 400。
//
// 为什么不走 RefreshTokenIfNeeded：那条路径只在临期窗口（RefreshSkew）内才真的
// 续期，而这个按钮的语义就是「有续期凭证就现在换一张」。
func (p *Panel) accountRefreshToken(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "账号不存在")
		return
	}
	snap := a.Snapshot()
	if snap.Password != "" {
		if snap.Phone == "" {
			writeErr(w, http.StatusBadRequest, "该账号保存了密码但缺少手机号，无法重新登录；请到「添加账号 → 账号密码」重新登录一次")
			return
		}
		p.accountReloginWithPassword(w, r, a, snap)
		return
	}
	// 不可续期的号（refresh_token 为空，或与 access_token 相同）
	// 直接 400 告知真实原因，不打上游。
	// 判据与调度保活（CanRefresh）和有效期列的提示同源。
	if !a.CanRefresh() {
		if snap.SessionCapped {
			writeErr(w, http.StatusBadRequest, "该账号会话已到顶（残票），续期签不出新票；请重新登录或从官方客户端同步该账号")
			return
		}
		writeErr(w, http.StatusBadRequest, "该账号没有 refresh_token，或 refresh_token 与 access_token 相同（不是独立续期凭证），无法续期；当前没有可用的自动续期方式，到期需重新登录")
		return
	}
	// 会话已到顶时再续也只会换回一两分钟的残票，还白打一次上游；直接给出唯一
	// 出路（重新登录 / 从官方客户端同步）。判据与池内「有效期」列的残票口径同源。
	if snap.SessionCapped {
		writeErr(w, http.StatusBadRequest, "该账号会话已到顶（残票），续期签不出新票；请重新登录或从官方客户端同步该账号")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := p.cfg.Upstream.RefreshToken(ctx, a); err != nil {
		status := http.StatusBadGateway
		msg := err.Error()
		var ue *upstream.Error
		if errors.As(err, &ue) {
			// 上游错误体里真正的用户可读文案在 Msg（Error() 还会带 upstream xx (http N): 前缀）。
			if ue.Msg != "" {
				msg = ue.Msg
			}
			// ErrClient（例如该账号没有 refresh_token）是请求本身不成立，不是上游故障。
			// 其余一律 502，尤其不能把上游的 401 透成 401——面板前端把 401 当「面板密钥失效」弹登录框。
			if ue.Kind == upstream.ErrClient {
				status = http.StatusBadRequest
			}
		}
		writeErr(w, status, msg)
		return
	}
	// 手动续期成功说明登录态已新鲜：清掉「连续失效」计数，口径同 accountTest 探测成功。
	// 不禁用/冷却的处置留给池自己——冷却是选号策略，不归这个按钮管。
	p.cfg.Pool.Update(uid, func(st *pool.State) {
		st.SessionDead = 0
	})
	snap = a.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"uid":            uid,
		"expires_at":     snap.ExpiresAt,
		"refreshed_at":   snap.RefreshedAt,
		"session_capped": snap.SessionCapped,
		"method":         "refresh",
	})
}

// accountReloginWithPassword 用账号密码登录保存的凭据重新登录一次：IAM 票
// 没有独立 refresh_token，到期/残票后唯一能续期的就是重新登录。成功后按
// 「凭证更新」处理：更新票与有效期、刷新续期时刻、落盘，并清掉连续失效计数。
// 密码本身只出现在上游请求体里，不进日志/响应。
func (p *Panel) accountReloginWithPassword(w http.ResponseWriter, r *http.Request, a *auth.Auth, snap auth.Data) {
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	fresh, err := p.cfg.Upstream.LoginWithPassword(ctx, snap.NationCode, snap.Phone, snap.Password)
	if err != nil {
		msg := "用已保存的账号密码重新登录失败：" + err.Error()
		if errors.Is(err, upstream.ErrPasswordRejected) {
			msg = "用已保存的账号密码重新登录失败（密码可能已更改，请到「添加账号 → 账号密码」重新登录以更新保存的密码）：" + err.Error()
		}
		writeErr(w, smsStatus(err), msg)
		return
	}
	if fresh.UID != a.UID {
		// 同一手机号登录出了别的账号，宁可失败也不能拿新票覆盖旧号。
		writeErr(w, http.StatusBadGateway, "上游返回的账号 uid 与当前账号不一致，未更新凭证")
		return
	}
	gotRefresh := fresh.RefreshToken
	mergeExisting(fresh, a)
	if gotRefresh == "" {
		// 旧 refresh_token 不属于这次登录（可能已随旧会话失效）；不继承，
		// 否则面板会继续显示可续期，调度也会拿旧票去刷新。
		fresh.RefreshToken = ""
	}
	fresh.SetRefreshedAt(time.Now())
	a.Apply(func(d *auth.Data) {
		*d = fresh.Data
	})
	if err := a.Save(p.cfg.AuthDir); err != nil {
		writeErr(w, http.StatusInternalServerError, "已重新登录换到新票，但凭证落盘失败："+err.Error())
		return
	}
	p.cfg.Pool.Update(a.UID, func(st *pool.State) {
		st.SessionDead = 0
	})
	after := a.Snapshot()
	if p.cfg.Logs != nil {
		p.cfg.Logs.Add("账号密码续期成功：" + after.Nickname + "（" + a.UID + "）")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"uid":            a.UID,
		"expires_at":     after.ExpiresAt,
		"refreshed_at":   after.RefreshedAt,
		"session_capped": after.SessionCapped,
		"method":         "password",
	})
}
