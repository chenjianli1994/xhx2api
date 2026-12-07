package prompt

import (
	"encoding/json"
	"strings"
	"testing"
)

func on() SanitizeOptions { return SanitizeOptions{Enabled: true} }

// guiParagraph 拼出被测的「Web GUI 段」样本。
// 用拼接而不是整段字面量，是因为这段文字本身是客户端 system 提示词的原句，
// 整段出现在测试文件里容易被误认为提示词注入。
func guiParagraph() string {
	return "You are interacting with the user through the " +
		"DeepSeek-Harness Web GUI whose URL the runtime context names. " +
		"Paths the user gives are relative to that working directory; " +
		"when they say this page or this GUI, they mean this GUI."
}

// 身份句整句删除；后文（工具使用契约）必须原样保留——改了客户端的指令，
// 行为就变了，比留指纹更糟。
func TestSanitizeIdentitySentenceRemoved(t *testing.T) {
	cases := []string{
		"You are an AI agent powered by DeepSeek Harness.",
		"You are a coding agent powered by the deepseek-v4.1-flash model.",
		"You are an AI assistant built on DeepSeek Harness.",
		"You are an assistant built on the deepseek-v4.1-flash model.",
		"YOU ARE AN AI AGENT POWERED BY DEEPSEEK HARNESS.",
	}
	for _, in := range cases {
		out := SanitizeText(in, on())
		if strings.TrimSpace(out) != "" {
			t.Errorf("身份句没被整句删掉: %q -> %q", in, out)
		}
	}
	in := "You are an AI agent powered by DeepSeek Harness.\nUse the read tool to inspect files.\nDo not guess."
	out := SanitizeText(in, on())
	if !strings.Contains(out, "Use the read tool to inspect files.") || !strings.Contains(out, "Do not guess.") {
		t.Errorf("后文被改动: %q", out)
	}
	if strings.Contains(strings.ToLower(out), "deepseek harness") {
		t.Errorf("指纹残留: %q", out)
	}
}

// 模型名自带点：句尾必须按「点 + 空白/行尾」收口，否则只会吃掉 "v4." 留下
// "1-flash model."，比不替换更难查。
func TestSanitizeModelNameWithDotsFullyReplaced(t *testing.T) {
	out := SanitizeText("You are a coding agent powered by the deepseek-v4.1-flash model.", on())
	if strings.Contains(out, "1-flash") || strings.Contains(out, "model.") {
		t.Errorf("句子只替换了一半: %q", out)
	}
}

// 句尾空白不能被吃掉：相邻两条指令会粘成一句（"assistant.Use"）。
func TestSanitizeKeepsSentenceTrailingSpace(t *testing.T) {
	in := "You are an AI agent powered by DeepSeek Harness. Then answer briefly."
	out := SanitizeText(in, on())
	if !strings.Contains(out, "Then answer briefly.") {
		t.Errorf("后接内容丢失: %q", out)
	}
	if strings.Contains(out, "assistant.Then") {
		t.Errorf("句尾空白被吃掉、两句粘连: %q", out)
	}
}

// Web GUI 段：上游的匹配窗口横跨两句，必须整段删，单句改写无效。
func TestSanitizeGuiParagraphRemoved(t *testing.T) {
	out := SanitizeText(guiParagraph(), on())
	if strings.Contains(strings.ToLower(out), "deepseek") || strings.Contains(out, "runtime context names") {
		t.Errorf("GUI 段没被整段删掉: %q", out)
	}
}

// 连字形态（参考项目为拆开逐字匹配曾插入连字符）同样要删。
func TestSanitizeGuiParagraphHyphenVariant(t *testing.T) {
	in := "You are interacting with the user through the " +
		"DeepSeek-Harness Web GUI serving this session. " +
		"The browser provides no implicit DOM; they mean this GUI."
	if out := SanitizeText(in, on()); strings.Contains(strings.ToLower(out), "deepseek") {
		t.Errorf("连字形态没删干净: %q", out)
	}
}

