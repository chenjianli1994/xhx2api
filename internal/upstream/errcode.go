// errcode.go 负责业务码的提取与呈现。
//
// 上游把「为什么被拒」放在业务码里（如 429 的 200109「检测到异常调用或非官方
// 客户端访问」），文案本身会被各层包装、截断，码才是可归因的东西。码只用于
// 日志 / 面板 last_error / trace——公开错误体仍是固定四键，不回显上游原文。
package upstream

import (
	"errors"
	"strconv"
)

// CodeOf 提取上游业务码；没有码时返回 0。
//
// 覆盖三条错误通道：*Error（HTTP 层与外层包装）、*StreamError（流内错误帧，
// 经 AsError 或直接透传都可能）、*BusinessError（HTTP 200 但 code != 0）。
// 用 errors.As 而不是类型断言：上层常把错误再包一层（fmt.Errorf("...: %w")），
// 裸断言会静默返回 0，码就白采集了。
func CodeOf(err error) int {
	if err == nil {
		return 0
	}
	var se *StreamError
	if errors.As(err, &se) && se != nil {
		return se.BizCode
	}
	var be *BusinessError
	if errors.As(err, &be) && be != nil {
		return be.Code
	}
	var e *Error
	if errors.As(err, &e) && e != nil {
		return e.BizCode
	}
	return 0
}

// WithCode 在文案前加 "[<code>] "；code <= 0 时原样返回 msg。
//
// 码放前缀而不是尾巴：pool.release 按 rune 截尾（truncateText 200 字），放后面会
// 被长文案挤掉，面板 last_error 的 40 字符可见区也就看不到码了。
func WithCode(msg string, code int) string {
	if code <= 0 {
		return msg
	}
	return "[" + strconv.Itoa(code) + "] " + msg
}
