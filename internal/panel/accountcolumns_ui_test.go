package panel

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// 账号表 9 列改造的前端静态契约：读 go:embed 里的 index.html / app.js / style.css，
// 不读磁盘。断言只依赖稳定的文本锚点，容忍空白与换行差异。

func readPanelAsset(t *testing.T, name string) string {
	t.Helper()
	raw, err := panelFS.ReadFile(name)
	if err != nil {
		t.Fatalf("读取嵌入资产 %s: %v", name, err)
	}
	return string(raw)
}

// jsFuncBody 截出 app.js 里以两空格缩进的顶层函数体：从 `function name(` 到下一个
// 两空格缩进的 `}`。app.js 里函数内部的块缩进更深，不会命中这个结尾。
func jsFuncBody(t *testing.T, js, name string) string {
	t.Helper()
	sig := "function " + name + "("
	start := strings.Index(js, sig)
	if start < 0 {
		t.Fatalf("app.js 里找不到函数 %s", name)
	}
	rest := js[start:]
	end := strings.Index(rest, "\n  }")
	if end < 0 {
		t.Fatalf("函数 %s 没有找到结尾", name)
	}
	return rest[:end+len("\n  }")]
}

// stripJSComments 去掉 JS 行注释与块注释，字符串字面量内不动。
func stripJSComments(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSingle, inDouble, inBacktick := false, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inSingle || inDouble || inBacktick {
			b.WriteByte(c)
			if c == '\\' && i+1 < len(s) {
				i++
				b.WriteByte(s[i])
				continue
			}
			if inSingle && c == '\'' {
				inSingle = false
			} else if inDouble && c == '"' {
				inDouble = false
			} else if inBacktick && c == '`' {
				inBacktick = false
			}
			continue
		}
		switch {
		case c == '\'':
			inSingle = true
			b.WriteByte(c)
		case c == '"':
			inDouble = true
			b.WriteByte(c)
		case c == '`':
			inBacktick = true
			b.WriteByte(c)
		case c == '/' && i+1 < len(s) && s[i+1] == '/':
			for i < len(s) && s[i] != '\n' {
				i++
			}
			if i < len(s) {
				b.WriteByte('\n')
			}
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			i += 2
			for i+1 < len(s) && !(s[i] == '*' && s[i+1] == '/') {
				i++
			}
			i++
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

type labelHit struct {
	pos   int
	label string
}

func scanDataLabels(s string) []labelHit {
	const prefix = `data-label="`
	var out []labelHit
	for off := 0; off < len(s); {
		i := strings.Index(s[off:], prefix)
		if i < 0 {
			break
		}
		start := off + i + len(prefix)
		j := strings.IndexByte(s[start:], '"')
		if j < 0 {
			break
		}
		out = append(out, labelHit{pos: off + i, label: s[start : start+j]})
		off = start + j
	}
	return out
}

func TestAccountTableHeadersWithCheckboxAndOrdered(t *testing.T) {
	html := readPanelAsset(t, "index.html")
	want := []string{"账号", "参与调度", "状态", "权重", "速率(tok/s)", "积分余额", "本日调用", "Token 有效期", "操作"}

	tableStart := strings.Index(html, `<table class="grid" id="accounts-table"`)
	if tableStart < 0 {
		t.Fatal("index.html 里找不到 #accounts-table")
	}
	table := html[tableStart:]
	if end := strings.Index(table, "</table>"); end >= 0 {
		table = table[:end]
	}
	theadStart := strings.Index(table, "<thead>")
	if theadStart < 0 {
		t.Fatal("#accounts-table 里找不到 <thead>")
	}
	theadEndRel := strings.Index(table[theadStart:], "</thead>")
	if theadEndRel < 0 {
		t.Fatal("#accounts-table 的 <thead> 没有闭合")
	}
	// 只对账号表表头断言已删列文案，不把其他页面的说明/请求表文案误当成残留。
	accountHead := table[:theadStart+theadEndRel]
	thead := table[theadStart : theadStart+theadEndRel]
	// 跳过 <thead> 开标签本身：它同样以 `<th` 开头。
	if gt := strings.IndexByte(thead, '>'); gt >= 0 {
		thead = thead[gt+1:]
	}
	// 首列是批量操作复选框：给「参与调度」之前的 9 个数据列留出勾选位。
	chk := `<th class="chk-col"><input type="checkbox" id="accCheckAll"`
	trimmed := strings.TrimSpace(thead)
	if i := strings.Index(trimmed, "<th"); i >= 0 {
		trimmed = trimmed[i:]
	}
	if !strings.HasPrefix(trimmed, chk) {
		t.Fatalf("#accounts-table 首列表头应是批量复选框（含 #accCheckAll），实际：%s", trimmed)
	}
	if end := strings.Index(trimmed, "</th>"); end >= 0 {
		thead = trimmed[end+len("</th>"):]
	}

	var got []string
	for off := 0; off < len(thead); {
		i := strings.Index(thead[off:], "<th")
		if i < 0 {
			break
		}
		gt := strings.IndexByte(thead[off+i:], '>')
		if gt < 0 {
			break
		}
		bodyStart := off + i + gt + 1
		closeIdx := strings.Index(thead[bodyStart:], "</th>")
		if closeIdx < 0 {
			t.Fatal("<th> 没有闭合")
		}
		got = append(got, strings.TrimSpace(thead[bodyStart:bodyStart+closeIdx]))
		off = bodyStart + closeIdx + len("</th>")
	}
	if len(got) != len(want) {
		t.Fatalf("#accounts-table thead 应有 %d 个 <th>，实际 %d 个：%v", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 列表头应为 %q，实际 %q（全部：%v）", i+1, want[i], got[i], got)
		}
	}
	for _, banned := range []string{"在途", "成功率", "延迟", "今日积分"} {
		if strings.Contains(accountHead, banned) {
			t.Fatalf("#accounts-table 表头仍含已删除列的文案 %q", banned)
		}
	}
}

func TestAccountRowLabelsMatchHeaders(t *testing.T) {
	js := readPanelAsset(t, "app.js")
	rowBody := jsFuncBody(t, js, "accRowHtml")
	schedBody := jsFuncBody(t, js, "renderSchedCell")

	want := []string{"账号", "参与调度", "状态", "权重", "速率", "积分余额", "本日调用", "Token 有效期", "操作"}

	insertAt := strings.Index(rowBody, "renderSchedCell(a)")
	if insertAt < 0 {
		t.Fatal("accRowHtml 里没有调用 renderSchedCell(a)")
	}
	var items []labelHit
	items = append(items, scanDataLabels(rowBody)...)
	for _, h := range scanDataLabels(schedBody) {
		h.pos = insertAt
		items = append(items, h)
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].pos < items[j].pos })

	if len(items) != len(want) {
		var labels []string
		for _, it := range items {
			labels = append(labels, it.label)
		}
		t.Fatalf("行模板 data-label 应有 %d 个，实际 %d 个：%v", len(want), len(items), labels)
	}
	for i := range want {
		if items[i].label != want[i] {
			t.Fatalf("第 %d 个 data-label 应为 %q，实际 %q", i+1, want[i], items[i].label)
		}
	}
	for _, banned := range []string{`data-label="在途"`, `data-label="今日积分"`, `data-label="成功率"`, `data-label="延迟"`} {
		if strings.Contains(js, banned) {
			t.Fatalf("app.js 仍含已删除列的 %s", banned)
		}
	}
}

