package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/session"
	"github.com/rsfree/xhx2api/internal/upstream"
)

func TestStripJSONC(t *testing.T) {
	src := []byte(`{
	  // 行注释
	  "listen": ":7867", /* 块注释 */
	  "upstream": { "user_agent": "http://example.com/a" }, // 字符串里的 // 不能被当注释
	  "models": { "hidden": ["a", "b",], },
	}`)
	out := string(stripJSONC(src))
	if strings.Contains(out, "行注释") || strings.Contains(out, "块注释") {
		t.Fatalf("注释没被去掉:\n%s", out)
	}
	if !strings.Contains(out, "http://example.com/a") {
		t.Fatalf("字符串里的 // 被误删:\n%s", out)
	}
	if strings.Contains(out, `"b",`) || strings.Contains(out, "}, }") {
		t.Fatalf("尾逗号没被去掉:\n%s", out)
	}
	// 去注释后应当能解析。
	cfg, err := ParseConfig(src)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if cfg.Listen != ":7867" {
		t.Fatalf("listen = %q", cfg.Listen)
	}
}

func TestParseConfigRejectsUnknownKey(t *testing.T) {
	_, err := ParseConfig([]byte(`{"listne": ":7867"}`))
	if err == nil {
		t.Fatal("未知键应当报错（写错键名静默忽略会让人排查半天）")
	}
	if !strings.Contains(err.Error(), "listne") {
		t.Fatalf("错误信息应点出键名: %v", err)
	}
}