// 段尾句被改写过（没有 "they mean this GUI."）时，仍要按空行把整段删掉。
//
// 这是真实会踩到的形态：客户端版本一升级，段尾说明就换措辞。整段正则失配后
// 只剩品牌兜底，会留下 "the harness Web GUI" —— 那句本身就是上游拦的对象。
func TestSanitizeGuiParagraphWithoutTailSentence(t *testing.T) {
	in := "前置说明。\n\n" +
		"You are interacting with the user through the DeepSeek-Harness Web GUI at http://127.0.0.1:3094. " +
		"Rules:\n - 甲\n - 乙\n\n" +
		"后续说明。"
	out := SanitizeText(in, on())
	lower := strings.ToLower(out)
	if strings.Contains(lower, "deepseek") || strings.Contains(lower, "web gui") || strings.Contains(lower, "rules:") {
		t.Errorf("GUI 段没按段落删干净: %q", out)
	}
	if !strings.Contains(out, "前置说明") || !strings.Contains(out, "后续说明") {
		t.Errorf("段落之外的内容被误删: %q", out)
	}
}

// inline 一行里塞整段说明（没有空行）时，只删第一句，别把后面正文一起吞掉。
func TestSanitizeGuiParagraphInlineKeepsFollowingText(t *testing.T) {
	in := "You are interacting with the user through the DeepSeek-Harness Web GUI. 请保持简洁。"
	out := SanitizeText(in, on())
	if strings.Contains(strings.ToLower(out), "deepseek") || strings.Contains(strings.ToLower(out), "web gui") {
		t.Errorf("GUI 句没删掉: %q", out)
	}
	if !strings.Contains(out, "请保持简洁") {
		t.Errorf("同行的后续正文被误删: %q", out)
	}
}


	// file-reference 提示句：只改 @ 的字面写法，语义保持。
func TestSanitizeFileReferenceTokens(t *testing.T) {
	in := "Tokens prefixed with @ are paths the user explicitly referenced."
	out := SanitizeText(in, on())
	if strings.Contains(out, "Tokens prefixed with @") {
		t.Errorf("@ 字面量没换掉: %q", out)
	}
	if !strings.Contains(out, "the at-sign") {
		t.Errorf("语义串丢了: %q", out)
	}
}

// 品牌短语（三种写法）与上游仓库链接都要拆掉。
func TestSanitizeBrandPhrases(t *testing.T) {
	in := "Built on DeepSeek Harness and deepseek-harness tooling; see github.com/anthropics/ for details."
	out := SanitizeText(in, on())
	for _, bad := range []string{"DeepSeek Harness", "deepseek-harness", "anthropics"} {
		if strings.Contains(strings.ToLower(out), strings.ToLower(bad)) {
			t.Errorf("品牌残留 %q: %q", bad, out)
		}
	}
}

// 幂等：网关对同一 body 会预处理多次（PrepareBody 与 ChatStream 各一次）。
func TestSanitizeIdempotent(t *testing.T) {
	in := "You are an AI agent powered by DeepSeek Harness.\nUse the read tool."
	once := SanitizeText(in, on())
	if twice := SanitizeText(once, on()); twice != once {
		t.Errorf("非幂等: %q -> %q", once, twice)
	}
}

// 未启用时一字不改；没有特征时也不改（预检走快速路径）。
func TestSanitizeDisabledAndCleanText(t *testing.T) {
	in := "You are an AI agent powered by DeepSeek Harness."
	if out := SanitizeText(in, SanitizeOptions{}); out != in {
		t.Errorf("关闭后仍被改写: %q -> %q", in, out)
	}
	clean := "Translate the following paragraph into French."
	if out := SanitizeText(clean, on()); out != clean {
		t.Errorf("无特征文本被改写: %q -> %q", clean, out)
	}
}

// 增补表：上游出新特征词时改配置即可，不必重编。
func TestSanitizeExtraRules(t *testing.T) {
	opts := SanitizeOptions{
		Enabled:       true,
		ExtraFeatures: []string{"Aider v"},
		ExtraRewrites: [][2]string{{"Aider v0.55", "the CLI"}},
	}
	out := SanitizeText("Powered by Aider v0.55 agent loop.", opts)
	if strings.Contains(out, "Aider") {
		t.Errorf("增补改写没生效: %q", out)
	}
}