func TestEmptyStateColspanMatchesColumns(t *testing.T) {
	js := stripJSComments(readPanelAsset(t, "app.js"))
	html := readPanelAsset(t, "index.html")
	if n := strings.Count(js, `colspan="10"`); n < 2 {
		t.Fatalf("账号表空态应有至少 2 处 colspan=\"10\"，实际 %d 处", n)
	}
	for _, marker := range []string{"账号池是空的", "没有匹配的账号"} {
		row := jsRowContaining(js, marker)
		if row == "" {
			t.Fatalf("app.js 里找不到含 %q 的空态行", marker)
		}
		if !strings.Contains(row, `colspan="10"`) {
			t.Fatalf("账号表空态 %q 应使用 colspan=\"10\"（复选框列 + 9 数据列），实际行：%s", marker, row)
		}
	}

	// 请求明细新增「积分」列后是 11 列，空态必须跨满 11 列；表头列数一起钉住，
	// 否则新增/删列时又会像 2026-12-15 那样出现「多/少一列」的错位。
	requestCols := countTableHeadColumns(t, html, "requests-table")
	if requestCols != 11 {
		t.Fatalf("请求明细表应有 11 列，实际 %d 列", requestCols)
	}
	reqRow := jsRowContaining(js, "还没有请求记录")
	if reqRow == "" {
		t.Fatal("app.js 里找不到请求明细表的空态行")
	}
	if got := rowColSpan(t, reqRow); got != requestCols {
		t.Fatalf("请求明细表空态跨列合计应为 %d，实际 %d：%s", requestCols, got, reqRow)
	}

	pointsCols := countTableHeadColumns(t, html, "points-table")
	if pointsCols != 10 {
		t.Fatalf("积分来源表应有 10 列，实际 %d 列", pointsCols)
	}
	failRow := jsRowContaining(js, "读取失败")
	if failRow == "" {
		t.Fatal("app.js 里找不到积分来源表的读取失败行")
	}
	if got := rowColSpan(t, failRow); got != pointsCols {
		t.Fatalf("积分来源表失败行跨列合计应为 %d（前置 td + colspan），实际 %d：%s", pointsCols, got, failRow)
	}
}

