package panel

import (
	"strings"
	"testing"
)

// 分组 UI 的静态契约：读 go:embed 资产，防止改模板/脚本时把入口或端点删掉。
// 真正的行为验证在 accountgroup_test.go（存储 + 整组开关）。
func TestAccountGroupUIAssets(t *testing.T) {
	html := readPanelAsset(t, "index.html")
	js := readPanelAsset(t, "app.js")
	css := readPanelAsset(t, "style.css")

	for _, want := range []string{
		`id="accGroupBar"`,
		`id="accGroupChips"`,
		`id="accGroupNew"`,
		`id="accGroupRename"`,
		`id="accGroupDel"`,
		`id="accBatchGroup"`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("index.html 缺少分组 UI 锚点 %s", want)
		}
	}
	for _, want := range []string{
		`function renderAccGroups(`,
		`function groupOf(`,
		`data-act="group"`,
		`"/panel/api/accounts/groups/toggle"`,
		`"/panel/api/accounts/groups/create"`,
		`"/panel/api/accounts/groups/rename"`,
		`"/panel/api/accounts/groups/delete"`,
		`data-group-pick`,
		`data-group-toggle`,
		`runBatch("group"`,
		`#accBatchGroup`,
		// 分组名显示在行里，必须进行签名，否则归属改了那一行不重绘。
		`groupOf(a),`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("app.js 缺少分组实现片段 %s", want)
		}
	}
	for _, want := range []string{".groupbar", ".grp-item", ".switch.mini", ".uid .grp", ".groupbar #accGroupChips"} {
		if !strings.Contains(css, want) {
			t.Fatalf("style.css 缺少分组样式 %s", want)
		}
	}
}
