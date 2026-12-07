package prompt

import (
	"regexp"
	"strings"
)

// 出站指纹清洗：把请求正文里「这是哪个第三方客户端」的痕迹抹掉。
//
// 为什么需要：上游按**句式与品牌短语**判定「非官方客户端」，命中就回 400
// code=11-128，或直接把账号限流（200109「检测到异常调用或非官方客户端访问」）。
// 判定与模型名、请求规模、tools、stream 都无关，只与文本字面量有关——
// 所以「让上游看不到这几句」是目前唯一可用的规避手段（参考项目
// codearts-manager 的 B46 系列补丁逐条实测得出同一结论）。
//
// 三条纪律：
//
//  1. **只清洗 system 与 tools[].description**。用户消息与工具名一律不动：
//     前者是用户内容，改了是篡改；后者参与客户端与上游的工具名匹配，动一个
//     字符调用就对不上。
//  2. **匹配按句式而不是按品牌名**。`You are an AI agent powered by X.` 与
//     `You are a coding agent powered by the Y model.` 一样命中，只删品牌词没用。
//  3. **删句不补替身句**。「不产生身份声明」比「换一句身份声明」安全：换出来的
//     句子仍可能落进同一批黑名单词里（参考项目最终就是这样收口的）。

// SanitizeOptions 是清洗开关与增补表。增补表的用途是：上游逐词扩充黑名单，
// 运营侧改 config.json 就能跟上，不必重新编译镜像。
type SanitizeOptions struct {
	Enabled       bool
	ExtraFeatures []string
	ExtraRewrites [][2]string
}

// builtinFeatures 是预检词表（大小写不敏感的子串）。任一命中才进入改写层；
// 全不命中直接原样返回，正常对话零成本。
//
// 数字码（如 `11-128`）不入表：它单独出现不触发，却极易在正文里误命中，
// 误判成本高于收益。
var builtinFeatures = []string{
	"you are claude code",
	"you are a coding agent running in the codex cli",
	"you are an ai agent powered by",
	"you are a coding agent powered by",
	"you are an ai assistant built on",
	"you are an assistant built on",
	"you are interacting with the user through the",
	"github.com/anthropics/",
	"tokens prefixed with @",
	"deepseek harness",
	"deepseek-harness",
	"dsh-profile",
	"@raccoon/office-desktop",
}

// builtinRewrites 是精确替换表（区分大小写），在正则之后跑：
// 正则负责删整句整段，这张表负责把漏网的品牌短语拆开。
var builtinRewrites = [][2]string{
	// 反馈句里的上游仓库链接：等于告诉上游「这个客户端是照 Anthropic 抄的」。
	{"github.com/anthropics/", "the repository "},
	// 品牌三连：连字符、下划线、空格三种写法都收一遍。
	{"DeepSeek-Harness", "the harness"},
	{"deepseek-harness", "the harness"},
	{"DeepSeek Harness", "the harness"},
}

// sanitizeAtSignRe 处理 file-reference 首句：只改 `@` 的字面写法，语义完全不变
// （参考项目二分实测：换成 "the at-sign" 就放行）。
//
// 必须区分大小写不敏感地做：这句话真实出现的位置有两处——system 里是大写
// "Tokens prefixed with"、tools[].description 里常是小写 "tokens prefixed with"。
// 用精确替换表只能命中前者，后者会原样漏出去（端到端测试就是这么抓到的）。
var sanitizeAtSignRe = regexp.MustCompile(`(?i)Tokens prefixed with @`)

const sanitizeAtSignRepl = "Tokens prefixed with the at-sign"

// sanitizeIdentityRe 命中「自我介绍句」并整句删除，只保留句尾的空白/换行。
//
// 边界细节都是踩出来的：
//   - 句尾按「点 + 空白/行尾」收口，不能用 `[^\n]*\.` 一路吃到第一个点——
//     模型名自带点（deepseek-v4.1-flash），那样只会吃掉 "v4." 留下 "1-flash model."；
//   - `{0,120}` 是宽松上限，防止某行没有可用句尾时吃到行末；
//   - `${1}` 把句尾空白原样接回，否则相邻两条指令会粘成一句
//     （"assistant.Use the read tool"）。
//
// 谓词表必须覆盖真实出现过的三种后缀形态，少一支就漏一支：
//   - 品牌归属：powered by / built on / built with / created by / developed by / made by
//   - 运行宿主：running in / running on（"You are a coding agent running in the Codex CLI."）
//   - 访问方式：served by / provided by / accessed via
//     （"You are an AI assistant accessed via an API." 是真实漏网样本，旧表只认
//     powered by / built on，这句原样发出去了）
//
// 执行顺序不能倒：整句正则必须先跑，此时 "DeepSeek Harness" 字面量还在；
// 先做品牌替换会把它拆成 "the harness"，正则就再也命中不了。
var sanitizeIdentityRe = regexp.MustCompile(
	`(?i)\byou are (?:a|an) (?:ai )?(?:coding |helpful )?(?:agent|assistant) ` +
		`(?:powered by|built on|built with|created by|developed by|made by|` +
		`running in|running on|served by|provided by|accessed via) [^\n]{0,120}?\.(\s|$)`)

const sanitizeIdentityRepl = "${1}"