func TestRowSignatureCoversNewColumns(t *testing.T) {
	js := readPanelAsset(t, "app.js")
	body := stripJSComments(jsFuncBody(t, js, "accRowSig"))
	for _, want := range []string{"speed_samples", "fmtSpeed", "expirySig", "refreshed_at", "session_capped", "session_dead"} {
		if !strings.Contains(body, want) {
			t.Fatalf("accRowSig 函数体缺少 %q，新列变化不会触发行重绘", want)
		}
	}
	if strings.Contains(body, "86400000") {
		t.Fatal("accRowSig 仍保留旧的天粒度表达式 86400000；应统一由 expirySig 覆盖")
	}
}

func TestFmtSpeedAndExpiryContracts(t *testing.T) {
	js := readPanelAsset(t, "app.js")

	speed := stripJSComments(jsFuncBody(t, js, "fmtSpeed"))
	// 阈值必须按本网关实测分布（非增量 SSE，中位数约 10 tok/s），
	// 参考项目给真增量模型定的 120/60 搬过来会让这一列永远红。
	for _, want := range []string{"samples < 3", "tok/s"} {
		if !strings.Contains(speed, want) {
			t.Fatalf("fmtSpeed 函数体缺少契约片段 %q", want)
		}
	}
	// 完整断言三元表达式：仅检查 ">= 25"/">= 10" 会把 "" 与 "warn" 对调后仍然放绿。
	speedCompact := strings.Join(strings.Fields(speed), "")
	const speedClsExpr = `rate>=25?"":rate>=10?"warn":"bad"`
	if !strings.Contains(speedCompact, speedClsExpr) {
		t.Fatalf("fmtSpeed 颜色分档应完整表达为 %q（允许空白差异），实际函数体：%s", speedClsExpr, speed)
	}

	expiry := stripJSComments(jsFuncBody(t, js, "fmtExpiry"))
	for _, want := range []string{"EXPIRY_FULL_DAYS", "toFixed(1)", "会话到顶", "session_capped"} {
		if !strings.Contains(expiry, want) {
			t.Fatalf("fmtExpiry 函数体缺少契约片段 %q", want)
		}
	}
}