func TestParseConfigAllowsCommentKeys(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{"_comment":"说明","listen":":9000"}`))
	if err != nil {
		t.Fatalf("_comment 应当被允许: %v", err)
	}
	if cfg.Listen != ":9000" {
		t.Fatalf("listen = %q", cfg.Listen)
	}
}

func TestDefaults(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "0.0.0.0:7867" {
		t.Fatalf("默认监听 = %q", cfg.Listen)
	}
	if cfg.DefaultModel != "sn-deepseek-v4-1-flash-1017" {
		t.Fatalf("默认模型 = %q", cfg.DefaultModel)
	}
	if len(cfg.Schedule.CheckinHours) != 1 || cfg.Schedule.CheckinHours[0] != 9 {
		t.Fatalf("默认签到小时 = %v", cfg.Schedule.CheckinHours)
	}
	if cfg.upstreamShort != 120*time.Second {
		t.Fatalf("upstream short = %v", cfg.upstreamShort)
	}
	// 保活必须每小时检查：窗口 6h，一天查一次会漏掉大部分临期 token。
	if len(cfg.Schedule.KeepaliveHours) != 24 {
		t.Fatalf("默认保活小时应为 0-23，得到 %v", cfg.Schedule.KeepaliveHours)
	}
	// 请求路径的续期窗口与保活同口径。
	if cfg.Server.RefreshSkewSeconds != 21600 {
		t.Fatalf("默认续期窗口 = %d 秒", cfg.Server.RefreshSkewSeconds)
	}
	// 别名表要能让 gpt-4o 落到上游模型。
	if cfg.Aliases["gpt-4o"] != "raccoon-chat-ml-5-5" {
		t.Fatalf("别名表不对: %v", cfg.Aliases)
	}
	// 官方形状四键的默认值：档位默认关、自检默认关、正文默认不落、路径落运行时 data。
	if cfg.Upstream.OfficialShape != "off" {
		t.Fatalf("official_shape 默认 = %q, want off", cfg.Upstream.OfficialShape)
	}
	if cfg.Upstream.ShapeCapture {
		t.Fatal("shape_capture 默认必须是关")
	}
	if cfg.Upstream.ShapeCaptureBody {
		t.Fatal("shape_capture_body 默认必须是关（仓库红线：归档不含正文）")
	}
	if cfg.Upstream.ShapeCaptureFile != "./data/wire/gateway/chat.jsonl" {
		t.Fatalf("shape_capture_file 默认 = %q", cfg.Upstream.ShapeCaptureFile)
	}
}

// TestParseConfigMigratesLegacyKeepaliveHours 老配置里写死的 [3] 必须自动升级。
//
// [3] 是历史默认值（每天只检查一次），配上 6h 续期窗口必然漏判；升级后
// 老实例不改配置也能恢复覆盖。用户自己填的组合（如 [3,15]）不能被吞掉。
func TestParseConfigMigratesLegacyKeepaliveHours(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{"schedule":{"keepalive_hours":[3]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Schedule.KeepaliveHours) != 24 {
		t.Fatalf("旧默认 [3] 应迁移成每小时检查，得到 %v", cfg.Schedule.KeepaliveHours)
	}

	cfg, err = ParseConfig([]byte(`{"schedule":{"keepalive_hours":[3,15]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Schedule.KeepaliveHours) != 2 || cfg.Schedule.KeepaliveHours[0] != 3 || cfg.Schedule.KeepaliveHours[1] != 15 {
		t.Fatalf("自定义小时被改写: %v", cfg.Schedule.KeepaliveHours)
	}
}

func TestParseConfigRejectsBadDuration(t *testing.T) {
	if _, err := ParseConfig([]byte(`{"cooldown":{"soft_rate":"一分钟"}}`)); err == nil {
		t.Fatal("非法时长应当报错")
	}
}

func TestParseConfigRejectsBadHour(t *testing.T) {
	if _, err := ParseConfig([]byte(`{"schedule":{"checkin_hours":[25]}}`)); err == nil {
		t.Fatal("非法小时应当报错")
	}
}

func TestSaveConfigMergesUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/config.json"
	// 原文件带一个未来版本才有的键与一个注释键。
	if err := os.WriteFile(path, []byte(`{"listen":":7867","_comment":"手写说明","future_key":{"a":1}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// 面板只提交它管理的字段。
	next, restart, err := SaveConfig(path, []byte(`{"api_key":"sk-test","listen":":9999","models":{"include_upstream_hidden":false}}`))
	if err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if next.APIKey != "sk-test" {
		t.Fatalf("api_key = %q", next.APIKey)
	}
	// 只列真正变化的需重启字段：listen 变了要提示，api_key 是热改不该出现。
	var hasListen, hasAPIKey, hasUnlisted bool
	for _, field := range restart {
		switch field {
		case "listen":
			hasListen = true
		case "api_key":
			hasAPIKey = true
		case "models.include_upstream_hidden":
			hasUnlisted = true
		}
	}
	if !hasListen {
		t.Fatalf("listen 改动应当提示重启: %v", restart)
	}
	if hasAPIKey {
		t.Fatalf("api_key 是热改字段，不该出现在重启清单: %v", restart)
	}
	// 这个开关是启动时注入 handler 的，改了必须重启——不提示就是在骗用户。
	if !hasUnlisted {
		t.Fatalf("models.include_upstream_hidden 改动应当提示重启: %v", restart)
	}
	if next.Models.IncludeUpstreamHidden == nil || *next.Models.IncludeUpstreamHidden {
		t.Fatalf("新值没生效: %+v", next.Models.IncludeUpstreamHidden)
	}
	rawBytes, _ := os.ReadFile(path)
	raw := string(rawBytes)
	if !strings.Contains(raw, "future_key") || !strings.Contains(raw, "_comment") {
		t.Fatalf("未知键被洗掉了:\n%s", raw)
	}
	if !strings.Contains(raw, "sk-test") {
		t.Fatalf("新值没写进去:\n%s", raw)
	}
	// 落盘权限：配置里有密钥。
	info, statErr := os.Stat(path)
	if statErr != nil {
		t.Fatal(statErr)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("配置权限 = %o, want 600", mode)
	}
}

func TestMergeMapsDeep(t *testing.T) {
	cur := map[string]any{"a": map[string]any{"x": 1, "y": 2}}
	in := map[string]any{"a": map[string]any{"y": 3}}
	out := mergeMaps(cur, in)
	nested := out["a"].(map[string]any)
	if nested["x"] != 1 || nested["y"] != 3 {
		t.Fatalf("深合并结果不对: %v", nested)
	}
}

// 别名表是「集合型」段：面板里删掉一行，保存后必须消失。
// 以前走深合并，删掉的行会被磁盘旧值补回来（「只能加不能删」）。
func TestSaveConfigDeletesAliasEntry(t *testing.T) {
	path := t.TempDir() + "/config.json"
	if err := os.WriteFile(path, []byte(`{"api_key":"sk-test","aliases":{"gpt-4o":"raccoon-a","claude-3":"raccoon-b"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	next, _, err := SaveConfig(path, []byte(`{"api_key":"sk-test","aliases":{"gpt-4o":"raccoon-a"}}`))
	if err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if _, ok := next.Aliases["claude-3"]; ok {
		t.Fatalf("删掉的别名又回来了: %v", next.Aliases)
	}
	if next.Aliases["gpt-4o"] != "raccoon-a" {
		t.Fatalf("保留的别名不对: %v", next.Aliases)
	}
}

// JSON 编辑器走 replace 语义：整份提交，没提到的已知键就是删除。
func TestReplaceConfigDropsOmittedKeys(t *testing.T) {
	path := t.TempDir() + "/config.json"
	cur := `{"api_key":"sk-test","listen":":7867","cooldown":{"plan_credit":"36h"},` +
		`"_comment":"手写说明","upstream":{"user_agent":"UA-X","_comment":"段内说明"}}`
	if err := os.WriteFile(path, []byte(cur), 0o600); err != nil {
		t.Fatal(err)
	}
	// 提交里故意不带 cooldown 与 upstream.user_agent。
	next, _, err := ReplaceConfig(path, []byte(`{"api_key":"sk-test","listen":":7867","upstream":{"timeout_seconds":30}}`))
	if err != nil {
		t.Fatalf("ReplaceConfig: %v", err)
	}
	// 删掉的段回到默认值（plan_credit 默认 12h），不是保留提交里已被删掉的 36h。
	if next.Cooldown.PlanCredit == "36h" {
		t.Fatalf("提交里没有的段被旧值补回来了: %q", next.Cooldown.PlanCredit)
	}
	if next.Upstream.UserAgent != "" {
		t.Fatalf("提交里没有的字段应当删掉，实得 %q", next.Upstream.UserAgent)
	}
	rawBytes, _ := os.ReadFile(path)
	raw := string(rawBytes)
	// 未知键（注释）连同一层子键都要保住，否则用户的说明会被吃掉。
	if !strings.Contains(raw, "手写说明") || !strings.Contains(raw, "段内说明") {
		t.Fatalf("注释键被洗掉了:\n%s", raw)
	}
}

// 手滑把 api_key 删掉不该导致全客户端 401：沿用磁盘旧值。
func TestReplaceConfigKeepsAPIKeyWhenOmitted(t *testing.T) {
	path := t.TempDir() + "/config.json"
	if err := os.WriteFile(path, []byte(`{"api_key":"sk-keep-me","listen":":7867"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	next, _, err := ReplaceConfig(path, []byte(`{"listen":":7867"}`))
	if err != nil {
		t.Fatalf("ReplaceConfig: %v", err)
	}
	if next.APIKey != "sk-keep-me" {
		t.Fatalf("api_key 被换掉了: %q", next.APIKey)
	}
	if _, _, err := ReplaceConfig(path, []byte(`{}`)); err == nil {
		t.Fatal("空提交在整份覆盖模式下应当被拒")
	}
}

func TestCallbackBase(t *testing.T) {
	cases := map[string]string{
		"0.0.0.0:7867":     "http://127.0.0.1:7867",
		":7867":            "http://127.0.0.1:7867",
		"127.0.0.1:9000":   "http://127.0.0.1:9000",
		"192.168.1.5:7867": "",
	}
	for listen, want := range cases {
		if got := callbackBase(listen); got != want {
			t.Fatalf("callbackBase(%q) = %q, want %q", listen, got, want)
		}
	}
}

func TestResolveCallbackBase(t *testing.T) {
	cases := []struct {
		name   string
		listen string
		config string
		want   string
	}{
		// 配置优先：线上部署填域名，忽略监听地址。
		{"配置域名", "0.0.0.0:7867", "https://xhx2api.1task.cn", "https://xhx2api.1task.cn"},
		{"配置带尾斜杠", "0.0.0.0:7867", "https://xhx2api.1task.cn/", "https://xhx2api.1task.cn"},
		// 未配置：按 listen 推导。
		{"本机通配", "0.0.0.0:7867", "", "http://127.0.0.1:7867"},
		{"本机回环", "127.0.0.1:9000", "", "http://127.0.0.1:9000"},
		// 监听在具体非环回 IP 且没配域名：推导为空，面板会提示改用粘贴。
		{"局域网 IP", "192.168.1.5:7867", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaults()
			cfg.Listen = tc.listen
			cfg.Login.CallbackBase = tc.config
			if got := resolveCallbackBase(cfg); got != tc.want {
				t.Fatalf("resolveCallbackBase = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMaskKey(t *testing.T) {
	if maskKey("") != "(空：不鉴权)" {
		t.Fatal("空密钥提示不对")
	}
	if got := maskKey("sk-xhx-1234567890abcdef"); strings.Contains(got, "567890abcdef") {
		t.Fatalf("密钥没脱敏: %q", got)
	}
}

// ---------------------------------------------------------------------------
// 生图默认返回 url

// TestImageDefaultsToURL 守「默认就回 url」这条产品口径。
//
// 上游只回 base64，一张 4K 图 8MB+，直接丢给客户端/工作流很难用。
// 所以 return_url 默认开、默认形态 url。
func TestImageDefaultsToURL(t *testing.T) {
	c, err := ParseConfig([]byte(`{"listen":"127.0.0.1:1"}`))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if c.Images.ReturnURL == nil || !*c.Images.ReturnURL {
		t.Fatalf("return_url 默认应为 true，得到 %v", c.Images.ReturnURL)
	}
	if !c.ImageURLEnabled() {
		t.Fatal("默认应当具备 url 能力")
	}
	if got := c.ImageDefaultFormat(); got != "url" {
		t.Fatalf("默认形态应当是 url，得到 %q", got)
	}
	if got := c.ImageMaxTotalMB(); got != 2048 {
		t.Fatalf("落盘上限默认 2048MB，得到 %d", got)
	}
}

// TestImageExplicitOptOut 守「显式关掉要真的关掉」：*bool 三态不能被零值吞掉。
func TestImageExplicitOptOut(t *testing.T) {
	c, err := ParseConfig([]byte(`{"listen":"127.0.0.1:1","images":{"return_url":false}}`))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if c.ImageURLEnabled() {
		t.Fatal("显式 return_url=false 之后不该再有 url 能力")
	}
	if got := c.ImageDefaultFormat(); got != "b64_json" {
		t.Fatalf("没有 url 能力时必须回落 b64_json，得到 %q", got)
	}

	// response_format=url 但没有 url 能力：不该假装能给，同样回落 b64。
	c2, err := ParseConfig([]byte(`{"listen":"127.0.0.1:1","images":{"return_url":false,"response_format":"url"}}`))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if got := c2.ImageDefaultFormat(); got != "b64_json" {
		t.Fatalf("没有 url 能力时 response_format=url 也应回落，得到 %q", got)
	}
}

func TestImageResponseFormatValues(t *testing.T) {
	cases := map[string]string{
		`"url"`:      "url",
		`"b64_json"`: "b64_json",
		`"both"`:     "both",
		`"URL"`:      "url", // 大小写不敏感
		`"  both "`:  "both",
	}
	for raw, want := range cases {
		c, err := ParseConfig([]byte(`{"listen":"127.0.0.1:1","images":{"response_format":` + raw + `}}`))
		if err != nil {
			t.Fatalf("%s 解析失败: %v", raw, err)
		}
		if got := c.ImageDefaultFormat(); got != want {
			t.Fatalf("response_format=%s 得到 %q，期望 %q", raw, got, want)
		}
	}

	// 写错值必须报错：静默回落会让「配了 both 却只拿到 url」无从排查。
	if _, err := ParseConfig([]byte(`{"listen":"127.0.0.1:1","images":{"response_format":"png"}}`)); err == nil {
		t.Fatal("非法的 response_format 应当被拒绝")
	}
	// 负数上限同理（0 才是「不限制」）。
	if _, err := ParseConfig([]byte(`{"listen":"127.0.0.1:1","images":{"max_total_mb":-1}}`)); err == nil {
		t.Fatal("负的 max_total_mb 应当被拒绝")
	}
}

// TestImageRestartFields 守「改了要提示重启」：这些值都是启动时注入 handler 的。
func TestImageRestartFields(t *testing.T) {
	a, _ := ParseConfig([]byte(`{"listen":"127.0.0.1:1"}`))
	b, _ := ParseConfig([]byte(`{"listen":"127.0.0.1:1","images":{"response_format":"both","return_url":false,"max_total_mb":10}}`))
	got := map[string]bool{}
	for _, f := range changedRestartFields(a, b) {
		got[f] = true
	}
	for _, want := range []string{"images.return_url", "images.response_format", "images.max_total_mb"} {
		if !got[want] {
			t.Fatalf("改 %s 应当提示重启，实际 %v", want, got)
		}
	}
}

// TestParseConfigAcceptsDeprecatedImagesModel 守「删掉的键不会把老实例拦在启动前」。
//
// images.model 从来没被读过（上游生图只有一条通道、model 被完全忽略），删掉它是
// 清死配置；但 ParseConfig 是严格解析（DisallowUnknownFields），删字段还让老配置
// 报「配置项错误」，就等于升级即停机。所以这个键要在严格解析之前被摘掉，且同段的
// 其它键照旧生效。
func TestParseConfigAcceptsDeprecatedImagesModel(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{"api_key":"sk-x","images":{"enabled":true,"model":"raccoon-4eb26a","timeout_seconds":321}}`))
	if err != nil {
		t.Fatalf("老配置里的 images.model 不该报错: %v", err)
	}
	if cfg.Images.TimeoutSeconds != 321 {
		t.Fatalf("同段其它键应当照常解析，timeout_seconds = %d", cfg.Images.TimeoutSeconds)
	}
	if cfg.Images.Enabled == nil || !*cfg.Images.Enabled {
		t.Fatalf("enabled 丢了: %+v", cfg.Images.Enabled)
	}
}

// TestParseConfigKeepsRejectingUnknownKeys 是上面那条的对照：摘废弃键不能把严格
// 校验一起放开——写错键名（modle）仍然要报错并点出键名。
func TestParseConfigKeepsRejectingUnknownKeys(t *testing.T) {
	_, err := ParseConfig([]byte(`{"images":{"enabled":true,"modle":"x"}}`))
	if err == nil || !strings.Contains(err.Error(), "modle") {
		t.Fatalf("未知键仍应报错并点出键名: %v", err)
	}
}

// TestParseConfigDeprecatedKeyWrongParentType：images 写成字符串是真正的配置错误，
// 不能被「摘废弃键」顺手吞掉。
func TestParseConfigDeprecatedKeyWrongParentType(t *testing.T) {
	if _, err := ParseConfig([]byte(`{"images":"oops"}`)); err == nil {
		t.Fatal("images 不是对象时应当报错")
	}
}

// TestSaveConfigDropsDeprecatedImagesModel：面板保存一次就把死键从磁盘上抹掉。
//
// 合并语义（SaveConfig）会从旧文件里把它原样带回来，不显式摘掉的话「删掉死配置」
// 对老实例永远不生效：表单早就不提交它了，文件里却一直留着。
func TestSaveConfigDropsDeprecatedImagesModel(t *testing.T) {
	path := t.TempDir() + "/config.json"
	old := `{"api_key":"sk-old","images":{"enabled":true,"model":"raccoon-4eb26a","timeout_seconds":600}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SaveConfig(path, []byte(`{"images":{"timeout_seconds":600}}`)); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	images, _ := got["images"].(map[string]any)
	if images == nil {
		t.Fatalf("images 段丢了:\n%s", raw)
	}
	if _, ok := images["model"]; ok {
		t.Fatalf("废弃键应当从磁盘上抹掉:\n%s", raw)
	}
	if _, ok := images["enabled"]; !ok {
		t.Fatalf("同段其它键被洗掉了（合并语义不能吃掉整段）:\n%s", raw)
	}
	if got["api_key"] == nil {
		t.Fatalf("api_key 丢了:\n%s", raw)
	}
}

// TestConfigDefaultsForRequestOptions（F34）：老配置里一个出站形状键都没有，
// 升级后必须照样启动，并落到文档承诺的默认值。
//
// 这条守的是「升级即停机」的反面：新键全部有默认，且两个头名保持 nil（未配置），
// 这样默认头名将来要换，老配置也会跟着换，而不是被写死的值钉在原地。
func TestConfigDefaultsForRequestOptions(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{"api_key":"sk-test"}`))
	if err != nil {
		t.Fatalf("老配置应当能启动: %v", err)
	}
	if cfg.Upstream.SessionHeader != nil {
		t.Fatalf("未配置时 session_header 必须是 nil（不是默认名）: %v", *cfg.Upstream.SessionHeader)
	}
	if cfg.Upstream.RequestHeader != nil {
		t.Fatalf("未配置时 request_header 必须是 nil: %v", *cfg.Upstream.RequestHeader)
	}
	if cfg.Upstream.RequestGzip {
		t.Fatal("request_gzip 默认必须是关")
	}
	if got := cfg.Upstream.RequestGzipMinBytes; got != 1024 {
		t.Fatalf("gzip_min_bytes = %d, want 1024", got)
	}
	if got := cfg.Upstream.ReasoningFallback; got != upstream.ReasoningFallbackPromote {
		t.Fatalf("reasoning_fallback = %q, want promote", got)
	}
	opts := requestOptionsOf(cfg)
	if opts.SessionHeader != upstream.DefaultSessionHeader || opts.RequestHeader != upstream.DefaultRequestHeader {
		t.Fatalf("nil 头名应解析成默认名，得到 %+v", opts)
	}
	if opts.Gzip || opts.GzipMinBytes != 1024 || opts.ReasoningFallback != upstream.ReasoningFallbackPromote {
		t.Fatalf("出站形状默认值不对: %+v", opts)
	}
}

// TestReplaceConfigKeepsRequestOptions（F35）：替换语义（JSON 编辑器整份提交）
// 必须把五个键原样落盘，重解析后不变形。
//
// 重点是两个头名的 ""：它是「这个头不发」的显式声明。落盘或重解析任一步把它
// 归一成默认名，关停开关就被静默打开了——而关停正是上游风控升级时的第一条缓解。
func TestReplaceConfigKeepsRequestOptions(t *testing.T) {
	path := t.TempDir() + "/config.json"
	if err := os.WriteFile(path, []byte(`{"api_key":"sk-test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	body := `{"api_key":"sk-test","upstream":{"session_header":"","request_header":"X-Foo",` +
		`"request_gzip":true,"request_gzip_min_bytes":4096,"reasoning_fallback":"error"}}`
	next, _, err := ReplaceConfig(path, []byte(body))
	if err != nil {
		t.Fatalf("ReplaceConfig: %v", err)
	}
	if next.Upstream.SessionHeader == nil || *next.Upstream.SessionHeader != "" {
		t.Fatalf("session_header 的空串被改了: %v", next.Upstream.SessionHeader)
	}
	if next.Upstream.RequestHeader == nil || *next.Upstream.RequestHeader != "X-Foo" {
		t.Fatalf("request_header 没落盘: %v", next.Upstream.RequestHeader)
	}
	if !next.Upstream.RequestGzip || next.Upstream.RequestGzipMinBytes != 4096 {
		t.Fatalf("gzip 设置没落盘: %+v", next.Upstream)
	}
	if next.Upstream.ReasoningFallback != upstream.ReasoningFallbackError {
		t.Fatalf("reasoning_fallback = %q, want error", next.Upstream.ReasoningFallback)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// 磁盘上必须是 ""（显式关掉），不能是 null（未配置），两者语义不同。
	if !strings.Contains(string(raw), `"session_header": ""`) && !strings.Contains(string(raw), `"session_header":""`) {
		t.Fatalf("落盘后 session_header 不是空串:\n%s", raw)
	}
	// 再从磁盘读一遍：applyDefaults 不能在重解析时把 "" 救回默认名。
	reread, err := ParseConfig(raw)
	if err != nil {
		t.Fatalf("重解析: %v", err)
	}
	if reread.Upstream.SessionHeader == nil || *reread.Upstream.SessionHeader != "" {
		t.Fatalf("重解析后空串被归一了: %v", reread.Upstream.SessionHeader)
	}
}

// TestHeaderNameTriState（F41）：头名三态的表驱动回归。
//
// 四行覆盖「未配置 / 显式关掉 / 改名 / JSON null」，断言的是**落盘后的解析结果**
// 与**实际发给上游的头名**两件事，因为这两件事以前被同一段 or 习惯混成一件。
func TestHeaderNameTriState(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantChain string // requestOptionsOf 之后的生效头名
		wantNil   bool   // 解析后是否仍是「未配置」
	}{
		{"absent", `{"api_key":"k"}`, upstream.DefaultSessionHeader, true},
		{"empty", `{"api_key":"k","upstream":{"session_header":""}}`, "", false},
		{"custom", `{"api_key":"k","upstream":{"session_header":"X-Foo"}}`, "X-Foo", false},
		{"null", `{"api_key":"k","upstream":{"session_header":null}}`, upstream.DefaultSessionHeader, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseConfig([]byte(tc.body))
			if err != nil {
				t.Fatalf("ParseConfig: %v", err)
			}
			if gotNil := cfg.Upstream.SessionHeader == nil; gotNil != tc.wantNil {
				t.Fatalf("SessionHeader 是否未配置 = %v, want %v (%v)", gotNil, tc.wantNil, cfg.Upstream.SessionHeader)
			}
			if got := headerNameOf(cfg.Upstream.SessionHeader, upstream.DefaultSessionHeader); got != tc.wantChain {
				t.Fatalf("生效头名 = %q, want %q", got, tc.wantChain)
			}
		})
	}
}

// TestOfficialShapeValidate：official_shape 写错值必须在 ParseConfig 阶段报错并
// 点出键名——静默回落成 off 会让「配了 http 却没生效」无从排查。
func TestOfficialShapeValidate(t *testing.T) {
	_, err := ParseConfig([]byte(`{"upstream":{"official_shape":"h1"}}`))
	if err == nil {
		t.Fatal("非法 official_shape 应当被拒绝")
	}
	if !strings.Contains(err.Error(), "upstream.official_shape") {
		t.Fatalf("错误信息应点出键名: %v", err)
	}
	// 合法档位要通过。
	cfg, err := ParseConfig([]byte(`{"upstream":{"official_shape":"full"}}`))
	if err != nil {
		t.Fatalf("official_shape=full 应当通过: %v", err)
	}
	if cfg.Upstream.OfficialShape != "full" {
		t.Fatalf("official_shape = %q, want full", cfg.Upstream.OfficialShape)
	}
}

// TestOfficialShapeEnvBypass：applyEnv 在 validate 之后执行，所以 env 注入的非法
// 值拦不住——这是预期行为。消费侧靠 upstream.ParseShape 把它降级成 off，本测试
// 锁住「配置层放行、消费层降级」这条分工。
func TestOfficialShapeEnvBypass(t *testing.T) {
	t.Setenv("XHX_UPSTREAM_OFFICIAL_SHAPE", "bogus")
	cfg, err := ParseConfig([]byte(`{"api_key":"sk-test"}`))
	if err != nil {
		t.Fatalf("env 非法值不该让 ParseConfig 失败（env 在 validate 之后）: %v", err)
	}
	if cfg.Upstream.OfficialShape != "bogus" {
		t.Fatalf("env 覆盖没生效: %q", cfg.Upstream.OfficialShape)
	}
	if got := requestOptionsOf(cfg).Shape; got != upstream.ShapeOff {
		t.Fatalf("消费侧应把非法档位降级为 off，得到 %q", got)
	}
}

// TestReplaceConfigKeepsShapeCapture：replace 模式（JSON 编辑器整份提交）下，
// 四个形状自检键必须原样落盘、重解析不变形。
//
// 注意 replace 是「已知键没提到就是删除」：面板编辑器提交的是整份配置、会带上
// 这四个键，本测试模拟的就是这条真实路径，防止它们被 applyDefaults 归一或丢失。
func TestReplaceConfigKeepsShapeCapture(t *testing.T) {
	path := t.TempDir() + "/config.json"
	cur := `{"api_key":"sk-test","upstream":{"official_shape":"http","shape_capture":true,` +
		`"shape_capture_file":"./data/wire/x.jsonl","shape_capture_body":true}}`
	if err := os.WriteFile(path, []byte(cur), 0o600); err != nil {
		t.Fatal(err)
	}
	// 面板整份提交：改 timeout，同时带上磁盘上已有的四个键。
	body := `{"api_key":"sk-test","upstream":{"timeout_seconds":30,"official_shape":"http",` +
		`"shape_capture":true,"shape_capture_file":"./data/wire/x.jsonl","shape_capture_body":true}}`
	next, _, err := ReplaceConfig(path, []byte(body))
	if err != nil {
		t.Fatalf("ReplaceConfig: %v", err)
	}
	if next.Upstream.OfficialShape != "http" {
		t.Fatalf("official_shape 丢了: %q", next.Upstream.OfficialShape)
	}
	if !next.Upstream.ShapeCapture {
		t.Fatal("shape_capture 丢了")
	}
	if next.Upstream.ShapeCaptureFile != "./data/wire/x.jsonl" {
		t.Fatalf("shape_capture_file 丢了: %q", next.Upstream.ShapeCaptureFile)
	}
	if !next.Upstream.ShapeCaptureBody {
		t.Fatal("shape_capture_body 丢了")
	}
	// 从磁盘回读：四个键仍要原样保留（不被 applyDefaults 归一）。
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	reread, err := ParseConfig(raw)
	if err != nil {
		t.Fatalf("重解析: %v", err)
	}
	if reread.Upstream.OfficialShape != "http" ||
		!reread.Upstream.ShapeCapture ||
		reread.Upstream.ShapeCaptureFile != "./data/wire/x.jsonl" ||
		!reread.Upstream.ShapeCaptureBody {
		t.Fatalf("落盘回读后四个键变形: %+v", reread.Upstream)
	}
}

// TestSaveConfigMergesShapeKeys：面板「表单」保存走的是 merge 语义（SaveConfig），
// 与 JSON 编辑器的 replace 不同——表单没提交的键必须留在磁盘上。
//
// 四个形状键在面板 CONFIG_SCHEMA 里都有字段，因此每次表单保存都会提交它们；
// 本测试锁住「提交值生效 + 其它键不动」，防止灰度开关被面板保存悄悄清回默认。
func TestSaveConfigMergesShapeKeys(t *testing.T) {
	path := t.TempDir() + "/config.json"
	cur := `{"api_key":"sk-test","upstream":{"request_gzip":true,"timeout_seconds":120,` +
		`"official_shape":"off","shape_capture":false,` +
		`"shape_capture_file":"./data/wire/x.jsonl","shape_capture_body":false}}`
	if err := os.WriteFile(path, []byte(cur), 0o600); err != nil {
		t.Fatal(err)
	}
	// 表单提交：灰度开到 http、打开自检落盘、正文仍关；不带 request_gzip / timeout_seconds。
	body := `{"api_key":"sk-test","upstream":{"official_shape":"http","shape_capture":true,` +
		`"shape_capture_file":"./data/wire/gateway/chat.jsonl","shape_capture_body":false}}`
	next, _, err := SaveConfig(path, []byte(body))
	if err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if next.Upstream.OfficialShape != "http" {
		t.Fatalf("official_shape 提交没生效: %q", next.Upstream.OfficialShape)
	}
	if !next.Upstream.ShapeCapture {
		t.Fatal("shape_capture 提交没生效")
	}
	if next.Upstream.ShapeCaptureFile != "./data/wire/gateway/chat.jsonl" {
		t.Fatalf("shape_capture_file = %q", next.Upstream.ShapeCaptureFile)
	}
	if next.Upstream.ShapeCaptureBody {
		t.Fatal("shape_capture_body 被意外打开（正文落盘默认必须关）")
	}
	// merge 语义：表单没提交的键必须原样留着。
	if !next.Upstream.RequestGzip {
		t.Fatal("表单未提交的 request_gzip 被清掉了")
	}
	if next.Upstream.TimeoutSeconds != 120 {
		t.Fatalf("表单未提交的 timeout_seconds 被改: %d", next.Upstream.TimeoutSeconds)
	}
	// 从磁盘回读，确认落盘内容同样成立。
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	reread, err := ParseConfig(raw)
	if err != nil {
		t.Fatalf("重解析: %v", err)
	}
	if reread.Upstream.OfficialShape != "http" || !reread.Upstream.ShapeCapture ||
		reread.Upstream.ShapeCaptureFile != "./data/wire/gateway/chat.jsonl" ||
		reread.Upstream.ShapeCaptureBody || !reread.Upstream.RequestGzip {
		t.Fatalf("落盘回读后状态不符: %+v", reread.Upstream)
	}
}

// ---------------------------------------------------------------------------
// 会话粘性容量 + 选号策略校验（契约 §5 P3）

// TestValidateRejectsUnknownPoolStrategy 守「拼错的策略名必须报错」。
//
// 旧实现对未知策略名静默回落轮转：面板写过的 least_in_flight、手写错的
// smooth_weight 都一样——配了「最少在途」却在跑轮转，日志里一个字都没有。
// D6 之后只有 least_in_flight 这一个历史别名还算合法，其余拼错必须拦在启动前。
func TestValidateRejectsUnknownPoolStrategy(t *testing.T) {
	_, err := ParseConfig([]byte(`{"listen":"127.0.0.1:1","pool":{"strategy":"smooth_weight"}}`))
	if err == nil {
		t.Fatal("未知选号策略应当报错（静默回落会让「配了没生效」无处可查）")
	}
	if !strings.Contains(err.Error(), "未知选号策略") {
		t.Fatalf("错误信息应说明是选号策略不认识: %v", err)
	}
	// 可取值列表要出现在错误里，否则用户只能去翻代码。
	if !strings.Contains(err.Error(), "smooth_weighted") {
		t.Fatalf("错误信息应列出可选规范值（含 smooth_weighted）: %v", err)
	}
}

// TestValidateAcceptsSmoothWeighted 守「规范值 + 三个历史别名都能解析」。
//
// 别名里有历史事实契约：旧面板真的写出过 least_in_flight / weighted / random，
// 把它们判错等于让升级即停机。空值走默认（round_robin），也不能报错。
func TestValidateAcceptsSmoothWeighted(t *testing.T) {
	for _, v := range []string{
		"smooth_weighted", "smooth", "swrr",
		"least_inflight", "least_in_flight", "least",
		"weighted", "random", "weighted_random",
		"",
	} {
		raw := fmt.Sprintf(`{"listen":"127.0.0.1:1","pool":{"strategy":%q}}`, v)
		if _, err := ParseConfig([]byte(raw)); err != nil {
			t.Fatalf("pool.strategy=%q 应当被接受: %v", v, err)
		}
	}
}

// TestSessionMaxBindingsDefaults 守「0 / 缺省 = 4096，显式值原样保留」。
func TestSessionMaxBindingsDefaults(t *testing.T) {
	// 默认值必须是同一个口径：配置默认与会话层回落值不许各写一个数字。
	if session.DefaultMaxBindings != 4096 {
		t.Fatalf("会话层默认容量 = %d，契约要求 4096", session.DefaultMaxBindings)
	}

	// 缺省：走 defaults()。
	cfg, err := ParseConfig([]byte(`{"listen":"127.0.0.1:1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SessionSticky.MaxBindings != session.DefaultMaxBindings {
		t.Fatalf("缺省 max_bindings = %d, want %d", cfg.SessionSticky.MaxBindings, session.DefaultMaxBindings)
	}

	// 显式 0 与缺省同义（0 = 默认，不是「关掉上限」）。
	cfg, err = ParseConfig([]byte(`{"listen":"127.0.0.1:1","session_sticky":{"max_bindings":0}}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SessionSticky.MaxBindings != 4096 {
		t.Fatalf("显式 0 应补成默认 4096，得到 %d", cfg.SessionSticky.MaxBindings)
	}

	// 显式正整数原样保留。
	cfg, err = ParseConfig([]byte(`{"listen":"127.0.0.1:1","session_sticky":{"max_bindings":1024}}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SessionSticky.MaxBindings != 1024 {
		t.Fatalf("显式 1024 被改写为 %d", cfg.SessionSticky.MaxBindings)
	}
}

// TestSessionMaxBindingsNegativeRejected 守 D12 的分层：配置层拒负。
//
// 若 applyDefaults 写成 <= 0，负数会在这里之前被补成 4096，这条断言就永远绿的
// ——它同时也守着「applyDefaults 只处理等零」这一行。
func TestSessionMaxBindingsNegativeRejected(t *testing.T) {
	_, err := ParseConfig([]byte(`{"listen":"127.0.0.1:1","session_sticky":{"max_bindings":-5}}`))
	if err == nil {
		t.Fatal("负的 max_bindings 必须报错（不能被 applyDefaults 吃成默认值）")
	}
	if !strings.Contains(err.Error(), "session_sticky.max_bindings") {
		t.Fatalf("错误信息应点出配置路径: %v", err)
	}
}

// TestKnownConfigKeysIncludeSessionMaxBindings 守 replaceMaps 的「已知子键」建模。
//
// knownSubKeys 按结构体 tag 反推：漏了 max_bindings，JSON 编辑器（整体覆盖语义）
// 就会把它当成「面板不管的未知键」原样保留，用户删掉它保存后它又冒出来。
func TestKnownConfigKeysIncludeSessionMaxBindings(t *testing.T) {
	if !knownTopKeys["session_sticky"] {
		t.Fatal("session_sticky 不在 knownTopKeys")
	}
	if !knownSubKeys["session_sticky"]["max_bindings"] {
		t.Fatal("session_sticky.max_bindings 不在 knownSubKeys，整体覆盖语义会保留它")
	}
}

// TestRestartRequiredIncludesSessionStickyFlags 守「改完要提示重启」。
//
// Router 的上限、enabled 与 prefix_affinity 都是装配期被捕获的：不列进来，
// 用户会以为保存成功就等于生效，而实际要重启。
func TestRestartRequiredIncludesSessionStickyFlags(t *testing.T) {
	set := map[string]bool{}
	for _, f := range restartRequiredFields(defaults()) {
		set[f] = true
	}
	for _, want := range []string{
		"session_sticky.max_bindings",
		"session_sticky.enabled",
		"session_sticky.prefix_affinity",
	} {
		if !set[want] {
			t.Fatalf("%s 应当在需重启清单里，实际 %v", want, set)
		}
	}
}

// TestChangedRestartFieldsDetectsSessionFlags 守「只报真的变了的」。
//
// 恒返回全量清单会让每次保存都弹一串提示，久了就被无视，真正要重启时反而错过。
func TestChangedRestartFieldsDetectsSessionFlags(t *testing.T) {
	a, err := ParseConfig([]byte(`{"listen":"127.0.0.1:1"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParseConfig([]byte(`{"listen":"127.0.0.1:1","session_sticky":{"enabled":false,"prefix_affinity":true,"max_bindings":16}}`))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, f := range changedRestartFields(a, b) {
		got[f] = true
	}
	for _, want := range []string{
		"session_sticky.max_bindings",
		"session_sticky.enabled",
		"session_sticky.prefix_affinity",
	} {
		if !got[want] {
			t.Fatalf("改 %s 应当提示重启，实际 %v", want, got)
		}
	}

	// 完全相同的一份配置不该报任何 session_sticky 项。
	got = map[string]bool{}
	for _, f := range changedRestartFields(b, b) {
		got[f] = true
	}
	for _, no := range []string{
		"session_sticky.max_bindings",
		"session_sticky.enabled",
		"session_sticky.prefix_affinity",
	} {
		if got[no] {
			t.Fatalf("配置未变却报了 %s", no)
		}
	}
}

// TestNormalizeConfiguredStrategy 守 D10 的唯一验收点：归一 + 回写。
//
// 装配段原来裸转换 `pool.Strategy(cfg.Pool.Strategy)`，历史值一个 case 都匹配不上、
// 双双落进 default 变轮转；这条测试断言的不只是返回值，还有 cfg.Pool.Strategy
// 被真的改写了——不回写，/status 与面板会继续显示旧值，两边长期不一致。
// 期望值一律写字面量，不用常量自我循环（那等于什么都没断言）。
func TestNormalizeConfiguredStrategy(t *testing.T) {
	cases := []struct{ in, want string }{
		{"weighted", "weighted_random"},
		{"random", "weighted_random"},
		{"least_in_flight", "least_inflight"},
		{"least", "least_inflight"},
		{"smooth", "smooth_weighted"},
		{"swrr", "smooth_weighted"},
		{"bogus", "round_robin"},
	}
	for _, c := range cases {
		cfg := &Config{}
		cfg.Pool.Strategy = c.in
		got := normalizeConfiguredStrategy(cfg)
		if string(got) != c.want {
			t.Fatalf("normalizeConfiguredStrategy(%q) = %q, want %q", c.in, string(got), c.want)
		}
		if cfg.Pool.Strategy != c.want {
			t.Fatalf("输入 %q 后 cfg.Pool.Strategy = %q, want %q（归一值必须回写）", c.in, cfg.Pool.Strategy, c.want)
		}
	}
}

// 到期积分四档加成的配置契约（2026-12-08 移植自 workbuddy2api）：
//   - 缺键时用 defaults() 的出厂值 12/8/5/3；
//   - 显式 0 必须原样保留（= 关闭该档），不能被「<=0 回落默认」救回来——
//     那正是「改了配置没反应」的最难查形态；
//   - 负值是手写错误，必须报错。
func TestDueWeightConfig(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Pool.DueWeight6H != 12 || cfg.Pool.DueWeight1D != 8 ||
		cfg.Pool.DueWeight3D != 5 || cfg.Pool.DueWeight7D != 3 {
		t.Fatalf("出厂到期档权重 = %+v，want 12/8/5/3", cfg.Pool)
	}

	cfg, err = ParseConfig([]byte(`{"pool":{"due_weight_6h":0,"due_weight_1d":0,"due_weight_3d":0,"due_weight_7d":0}}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Pool.DueWeight6H != 0 || cfg.Pool.DueWeight1D != 0 || cfg.Pool.DueWeight3D != 0 || cfg.Pool.DueWeight7D != 0 {
		t.Fatalf("显式 0 应当保留（关闭该档），得到 %+v", cfg.Pool)
	}

	if _, err := ParseConfig([]byte(`{"pool":{"due_weight_6h":-1}}`)); err == nil {
		t.Fatal("负的 due_weight_6h 应当报错")
	}
}

// 闲置补偿开关：缺键默认 5；显式 0 保留（关闭闲置补偿，只看积分到期）；负值报错。
func TestIdleWeightConfig(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Pool.IdleWeightMax != 5 {
		t.Fatalf("缺省 idle_weight_max=%v want 5", cfg.Pool.IdleWeightMax)
	}

	cfg, err = ParseConfig([]byte(`{"pool":{"idle_weight_max":0}}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Pool.IdleWeightMax != 0 {
		t.Fatalf("显式 0 应当保留（关闭闲置补偿），得到 %v", cfg.Pool.IdleWeightMax)
	}

	if _, err := ParseConfig([]byte(`{"pool":{"idle_weight_max":-1}}`)); err == nil {
		t.Fatal("负的 idle_weight_max 应当报错")
	}
}
