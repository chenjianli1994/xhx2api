package main

import (
	"fmt"
	"strings"

	"github.com/rsfree/xhx2api/internal/prompt"
)

// PromptSanitize 是 prompt.sanitize 段：出站指纹清洗的开关与增补表。
//
// Enabled 用指针而不是 bool：缺省要等于「开」。用 bool 的话老配置文件
// （根本没有这个键）会被解析成 false，升级后清洗静默失效——而清洗失效
// 恰恰就是被封号的那条路。
type PromptSanitize struct {
	Enabled       *bool       `json:"enabled"`
	ExtraFeatures []string    `json:"extra_features"`
	ExtraRewrites [][2]string `json:"extra_rewrites"`
}

// IsEnabled 缺省视为开，只有显式 false 才关。
func (s PromptSanitize) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

// Options 折成 prompt 包的参数。
func (s PromptSanitize) Options() prompt.SanitizeOptions {
	opts := prompt.SanitizeOptions{Enabled: s.IsEnabled()}
	for _, f := range s.ExtraFeatures {
		if f = strings.TrimSpace(f); f != "" {
			opts.ExtraFeatures = append(opts.ExtraFeatures, f)
		}
	}
	for _, rw := range s.ExtraRewrites {
		if strings.TrimSpace(rw[0]) != "" {
			opts.ExtraRewrites = append(opts.ExtraRewrites, rw)
		}
	}
	return opts
}

// PromptSanitizeOptions 是运行期取用入口（启动装配与热重载共用一个口径）。
func (c *Config) PromptSanitizeOptions() prompt.SanitizeOptions {
	return c.Prompt.Sanitize.Options()
}

// validateSanitize 拒绝自相矛盾的增补表。
//
// 为什么必须报错而不是静默丢弃：增补表是「上游又出了新特征词」时的唯一补救手段，
// 写错一个空串等于以为加上了、实际没有——比没加更危险。
func (c *Config) validateSanitize() error {
	for i, f := range c.Prompt.Sanitize.ExtraFeatures {
		if strings.TrimSpace(f) == "" {
			return fmt.Errorf("prompt.sanitize.extra_features[%d] 为空", i)
		}
	}
	for i, rw := range c.Prompt.Sanitize.ExtraRewrites {
		if strings.TrimSpace(rw[0]) == "" {
			return fmt.Errorf("prompt.sanitize.extra_rewrites[%d] 的匹配串为空", i)
		}
	}
	return nil
}