func TestSchedCellMovedOutOfActions(t *testing.T) {
	js := readPanelAsset(t, "app.js")
	sched := jsFuncBody(t, js, "renderSchedCell")
	if !strings.Contains(sched, `data-act="toggle-sched"`) {
		t.Fatal("renderSchedCell 内没有 data-act=\"toggle-sched\" 的调度开关")
	}
	// 只在调度单元格模板中断言次数：事件处理分支也会出现该名字，不能依赖全文件计数。
	if n := strings.Count(sched, "toggle-sched"); n != 1 {
		t.Fatalf("renderSchedCell 函数体内 toggle-sched 应恰好出现 1 次，实际 %d 次", n)
	}
	row := stripJSComments(jsFuncBody(t, js, "accRowHtml"))
	if strings.Contains(row, "toggle-sched") {
		t.Fatal("accRowHtml 的操作列 actions 仍包含 toggle-sched；调度开关应只在「参与调度」列")
	}
}

func TestWeightAdjustMovedIntoActions(t *testing.T) {
	js := readPanelAsset(t, "app.js")
	row := stripJSComments(jsFuncBody(t, js, "accRowHtml"))

	start := strings.Index(row, "const weightCell")
	if start < 0 {
		t.Fatal("accRowHtml 里找不到 weightCell")
	}
	end := strings.Index(row[start:], ";")
	if end < 0 {
		t.Fatal("weightCell 声明没有结束分号")
	}
	cell := row[start : start+end]
	if strings.Contains(cell, "iconBtn") {
		t.Fatal("权重列不应再放手动调整权重按钮")
	}
	if strings.Contains(cell, "×") || strings.Contains(cell, "weight_manual") {
		t.Fatal("权重列只显示最终权重，不应再显示 ×手写权重")
	}
	if n := strings.Count(row, `iconBtn("weight"`); n != 1 {
		t.Fatalf("accRowHtml 应把权重按钮恰好放进操作列一次，实际出现 %d 次", n)
	}
	if !strings.Contains(row, `actions.push(iconBtn("weight"`) {
		t.Fatal("手动调整权重按钮不在操作列 actions 里")
	}
}

func TestLogSwitchClassScoped(t *testing.T) {
	html := readPanelAsset(t, "index.html")
	css := readPanelAsset(t, "style.css")

	if !strings.Contains(html, `class="log-switch"`) {
		t.Fatal("index.html 日志页开关未改为 class=\"log-switch\"")
	}
	if strings.Contains(html, `class="switch"`) {
		t.Fatal("index.html 仍含 class=\"switch\"；该名字已归账号表调度开关专用")
	}
	flat := flattenCSS(css)
	if strings.Count(flat, ".switch{") != 1 {
		t.Fatalf("style.css 应恰好保留 1 条账号表 .switch 规则，实际 %d 条", strings.Count(flat, ".switch{"))
	}
	block := cssBlock(flat, ".log-switch")
	if block == "" {
		t.Fatal("style.css 缺少 .log-switch 规则")
	}
	for _, want := range []string{"font-size:12px", "color:var(--ink-2)", "display:inline-flex", "align-items:center", "gap:6px", "white-space:nowrap"} {
		if !strings.Contains(block, want) {
			t.Fatalf(".log-switch 规则丢失了原 .switch 属性 %q（实际：%s）", want, block)
		}
	}
}

func TestMobileLabelWidthAndExpCell(t *testing.T) {
	css := readPanelAsset(t, "style.css")
	flat := flattenCSS(css)

	if !strings.Contains(flat, "width:86px") {
		t.Fatal("手机端 td::before 的 label 宽度未改为 86px")
	}
	if strings.Contains(flat, "width:62px") {
		t.Fatal("手机端仍残留旧 label 宽度 62px")
	}
	if !strings.Contains(flat, "white-space:normal") {
		t.Fatal("手机端 label 未允许折行（white-space:normal）")
	}
	for _, pattern := range []string{
		`\.exp-cell\s+\.bar\s*\{`,
		`\.exp-cell\s+\.bar\s*>\s*i\s*\{`,
		`\.acc-cards\s+\.exp-cell\s*\{`,
		`\.acc-cards\s+\.exp-cell\s+\.bar\s*\{`,
	} {
		if !regexp.MustCompile(pattern).MatchString(flat) {
			t.Fatalf("style.css 缺少匹配 %s 的规则", pattern)
		}
	}
}

