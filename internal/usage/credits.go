// credits.go 积分估算：倍率解析 + 按 token 折算。
//
// 上游不给「token → 积分」的换算表，只在账单里给结果。这里用的口径是 2026-10-27~11-02
// 受控实测拟合出来的（见 docs/方案/模型与计费.md）：x1 倍率约 0.5 分/千 token，
// 且每个请求最低扣 2 分（16 token 也扣 2）。估算值只用于「每日积分趋势」与账号权重
// 分档，面板上一律带「≈」，不要拿它对账。
package usage

import (
	"strconv"
	"strings"
)

// RatePerKTokenX1 是 x1 倍率下每千 token 的积分单价。
const RatePerKTokenX1 = 0.5

// MinCreditsPerRequest 是上游的每请求最低扣费。
const MinCreditsPerRequest = 2.0

// MultiplierOf 解析上游目录里的倍率字符串（"x1" / "x0.75" / "x0" / ""）。
//
// 解析不出来时返回 1（按 x1 估），返回 0 表示限免（不扣分）。
func MultiplierOf(credits string) float64 {
	s := strings.TrimSpace(strings.ToLower(credits))
	s = strings.TrimPrefix(s, "x")
	if s == "" {
		return 1
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 {
		return 1
	}
	return v
}

// EstimateCredits 按倍率与总 token 估算一次请求的积分消耗（两位小数）。
//
// mult<=0 视为免费模型，返回 0；否则取「token 折算」与「每请求下限」的较大者。
func EstimateCredits(mult float64, totalTokens int64) float64 {
	if mult <= 0 {
		return 0
	}
	c := float64(totalTokens) / 1000 * RatePerKTokenX1 * mult
	if c < MinCreditsPerRequest {
		c = MinCreditsPerRequest
	}
	return Round2(c)
}
