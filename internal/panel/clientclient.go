// clientclient.go 是面板上的「登录到客户端」动作：
//
//	POST /panel/api/accounts/{uid}/login-client  → 切号（写 auth.json + 重启）
//
// 每日积分的「领取」不再单独给按钮：签到（schedule.checkin_via_client）已经
// 用 CDP 驱动客户端点「领取积分」，一个动作就够了（2026-12-09 按用户要求合并）。
// 具体机制见 internal/clientclaim。
package panel

import (
	"net/http"

	"github.com/rsfree/xhx2api/internal/clientclaim"
)

// accountLoginClient 只切号，不带 CDP：适合「我想在客户端里用这个账号」。
func (p *Panel) accountLoginClient(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "账号不存在: "+uid)
		return
	}
	snap := a.Snapshot()
	payload, err := clientclaim.MarshalAuth(snap)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	path, err := clientclaim.ResolveAuthPath()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 顺序必须是「先关客户端 → 再写文件 → 再启动」：客户端退出时会把内存里的
	// 旧 token 回写 auth.json，先写就会被它覆盖成原账号（实测踩过）。
	exe, exeErr := clientclaim.ResolveExe(p.cfg.ClientPath)
	killed := 0
	if exeErr == nil {
		killed, _ = clientclaim.Stop(exe)
	}
	backup, err := clientclaim.WriteAuthFile(path, payload)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	out := map[string]any{
		"uid": uid, "auth_file": path, "backup": backup, "killed": killed,
	}
	if exeErr != nil {
		// 凭证已经写进去了：文件写成功但客户端没定位到，手动启动照样生效。
		out["client_path"] = ""
		out["restarted"] = false
		out["note"] = "凭证已写入，但没能定位客户端：" + exeErr.Error() + "；手动启动客户端即可生效"
		writeJSON(w, http.StatusOK, out)
		return
	}
	out["client_path"] = exe
	if serr := clientclaim.StartPlain(exe); serr != nil {
		out["restarted"] = false
		out["note"] = "凭证已写入，但启动客户端失败：" + serr.Error() + "；手动启动客户端即可生效"
	} else {
		out["restarted"] = true
		out["note"] = "登录态已切换并重启客户端（约 10 秒就绪）；客户端里点「领取积分」可直接领当日 300"
	}
	if p.cfg.Logs != nil {
		p.cfg.Logs.Add("推送凭证到客户端：" + uid)
	}
	writeJSON(w, http.StatusOK, out)
}