func TestExpCellAndSchedCellStyles(t *testing.T) {
	css := readPanelAsset(t, "style.css")
	flat := flattenCSS(css)

	if !strings.Contains(flat, ".cred-cell{min-width:110px;}") {
		t.Fatal("积分余额列宽度应加宽到 110px")
	}
	if !strings.Contains(flat, ".exp-cell{min-width:104px;}") {
		t.Fatal(".exp-cell 应设 min-width:104px")
	}
	if !strings.Contains(flat, ".sched-cell{width:1%;white-space:nowrap;text-align:center;}") {
		t.Fatal(".sched-cell 应设 width:1%、white-space:nowrap、text-align:center")
	}
	iBlock := cssBlock(flat, ".exp-cell .bar > i")
	if iBlock == "" || !strings.Contains(iBlock, "background:var(--ok)") {
		t.Fatalf("Token 有效期进度条默认色应为 var(--ok)，实际：%s", iBlock)
	}
	for _, want := range []string{".exp-cell .bar > i.warn{background:var(--warn);}", ".exp-cell .bar > i.bad{background:var(--bad);}"} {
		if !strings.Contains(flat, want) {
			t.Fatalf("style.css 缺少 %q", want)
		}
	}
}

func TestAccountTableStatusColorAndMobileExpCell(t *testing.T) {
	css := readPanelAsset(t, "style.css")
	flat := flattenCSS(css)
	for _, tc := range []struct{ selector, decl string }{
		{"#accounts-table .ok", "color:var(--ok);"},
		{"#accounts-table .warn", "color:var(--warn);"},
		{"#accounts-table .bad", "color:var(--bad);"},
	} {
		block := cssBlock(flat, tc.selector)
		if block == "" || !strings.Contains(block, tc.decl) {
			t.Fatalf("style.css 缺少账号表状态色规则 %s { %s }，实际：%s", tc.selector, tc.decl, block)
		}
	}

	media := cssGroupBody(css, "@media (max-width: 760px)")
	if media == "" {
		t.Fatal("style.css 缺少 @media (max-width: 760px) 手机端规则块")
	}
	mediaFlat := flattenCSS(media)
	exp := cssBlock(mediaFlat, ".acc-cards .exp-cell")
	if exp == "" || !strings.Contains(exp, "min-width:0") || !strings.Contains(exp, "flex-wrap:wrap") {
		t.Fatalf("手机端 .acc-cards .exp-cell 应保留 min-width:0 并允许 flex-wrap:wrap，实际：%s", exp)
	}
	bar := cssBlock(mediaFlat, ".acc-cards .exp-cell .bar")
	if bar == "" {
		t.Fatal("手机端 @media 内缺少 .acc-cards .exp-cell .bar 规则")
	}
	for _, want := range []string{"flex:1 1 100%", "max-width:none", "margin-top:6px"} {
		if !strings.Contains(bar, want) {
			t.Fatalf("手机端 .acc-cards .exp-cell .bar 缺少 %q，实际：%s", want, bar)
		}
	}
	uid := cssBlock(mediaFlat, ".acc-cards .exp-cell .uid")
	if uid == "" || !strings.Contains(uid, "min-width:0") || !strings.Contains(uid, "overflow:hidden") || !strings.Contains(uid, "text-overflow:ellipsis") {
		t.Fatalf("手机端 .acc-cards .exp-cell .uid 应允许收缩并省略，实际：%s", uid)
	}

	// 积分余额在卡片里是四块内容（数字 / 进度条 / 今日 ±N / 到期批次），
	// 横排会把文字顶出 320px 的卡片边界，所以每块必须各占一行。
	cred := cssBlock(mediaFlat, ".acc-cards table.grid td.cred-cell")
	if cred == "" || !strings.Contains(cred, "display:block") {
		t.Fatalf("手机端积分余额列应退出 flex（display:block），否则四块内容会挤在一行，实际：%s", cred)
	}
	credBefore := cssBlock(mediaFlat, ".acc-cards table.grid td.cred-cell::before")
	if credBefore == "" || !strings.Contains(credBefore, "display:block") {
		t.Fatalf("手机端积分余额的 label 需要作为块级元素单独占一行，实际：%s", credBefore)
	}
}

