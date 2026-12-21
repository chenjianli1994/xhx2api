package panel

import (
	"strings"
	"testing"
)

// 账号密码登录的前端静态契约：登录弹窗里有「账号密码」页签、手机号/密码输入框与登录按钮，
// 脚本调用 /panel/api/login/password，并明确提示「密码保存在本机账号文件、供续期重登、不进日志」。
func TestPasswordLoginUIWiring(t *testing.T) {
	html := readPanelAsset(t, "index.html")
	js := readPanelAsset(t, "app.js")
	for _, want := range []string{
		`data-mode="password"`,
		`id="mode-password"`,
		`id="pwd-phone"`,
		`type="password" id="pwd-password"`,
		`id="btn-pwd-login"`,
		`id="pwd-status"`,
		`保存在本机`,
		`auths/`,
		`密码不进日志`,
		`续期凭证`,
		`refresh_token`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("index.html 缺密码登录片段 %q", want)
		}
	}
	// 密码框必须是 password 类型，不能是 text。
	if strings.Contains(html, `type="text" id="pwd-password"`) {
		t.Fatal("密码输入框不应是明文 text 类型")
	}
	if !strings.Contains(js, `$("#btn-pwd-login").addEventListener("click"`) {
		t.Fatal("app.js 里没有密码登录按钮的点击处理")
	}
	if !strings.Contains(js, `"/panel/api/login/password"`) {
		t.Fatal("app.js 没有调用 /panel/api/login/password")
	}
	// 登录成功后要清空密码框，不能把密码留在 DOM 里。
	if !strings.Contains(js, `$("#pwd-password").value = "";`) {
		t.Fatal("登录成功后应清空密码输入框")
	}
}