// sanitizeClaudeCodeRe 处理「品牌 + 身份」混合句：
// "You are Claude Code, Anthropic's official CLI for Claude." 没有 powered by /
// built on 谓词，套不上上面那张表，只能按句首字面量整句删。
// 它的品牌词（Anthropic）也不能靠 builtinRewrites 兜——那张表只替换仓库链接。
var sanitizeClaudeCodeRe = regexp.MustCompile(`(?i)\byou are claude code\b[^\n]{0,160}?\.(\s|$)`)

const sanitizeClaudeCodeRepl = "${1}"

// sanitizeGuiStartRe 只负责定位 Web GUI 段的**开头**，段落终点交给
// removeGuiParagraph 分级判定。
//
// 为什么不写成一个「整段」正则：段尾句（"…they mean this GUI."）是随时会变的
// 客户端文案。段尾一改，整段正则就静默失配，只能退回品牌兜底，留下
// "the harness Web GUI" —— 而这句话本身正是上游 400 的判定目标。参考项目
// 220/221 字符二分出来的结论是「两句连排才拦」，所以必须按段落删干净。
var sanitizeGuiStartRe = regexp.MustCompile(
	`(?i)You are interacting with the user through the DeepSeek[- ]Harness Web GUI`)

const sanitizeGuiTail = "they mean this GUI."

// removeGuiParagraph 从 GUI 句首删到段落结束，三级收敛：
//
//  1. 认段尾句 "they mean this GUI."（真实 dsh 文本即此形态，最精确）；
//  2. 认空行（段尾句改写过，但段落结构还在）；
//  3. 只删第一句（连空行都没有：inline 一行里塞了整段说明，宁可少删不可多删）。
//
// 三级都不命中时按「删到文末」处理——句首已确定是 GUI 段，后面只剩它的余文。
func removeGuiParagraph(text string) string {
	for {
		loc := sanitizeGuiStartRe.FindStringIndex(text)
		if loc == nil {
			return text
		}
		start := loc[0]
		rest := text[start:]
		cut := -1
		if i := strings.Index(strings.ToLower(rest), sanitizeGuiTail); i >= 0 && i < 800 {
			cut = i + len(sanitizeGuiTail)
		} else if i := strings.Index(rest, "\n\n"); i >= 0 {
			cut = i
		} else if i := strings.Index(rest, ". "); i >= 0 && i < 600 {
			cut = i + 1
		} else {
			cut = len(rest)
		}
		text = text[:start] + rest[cut:]
	}
}

// sanitizeBrandRe 是最后一道兜底：段落正则漂移时至少把品牌短语拆开。
var sanitizeBrandRe = regexp.MustCompile(`(?i)DeepSeek[- ]Harness( Web GUI)?`)

const sanitizeBrandRepl = "the harness"

// SanitizeText 清洗单段文本。未启用或未命中任何特征时原样返回（零改写）。
func SanitizeText(text string, opts SanitizeOptions) string {
	if !opts.Enabled || text == "" {
		return text
	}
	if !hasFingerprint(text, opts) {
		return text
	}
	// 顺序不能颠倒：整句/整段正则依赖原文里的 "DeepSeek Harness" 字面量，
	// 先跑品牌替换会把 GUI 段拆成 "the harness Web GUI"，段落正则就再也命中不了。
	text = sanitizeIdentityRe.ReplaceAllString(text, sanitizeIdentityRepl)
	text = sanitizeClaudeCodeRe.ReplaceAllString(text, sanitizeClaudeCodeRepl)
	text = removeGuiParagraph(text)
	text = sanitizeAtSignRe.ReplaceAllString(text, sanitizeAtSignRepl)
	for _, rw := range builtinRewrites {
		text = strings.ReplaceAll(text, rw[0], rw[1])
	}
	for _, rw := range opts.ExtraRewrites {
		if len(rw) == 2 && rw[0] != "" {
			text = strings.ReplaceAll(text, rw[0], rw[1])
		}
	}
	text = sanitizeBrandRe.ReplaceAllString(text, sanitizeBrandRepl)
	// 删整段后会留下连续空行与行尾空格：收一遍，免得把空行当语义发出去。
	text = collapseBlankLines(text)
	return text
}

// hasFingerprint 预检：任一特征命中（大小写不敏感）即需要清洗。
//
// 不能只在特征表里补小写串——快速路径要是大小写敏感的，`YOU ARE AN AI AGENT`
// 这类变体会提前 return、改写层根本执行不到（参考项目踩过这个坑）。
func hasFingerprint(text string, opts SanitizeOptions) bool {
	lower := strings.ToLower(text)
	for _, f := range builtinFeatures {
		if strings.Contains(lower, f) {
			return true
		}
	}
	for _, f := range opts.ExtraFeatures {
		f = strings.ToLower(strings.TrimSpace(f))
		if f != "" && strings.Contains(lower, f) {
			return true
		}
	}
	return sanitizeIdentityRe.MatchString(text) ||
		sanitizeClaudeCodeRe.MatchString(text) ||
		sanitizeGuiStartRe.MatchString(text) ||
		sanitizeBrandRe.MatchString(text)
}

// collapseBlankLines 把三个以上连续换行压成两个，并去掉行尾空格。
func collapseBlankLines(text string) string {
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	blank := 0
	for _, line := range lines {
		line = strings.TrimRight(line, " \t")
		if strings.TrimSpace(line) == "" {
			blank++
			if blank > 2 {
				continue
			}
		} else {
			blank = 0
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}