// 账号表表头要保留原始大小写：th 全局是 uppercase，会把「速率(tok/s)」渲染成
// 「速率(TOK/S)」，与面板其它地方的速率单位写法不一致。
func TestAccountsTableHeaderKeepsCase(t *testing.T) {
	css := readPanelAsset(t, "style.css")
	block := cssBlock(flattenCSS(css), "#accounts-table thead th")
	if block == "" || !strings.Contains(block, "text-transform:none") {
		t.Fatalf("style.css 缺少 #accounts-table thead th { text-transform:none }，实际：%s", block)
	}
}

func TestIndexHintUpdated(t *testing.T) {
	html := readPanelAsset(t, "index.html")
	i := strings.Index(html, "参与调度")
	if i < 0 {
		t.Fatal("index.html 找不到「参与调度」提示文案")
	}
	pStart := strings.LastIndex(html[:i], "<p")
	pEndRel := strings.Index(html[i:], "</p>")
	if pStart < 0 || pEndRel < 0 {
		t.Fatal("无法定位含「参与调度」的 <p> 提示段")
	}
	hint := html[pStart : i+pEndRel]
	if !strings.Contains(hint, `class="hint"`) {
		t.Fatalf("「参与调度」所在段不是 hint 文案：%s", hint)
	}
	if strings.Contains(hint, "操作列第一个") || strings.Contains(html, "操作列第一个") {
		t.Fatal("index.html 的 hint 仍含旧文案「操作列第一个」")
	}
}

// stripCSSComments 去掉 CSS 注释，样式切片与压缩共用。
func stripCSSComments(css string) string {
	var b strings.Builder
	b.Grow(len(css))
	for i := 0; i < len(css); {
		if i+1 < len(css) && css[i] == '/' && css[i+1] == '*' {
			i += 2
			for i+1 < len(css) && !(css[i] == '*' && css[i+1] == '/') {
				i++
			}
			if i+1 < len(css) {
				i += 2
			} else {
				i = len(css)
			}
			continue
		}
		b.WriteByte(css[i])
		i++
	}
	return b.String()
}

// flattenCSS 去掉 CSS 注释并压掉属性声明区空白；选择器只归一化空白、保留后代组合符，
// 否则 `.exp-cell .bar` 会被压成 `.exp-cell.bar`，与真正的复合选择器无法区分。
func flattenCSS(css string) string {
	css = stripCSSComments(css)
	var out, buf strings.Builder
	var stack []bool // true = 规则块（声明区），false = @ 规则块（如 @media/@keyframes）
	inDecls := func() bool {
		return len(stack) > 0 && stack[len(stack)-1]
	}
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	compactDecl := func(s string) string {
		s = strings.Join(strings.Fields(s), " ")
		s = strings.ReplaceAll(s, " :", ":")
		s = strings.ReplaceAll(s, ": ", ":")
		return s
	}

	for i := 0; i < len(css); i++ {
		switch css[i] {
		case '{':
			prelude := norm(buf.String())
			buf.Reset()
			out.WriteString(prelude)
			out.WriteByte('{')
			stack = append(stack, !strings.HasPrefix(prelude, "@"))
		case ';':
			if inDecls() {
				out.WriteString(compactDecl(buf.String()))
			} else {
				out.WriteString(norm(buf.String()))
			}
			buf.Reset()
			out.WriteByte(';')
		case '}':
			if inDecls() {
				out.WriteString(compactDecl(buf.String()))
			} else if s := norm(buf.String()); s != "" {
				out.WriteString(s)
			}
			buf.Reset()
			out.WriteByte('}')
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		default:
			buf.WriteByte(css[i])
		}
	}
	if s := norm(buf.String()); s != "" {
		out.WriteString(s)
	}
	return out.String()
}

