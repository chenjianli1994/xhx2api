// authfile.go 负责把账号凭证写成官方客户端认的登录态文件。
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
package clientclaim

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

// AuthFile 是客户端登录态文件的形态。
//
// 只写这三个键：客户端自己的 AUTH_FILE_KEYS 里还有 office_org_name /
// office_org_role，那是企业身份，个人号留空即可；多写反而可能让客户端
// 以企业身份解析而报错。
type AuthFile struct {
	AccessToken    string `json:"access_token"`
	RefreshToken   string `json:"refresh_token,omitempty"`
	OfficeIdentity string `json:"office_identity"`
}

// authDirCandidates 按优先级给出客户端登录态目录。
//
// 客户端默认 userData 是 ~/.office-raccoon（进程命令行里的 --user-data-dir）；
// 老版本/导入路径用的是 %APPDATA%\office-raccoon。两个都可能存在，取
// 「auth.json 已经存在」的那个，避免凭空造出一个客户端不会读的目录。
func authDirCandidates() []string {
	var dirs []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, ".office-raccoon", "agent", "config"))
	}
	if appData := os.Getenv("APPDATA"); appData != "" {
		dirs = append(dirs, filepath.Join(appData, "office-raccoon", "agent", "config"))
	}
	return dirs
}

// ResolveAuthPath 选出真正要写的 auth.json 路径。
//
// 已存在 auth.json 的目录优先——那才是客户端当前在读的那份；都还没有时
// 落到第一个候选（用户可能在客户端从未登录过的机器上用）。
func ResolveAuthPath() (string, error) {
	candidates := authDirCandidates()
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

// MarshalAuth 把账号数据转成客户端认的 JSON。
func MarshalAuth(d auth.Data) ([]byte, error) {
	if d.AccessToken == "" {
		return nil, errors.New("该账号没有 access_token")
	}
	return json.Marshal(AuthFile{
		AccessToken:    d.AccessToken,
		RefreshToken:   d.RefreshToken,
		OfficeIdentity: "personal",
	})
}

// WriteAuthFile 先备份再原子替换（写 .tmp → rename）。
//
// 备份失败就整件事失败：宁可这次不生效，也不能把客户端唯一登录态覆盖掉
// 且没有退路。
func WriteAuthFile(path string, data []byte) (string, error) {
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
