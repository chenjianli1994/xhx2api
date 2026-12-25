package panel

import (
	"strings"
	"testing"
)

// 积分页顶部四张到期卡片：结构、样式与取数口径都要钉住，否则改了列又没人发现。
func TestPointsExpiryCardsWired(t *testing.T) {
	html := readPanelAsset(t, "index.html")
	if !strings.Contains(html, `id="points-cards"`) {
		t.Fatal("index.html 缺少积分页到期卡片容器 #points-cards")
	}
	if !strings.Contains(html, `class="stat-strip"`) {
		t.Fatal("index.html 的 #points-cards 没有用 .stat-strip 布局")
	}

	css := readPanelAsset(t, "style.css")
	for _, want := range []string{".stat-strip", ".stat-card .v", ".stat-card.bad", ".stat-card.warn"} {
		if !strings.Contains(css, want) {
			t.Fatalf("style.css 缺少卡片样式 %q", want)
		}
	}

	js := readPanelAsset(t, "app.js")
	body := stripJSComments(jsFuncBody(t, js, "renderPointsCards"))
	for _, want := range []string{"expiring_1d", "expiring_3d", "expiring_7d", "remain", "points-cards"} {
		if !strings.Contains(body, want) {
			t.Fatalf("renderPointsCards 缺少 %q，卡片口径会与后端字段脱节", want)
		}
	}
	for _, label := range []string{"1 天内到期", "3 天内到期", "7 天内到期", "总积分"} {
		if !strings.Contains(body, label) {
			t.Fatalf("renderPointsCards 缺少卡片标签 %q", label)
		}
	}
}