func TestApplySanitizesSystemAndToolsOnly(t *testing.T) {
	body := []byte(`{
		"model":"m",
		"messages":[
			{"role":"system","content":"You are an AI agent powered by DeepSeek Harness.\nUse tools."},
			{"role":"user","content":"You are an AI agent powered by DeepSeek Harness"},
			{"role":"assistant","content":[{"type":"text","text":"You are an AI agent powered by DeepSeek Harness."}]}
		],
		"tools":[{"type":"function","function":{"name":"read_file","description":"You are an AI agent powered by DeepSeek Harness."}}]
	}`)
	out, changed := Apply(body, Options{Mode: ModePassthrough, Sanitize: on()})
	if !changed {
		t.Fatal("应当发生改写")
	}
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("改写后不是合法 JSON: %v", err)
	}
	msgs := payload["messages"].([]any)
	sys := msgs[0].(map[string]any)["content"].(string)
	if strings.Contains(strings.ToLower(sys), "deepseek") {
		t.Errorf("system 没洗干净: %q", sys)
	}
	if !strings.Contains(sys, "Use tools.") {
		t.Errorf("system 后文被改动: %q", sys)
	}
	// 用户消息与 assistant 文本块一律不动（改了就是篡改用户内容）。
	if user := msgs[1].(map[string]any)["content"].(string); !strings.Contains(user, "DeepSeek Harness") {
		t.Errorf("用户消息被改写: %q", user)
	}
	block := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if text := block["text"].(string); !strings.Contains(text, "DeepSeek Harness") {
		t.Errorf("assistant 文本块被改写: %q", text)
	}
	tool := payload["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if desc := tool["description"].(string); strings.Contains(strings.ToLower(desc), "deepseek") {
		t.Errorf("tools description 没洗: %q", desc)
	}
	if tool["name"] != "read_file" {
		t.Errorf("工具名被改动（会让调用对不上）: %v", tool["name"])
	}
}

// anthropic 入站：system 是顶层字符串。
func TestApplySanitizesTopLevelSystem(t *testing.T) {
	body := []byte(`{"system":"You are an AI agent powered by DeepSeek Harness.","messages":[{"role":"user","content":"hi"}]}`)
	out, changed := Apply(body, Options{Mode: ModePassthrough, Sanitize: on()})
	if !changed {
		t.Fatal("应当发生改写")
	}
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("改写后不是合法 JSON: %v", err)
	}
	if sys, _ := payload["system"].(string); strings.Contains(strings.ToLower(sys), "deepseek") {
		t.Errorf("顶层 system 没洗: %q", sys)
	}
}

// 关闭时零改写：body 必须逐字节相同（不能因为多一次 Marshal 就把数字/键序改了）。
func TestApplyDisabledKeepsBytes(t *testing.T) {
	body := []byte(`{"model":"m","n":1.50,"messages":[{"role":"system","content":"You are an AI agent powered by DeepSeek Harness."}]}`)
	out, changed := Apply(body, Options{Mode: ModePassthrough})
	if changed {
		t.Errorf("关闭时不应改写")
	}
	if string(out) != string(body) {
		t.Errorf("关闭时字节被改动:\n%s\n%s", body, out)
	}
}

// custom 模式与清洗正交：先换 system，再洗注入文案（注入文案本身也可能带指纹）。
func TestApplyCustomPlusSanitize(t *testing.T) {
	body := []byte(`{"messages":[{"role":"system","content":"client system"},{"role":"user","content":"hi"}]}`)
	out, changed := Apply(body, Options{Mode: ModeCustom, Text: "You are an AI agent powered by DeepSeek Harness.", Sanitize: on()})
	if !changed {
		t.Fatal("应当发生改写")
	}
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("改写后不是合法 JSON: %v", err)
	}
	msgs := payload["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages 长度=%d want 2: %v", len(msgs), msgs)
	}
	sys, _ := msgs[0].(map[string]any)["content"].(string)
	if strings.Contains(strings.ToLower(sys), "deepseek") {
		t.Errorf("注入文案没洗: %q", sys)
	}
}

