package upstream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
)

// sessionIDKey 是 ctx 上「会话键」的私有键类型（避免和别的包撞键）。
type sessionIDKey struct{}

// WithSessionID 把会话键挂到 ctx 上，供出站 id 头使用。
//
// 空串等价于不挂：头就不发。空值头本身就是一个反常特征，而「整个账号一条会话」
// 这种降级派生会掩盖真实会话边界，所以宁可缺头也不发空值。
// 重复调用以最后一次为准（空串同样覆盖之前的值）。
func WithSessionID(ctx context.Context, sessionKey string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, sessionIDKey{}, sessionKey)
}

// sessionIDFrom 取 ctx 上的会话键（未挂返回 ""）。
func sessionIDFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	key, _ := ctx.Value(sessionIDKey{}).(string)
	return key
}

// DeriveSessionUUID 把 (账号, 会话键) 折叠成确定性 UUIDv4 形态字符串。
//
// 无时间、无随机、无进程态：同一入参在任意进程、任意重启后恒等值。
// uid 或 sessionKey 任一为 "" 时返回 ""（调用方据此不发送该头）。
func DeriveSessionUUID(accountUID, sessionKey string) string {
	return sessionUUID(accountUID, sessionKey)
}

// sessionUUID 是 DeriveSessionUUID 的内部实现（契约签名）。
func sessionUUID(uid, sessionKey string) string {
	if uid == "" || sessionKey == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(uid + "|" + sessionKey))
	b := sum[:16]
	// 置成 v4 形态：v5 的 version 半字节固定为 5，和真机客户端的随机 v4 可区分；
	// 置位法产出的串在统计上与随机 UUID 不可区分。
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// applyTraceHeaders 按 opt 补出站 id 头；已存在的同名头不覆盖。
//
// 不覆盖是硬规则：device.go 的 BindDevice 把 X-Request-Id 设成新设备 UUID，
// 那是设备绑定的幂等语义载体；用每请求随机值盖掉它等于「每次绑定都是一台新机器」。
// 同理，会话头也只在缺失时补。
//
// 只补头、不塞 body：body 的任何新增字段都会同时污染会话粘性、请求归档与
// 上游严格校验面（实测多一个未知字段就 500）。
func applyTraceHeaders(req *http.Request, ctx context.Context, opt RequestOptions) {
	if req == nil {
		return
	}
	if name := opt.RequestHeader; name != "" && req.Header.Get(name) == "" {
		// 每请求一个，不复用、不派生、不落盘：按会话固定请求 id 会让上游看到
		// 同一个 id 反复出现，反而制造重放特征。稳定性只由会话头承担。
		if id := newClientDeviceID(); id != "" {
			req.Header.Set(name, id)
		}
	}
	name := opt.SessionHeader
	if name == "" {
		return
	}
	key := sessionIDFrom(ctx)
	uid := accountUID(ctx)
	if key == "" || uid == "" {
		return
	}
	if req.Header.Get(name) != "" {
		return
	}
	if id := sessionUUID(uid, key); id != "" {
		req.Header.Set(name, id)
	}
}
