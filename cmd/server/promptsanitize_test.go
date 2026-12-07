package main

import (
	"strings"
	"testing"
)

// 缺省 = 开。老配置文件里没有 prompt.sanitize 段，升级后清洗必须在跑——
// 否则「升了版本、以为修好了」，实际指纹还在往外发。
func TestPromptSanitizeDefaultsOn(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{"listen":":7867"}`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if !cfg.PromptSanitizeOptions().Enabled {
		t.Fatal("缺省应当是开")
	}
}

// 显式 false 必须被尊重（排障时要能临时关掉比对上游行为）。
func TestPromptSanitizeExplicitOff(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{"prompt":{"sanitize":{"enabled":false}}}`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if cfg.PromptSanitizeOptions().Enabled {
		t.Fatal("显式 false 没生效")
	}
}

// 增补表要能落到运行期参数里；两侧空白在折算阶段被裁掉。
func TestPromptSanitizeExtraTables(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{"prompt":{"sanitize":{
		"extra_features":[" Aider v "],
		"extra_rewrites":[["Aider v0.55","the CLI"]]
	}}}`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	opts := cfg.PromptSanitizeOptions()
	if len(opts.ExtraFeatures) != 1 || opts.ExtraFeatures[0] != "Aider v" {
		t.Fatalf("extra_features = %v", opts.ExtraFeatures)
	}
	if len(opts.ExtraRewrites) != 1 || opts.ExtraRewrites[0][0] != "Aider v0.55" {
		t.Fatalf("extra_rewrites = %v", opts.ExtraRewrites)
	}
}

// 空匹配串必须报错：增补表是「上游又出新词」时的唯一补救手段，
// 写错了以为加上、实际没有，比不加更危险。
func TestPromptSanitizeRejectsEmptyMatch(t *testing.T) {
	_, err := ParseConfig([]byte(`{"prompt":{"sanitize":{"extra_features":["  "]}}}`))
	if err == nil {
		t.Fatal("空特征词应当报错")
	}
	if !strings.Contains(err.Error(), "extra_features") {
		t.Fatalf("错误信息应点出字段: %v", err)
	}
}