// cssGroupBody 取 at-rule 的完整块体（按花括号配对，能处理 @media 内部嵌套的规则块）。
func cssGroupBody(css, header string) string {
	css = stripCSSComments(css)
	start := strings.Index(css, header)
	if start < 0 {
		return ""
	}
	open := strings.IndexByte(css[start:], '{')
	if open < 0 {
		return ""
	}
	bodyStart := start + open + 1
	depth := 1
	for i := bodyStart; i < len(css); i++ {
		switch css[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return css[bodyStart:i]
			}
		}
	}
	return ""
}

func cssBlock(flat, selector string) string {
	start := strings.Index(flat, selector+"{")
	if start < 0 {
		return ""
	}
	end := strings.Index(flat[start:], "}")
	if end < 0 {
		return ""
	}
	return flat[start : start+end+1]
}

// jsRowContaining 取去掉注释的 JS 里包含 marker 的整段 <tr>…</tr> 模板。
func jsRowContaining(js, marker string) string {
	i := strings.Index(js, marker)
	if i < 0 {
		return ""
	}
	start := strings.LastIndex(js[:i], "<tr")
	if start < 0 {
		return ""
	}
	endRel := strings.Index(js[i:], "</tr>")
	if endRel < 0 {
		return ""
	}
	return js[start : i+endRel+len("</tr>")]
}

// countTableHeadColumns 统计指定表格 thead 里的列数（<th> 个数）。
func countTableHeadColumns(t *testing.T, html, id string) int {
	t.Helper()
	start := strings.Index(html, `id="`+id+`"`)
	if start < 0 {
		t.Fatalf("index.html 里找不到 #%s", id)
	}
	rest := html[start:]
	theadStart := strings.Index(rest, "<thead")
	if theadStart < 0 {
		t.Fatalf("#%s 里找不到 <thead>", id)
	}
	rest = rest[theadStart:]
	gt := strings.IndexByte(rest, '>')
	if gt < 0 {
		t.Fatalf("#%s 的 <thead> 未闭合", id)
	}
	endRel := strings.Index(rest[gt:], "</thead>")
	if endRel < 0 {
		t.Fatalf("#%s 的 <thead> 未闭合", id)
	}
	return strings.Count(rest[gt+1:gt+endRel], "<th")
}

var (
	tdTagRe   = regexp.MustCompile(`<td\b[^>]*>`)
	colspanRe = regexp.MustCompile(`\bcolspan="(\d+)"`)
)

// rowColSpan 计算一行 <td> 的总跨列数：无 colspan 记 1，有则记其数值。
func rowColSpan(t *testing.T, row string) int {
	t.Helper()
	tags := tdTagRe.FindAllString(row, -1)
	if len(tags) == 0 {
		t.Fatalf("行模板里找不到 <td>：%s", row)
	}
	total := 0
	for _, tag := range tags {
		span := 1
		if m := colspanRe.FindStringSubmatch(tag); m != nil {
			n, err := strconv.Atoi(m[1])
			if err != nil {
				t.Fatalf("无法解析 colspan=%q：%v", m[1], err)
			}
			span = n
		}
		total += span
	}
	return total
}

// TestLastErrorOnlyShownWhileFresh 守空闲账号 last_error 自愈：
// 无冷却的 499 只显示 10 分钟，签名带新鲜度桶，到期自动重绘隐藏。
func TestLastErrorOnlyShownWhileFresh(t *testing.T) {
	js := readPanelAsset(t, "app.js")
	for _, want := range []string{
		"const LAST_ERROR_TTL_SEC = 600;",
		"function showLastError(a, nowSec)",
		"now - a.last_error_at < LAST_ERROR_TTL_SEC",
		"const errFresh = showLastError(a, Date.now() / 1000) ? 1 : 0;",
		"${showLastError(a, nowSec) ?",
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("app.js 缺少 last_error 自愈逻辑片段：%s", want)
		}
	}
	if strings.Contains(js, `a.last_error && !(a.cooldown_until > now)`) {
		t.Fatal("app.js 仍保留旧的「无冷却即永久显示 last_error」判断")
	}
}
