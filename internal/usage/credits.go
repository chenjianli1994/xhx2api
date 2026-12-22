// credits.go 积分估算：倍率解析 + 按 token 折算。
//
// 上游不给「token → 积分」的换算表，只在账单里给结果。口径见 docs/方案/模型与计费.md：
// 2026-12-22 受控实测（x0.5 模型、25,604 输入 + 156 输出、账单 −3 分）反推 x1 约为
// 0.25 分/千 token；每个请求最低扣 1 分。估算值只用于「每日积分趋势」与账号权重分档，
// 面板上一律带「≈」，不要拿它对账。
package usage

import (
	"strconv"
	"strings"
)

// RatePerKTokenX1 是 x1 倍率下每千 token 的积分单价。
const RatePerKTokenX1 = 0.25

// MinCreditsPerRequest 是上游的每请求最低扣费。
//
// 2026-12-08 按账单实测（`bills?type=all` 99 条消费行：96 条 1 分、2 条 2 分、1 条 8
// 分，无 0 分）确认下限是 **1 分**。10 月底那次实测到的「最低 2 分」已不再成立——
// 上游改过口径，且当前默认模型 `sn-deepseek-v4-1-flash-1017` 倍率 x0.25，短对话折算
// 后不足 1 分，所以 1 分是常态而不是异常。
const MinCreditsPerRequest = 1.0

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
