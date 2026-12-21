package panel

import (
	"strings"
	"testing"
)

// 操作列「续期凭证」按钮的前端静态契约：图标有定义、行模板在「登录客户端」之后
// 无条件推了 refresh 按钮（不可续期的号也显示，点击由后端 400 说明原因）、
// 点击分支打到 /panel/api/accounts/{uid}/refresh 并重拉 overview。
func TestAccountRowHasRefreshCredentialButton(t *testing.T) {
	js := readPanelAsset(t, "app.js")

	iconStart := strings.Index(js, "const ICON_PATHS = {")
	if iconStart < 0 {
		t.Fatal("app.js 里找不到 ICON_PATHS")
	}
	iconArea := js[iconStart:]
	if end := strings.Index(iconArea, "\n};"); end > 0 {
		iconArea = iconArea[:end]
	}
	if !strings.Contains(iconArea, "refresh:") {
		t.Fatal("ICON_PATHS 缺少 refresh 图标定义")
	}

	row := jsFuncBody(t, js, "accRowHtml")
	if !strings.Contains(row, `iconBtn("refresh", a.uid, "refresh", refreshTip)`) {
		t.Fatal("accRowHtml 没有推「续期凭证」按钮")
	}
	if !strings.Contains(row, "const refreshTip = a.has_password") ||
		!strings.Contains(row, "用本机保存的账号密码重新登录一次") {
		t.Fatal("accRowHtml 缺少账号密码续期的提示文案")
	}
	if !strings.Contains(row, "a.session_capped") || !strings.Contains(row, "a.has_refresh === false") {
		t.Fatal("accRowHtml 缺少按「会话到顶 / 无续期令牌」区分的提示文案")
	}
	// 图标对每一行都显示：以前 has_refresh === false 时不推按钮，用户看到的是
	// 「操作列里没有续期入口」。把条件去掉后这里钉死：push 是顶格的无条件调用。
	if !strings.Contains(row, "    actions.push(iconBtn(\"refresh\", a.uid, \"refresh\", refreshTip));") {
		t.Fatal("续期凭证按钮应无条件 push，不再挂在 has_refresh 判断下")
	}
	if strings.Contains(row, "if (a.has_refresh !== false) {\n      actions.push(iconBtn(\"refresh\"") {
		t.Fatal("续期凭证按钮不应再被 has_refresh 判断隐藏")
	}
	if !strings.Contains(row, "续期凭证：该账号不可续期") {
		t.Fatal("accRowHtml 缺少不可续期账号的点击说明")
	}
	loginAt := strings.Index(row, `iconBtn("login-client"`)
	refreshAt := strings.Index(row, `iconBtn("refresh"`)
	if loginAt < 0 || refreshAt < 0 || refreshAt < loginAt {
		t.Fatalf("续期凭证按钮应排在登录客户端之后: login=%d refresh=%d", loginAt, refreshAt)
	}

	if !strings.Contains(js, `act === "refresh"`) {
		t.Fatal("app.js 缺少 act === \"refresh\" 点击分支")
	}
	if !strings.Contains(js, "/panel/api/accounts/${encodeURIComponent(uid)}/refresh") {
		t.Fatal("点击分支没有打到 /panel/api/accounts/{uid}/refresh")
	}
	if !strings.Contains(js, "await loadOverview();") {
		t.Fatal("续期后缺少重拉 overview")
	}
	if !strings.Contains(js, `r.method === "password"`) {
		t.Fatal("续期成功提示未区分账号密码重新登录")
	}

	hint := readPanelAsset(t, "index.html")
	if !strings.Contains(hint, "续期凭证") {
		t.Fatal("index.html 的提示未说明循环箭头按钮的语义")
	}
}