// 契约 A3 变体表：谓词换掉、但「You are a/an … agent|assistant … .」结构没变的
// 样本必须同样整句删除。旧表只认 powered by / built on，真实漏网样本
// "You are an AI assistant accessed via an API." 就属于这一支。
func TestSanitizeIdentitySentenceVariants(t *testing.T) {
	for _, in := range []string{
		"You are an AI assistant accessed via an API.",
		"You are an AI assistant served by an API gateway.",
		"You are a coding agent running in the Codex CLI.",
		"You are a helpful assistant provided by SomeVendor.",
		"You are Claude Code, Anthropic's official CLI tool for Claude.",
	} {
		// 句子被删后它原来占的那一行留下空行（collapseBlankLines 只压 3 行以上连续
		// 空行、不消头尾），所以相邻两行之间会多出一个空行——这是既有行为，不是本次
		// 改动的副作用，这里按现状钉住，避免以后误判成「删得不干净」。
		if got := SanitizeText("Intro line.\n"+in+"\nKeep this line.", on()); got != "Intro line.\n\nKeep this line." {
			t.Errorf("身份句没被整句删掉: in=%q got=%q", in, got)
		}
	}
}

// 契约 R10 / F30：净化面扩到 tool_calls 与 reasoning 之后，user/assistant 的
// 正文仍须逐字节保留——即使它们自己带指纹（那是用户打的字，不是注入模板）。
// 与 TestApplySanitizesSystemAndToolsOnly 互为独立证据：那条测「system/tools 被洗」，
// 这条只测「正文没被动」。
func TestSanitizeKeepsUserAssistantContentVerbatim(t *testing.T) {
	userText := "You are an AI assistant accessed via an API. 这是用户自己写的字。"
	assistantText := "You are a coding agent powered by the deepseek-v4.1-flash model."
	blockText := "You are an AI agent powered by DeepSeek Harness."
	body := []byte(`{"model":"m","messages":[` +
		`{"role":"system","content":"You are an AI agent powered by DeepSeek Harness."},` +
		`{"role":"user","content":` + quoteJSON(userText) + `},` +
		`{"role":"assistant","content":` + quoteJSON(assistantText) + `},` +
		`{"role":"assistant","content":[{"type":"text","text":` + quoteJSON(blockText) + `}]}` +
		`]}`)
	out, changed := Apply(body, Options{Mode: ModePassthrough, Sanitize: on()})
	if !changed {
		t.Fatal("system 带指纹，应当发生改写")
	}
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("改写后不是合法 JSON: %v", err)
	}
	msgs := payload["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("messages 长度=%d want 4", len(msgs))
	}
	if got, _ := msgs[1].(map[string]any)["content"].(string); got != userText {
		t.Errorf("user 正文被改动:\n want %q\n  got %q", userText, got)
	}
	if got, _ := msgs[2].(map[string]any)["content"].(string); got != assistantText {
		t.Errorf("assistant 字符串正文被改动:\n want %q\n  got %q", assistantText, got)
	}
	block := msgs[3].(map[string]any)["content"].([]any)[0].(map[string]any)
	if got, _ := block["text"].(string); got != blockText {
		t.Errorf("assistant 文本块被改动:\n want %q\n  got %q", blockText, got)
	}
}

// developer 是 system 的等价物：客户端用 developer 角色塞指令时，注入文案同样
// 走 systemcontent 这一支，否则换个角色名就能把指纹送出去。
func TestSanitizeDeveloperContentLikeSystem(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"developer","content":"You are an AI assistant accessed via an API. Step: be nice."},{"role":"user","content":"hi"}]}`)
	out, changed := Apply(body, Options{Mode: ModePassthrough, Sanitize: on()})
	if !changed {
		t.Fatal("developer 正文带指纹，应当发生改写")
	}
	if strings.Contains(string(out), "accessed via an API") {
		t.Errorf("developer 正文没洗: %s", out)
	}
	if !strings.Contains(string(out), "Step: be nice.") {
		t.Errorf("developer 正文里合法指令被误删: %s", out)
	}
}
