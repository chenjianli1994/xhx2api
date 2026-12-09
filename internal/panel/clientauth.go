// clientauth.go 把面板里的账号凭证「推送」到本机官方客户端。
//
// 机制来自 2026-12-09 的实测逆向（详见 docs/方案/账号与积分签到.md）：
// 客户端只在**启动时**读一次
//
//	~/.office-raccoon/agent/config/auth.json
//
// 键为 access_token / refresh_token / office_identity（键名来自 asar 里的
// AUTH_FILE_KEYS）。写完必须重启客户端才生效；客户端重启后会把文件改写成
// 自己的形态，且因为我们的票 iss 以 /iam 结尾，会被 isIamToken() 判成 IAM 票，
// 于是 refresh_token 被丢弃——注入后的客户端不会自动续期，票到期要重新推送。
//
// 为什么要备份：这个文件是客户端唯一的登录态载体，覆盖它就等于把客户端
// 当前登录挤掉。用户多半还想切回去，所以每次写入前原地留一份 .bak.<时间戳>。
package panel

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

// clientAuthFile 是客户端登录态文件的形态。
//
// 只写这三个键：客户端自己的 AUTH_FILE_KEYS 里还有 office_org_name /
// office_org_role，那是企业身份，个人号留空即可；多写反而可能让客户端
// 以企业身份解析而报错。
type clientAuthFile struct {
	AccessToken    string `json:"access_token"`
	RefreshToken   string `json:"refresh_token,omitempty"`
	OfficeIdentity string `json:"office_identity"`
}

// clientAuthDirCandidates 按优先级给出客户端登录态目录。
//
// 客户端默认 userData 是 ~/.office-raccoon（进程命令行里的 --user-data-dir）；
// 老版本/导入路径用的是 %APPDATA%\office-raccoon。两个都可能存在，取
// 「config 子目录已经存在」的那个，避免凭空造出一个客户端不会读的目录。
func clientAuthDirCandidates() []string {
	var dirs []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, ".office-raccoon", "agent", "config"))
	}
	if appData := os.Getenv("APPDATA"); appData != "" {
		dirs = append(dirs, filepath.Join(appData, "office-raccoon", "agent", "config"))
	}
	return dirs
}

// resolveClientAuthPath 选出真正要写的 auth.json 路径。
//
// 已存在 auth.json 的目录优先——那才是客户端当前在读的那份；都还没有时
// 落到第一个候选（用户可能在客户端从未登录过的机器上用）。
func resolveClientAuthPath() (string, error) {
	candidates := clientAuthDirCandidates()
	if len(candidates) == 0 {
		return "", errors.New("找不到用户目录，无法定位客户端登录态")
	}
	for _, dir := range candidates {
		if _, err := os.Stat(filepath.Join(dir, "auth.json")); err == nil {
			return filepath.Join(dir, "auth.json"), nil
		}
	}
	return filepath.Join(candidates[0], "auth.json"), nil
}

// marshalClientAuth 把账号数据转成客户端认的 JSON。
func marshalClientAuth(d auth.Data) ([]byte, error) {
	if d.AccessToken == "" {
		return nil, errors.New("该账号没有 access_token")
	}
	return json.Marshal(clientAuthFile{
		AccessToken:    d.AccessToken,
		RefreshToken:   d.RefreshToken,
		OfficeIdentity: "personal",
	})
}

// writeClientAuthFile 先备份再原子替换（写 .tmp → rename）。
//
// 备份失败就整件事失败：宁可这次推送不生效，也不能把客户端唯一登录态
// 覆盖掉且没有退路。
func writeClientAuthFile(path string, data []byte) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("创建配置目录失败: %w", err)
	}
	backup := ""
	if old, err := os.ReadFile(path); err == nil {
		backup = path + ".bak." + time.Now().Format("20060102150405")
		if werr := os.WriteFile(backup, old, 0o600); werr != nil {
			return "", fmt.Errorf("备份现有登录态失败: %w", werr)
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("读取现有登录态失败: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return "", fmt.Errorf("写入临时文件失败: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("替换登录态失败: %w", err)
	}
	return backup, nil
}

// accountLoginClient 把一个账号的凭证推给本机官方客户端并重启它。
//
// 语义上是「切号」：客户端单实例只能登一个号，所以这个操作必然挤掉
// 客户端当前的登录。原登录态会备份，用户可手动还原。
func (p *Panel) accountLoginClient(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	a := p.cfg.Pool.AuthByUID(uid)
	if a == nil {
		writeErr(w, http.StatusNotFound, "账号不存在: "+uid)
		return
	}
	snap := a.Snapshot()
	payload, err := marshalClientAuth(snap)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	path, err := resolveClientAuthPath()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 顺序必须是「先关客户端 → 再写文件 → 再启动」：客户端退出时会把内存里
	// 的旧 token 回写 auth.json，先写就会被它覆盖成原账号（实测踩过）。
	exe, exeErr := clientExePath(p.cfg.ClientPath)
	killed := 0
	if exeErr == nil {
		killed, _ = stopClientProcess(exe)
	}
	backup, err := writeClientAuthFile(path, payload)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	out := map[string]any{
		"uid": uid, "auth_file": path, "backup": backup, "killed": killed,
	}
	if exeErr != nil {
		// 凭证已经写进去了：告诉用户文件写成功但客户端没定位到，
		// 手动启动客户端一样生效。这里不返回失败，否则用户以为白写了。
		out["client_path"] = ""
		out["restarted"] = false
		out["note"] = "凭证已写入，但没能定位客户端：" + exeErr.Error() + "；手动启动客户端即可生效"
		writeJSON(w, http.StatusOK, out)
		return
	}
	out["client_path"] = exe
	if serr := startClientProcess(exe); serr != nil {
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
