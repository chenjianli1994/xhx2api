package upstream

// RequestOptions 是出站请求形状开关（热更新，单一真源）。
//
// 为什么这些开关不放 livecfg.Snapshot：snapshot 是整体替换语义，每加一个字段
// 就要在装配处同时赋值并置「已设置」标志，漏一处即静默丢失；而这里的读者全部
// 在本包内（do/doJSON/ChatStreamMeta/postImage）与 server 的 getter。
type RequestOptions struct {
	// SessionHeader 是已解析的会话 id 头名；空串 = 明确不发（关停态）。
	SessionHeader string
	// RequestHeader 是已解析的请求 id 头名；空串 = 明确不发（关停态）。
	RequestHeader string
	// Gzip 打开后才压缩对话请求体；默认 false。
	//
	// 默认关的理由：参考结论是「压缩本身即『非官方客户端』信号」，当前账号
	// 正因 200109 掉线，任何新增出站形状差异一律先关、后灰度。
	Gzip bool
	// GzipMinBytes 是压缩阈值；<=0 归一为 defaultGzipMinBytes。
	GzipMinBytes int
	// ReasoningFallback 是「正文空、思考非空」时的兜底：promote | error。
	ReasoningFallback string
	// Shape 是对话路径出站形状档位：off（默认）/ http / full。
	//
	// 放在这里而不是 ChatMeta：档位是运维决定（热更新、可回滚），一旦允许按
	// 请求覆盖，同一次重试里就会出现两套头，反而更像「换脸」。
	Shape Shape
}

const (
	// DefaultSessionHeader 是未配置时的会话 id 头名。
	DefaultSessionHeader = "X-Session-Id"
	// DefaultRequestHeader 是未配置时的请求 id 头名。
	DefaultRequestHeader = "X-Request-Id"

	defaultGzipMinBytes = 1024

	// ReasoningFallbackPromote 把思考原文当正文补发。
	ReasoningFallbackPromote = "promote"
	// ReasoningFallbackError 保持 reasoning_exhausted 错误。
	ReasoningFallbackError = "error"
)

// normalized 只归一 GzipMinBytes、ReasoningFallback 与 Shape。
//
// 严禁把 SessionHeader/RequestHeader 的空串救成默认值——空串是「运维故意关掉」
// 的唯一载体（*string 配置里 "" 与 nil 语义不同），救回来等于让关停开关永久失效。
// 默认头名由配置侧的 requestOptionsOf 解析一次，这里只承载解析结果。
func (o RequestOptions) normalized() RequestOptions {
	if o.GzipMinBytes <= 0 {
		o.GzipMinBytes = defaultGzipMinBytes
	}
	switch o.ReasoningFallback {
	case ReasoningFallbackPromote, ReasoningFallbackError:
	default:
		o.ReasoningFallback = ReasoningFallbackPromote
	}
	// 零值 "" 不是合法档位，兜成 off：否则 EffectiveShape 会返回一个两边 if 都不
	// 命中的值，出站既不加官方头也不明确关停。
	if !o.Shape.Valid() {
		o.Shape = ShapeOff
	}
	return o
}

// SetRequestOptions 热更新出站形状开关，幂等。
func (c *Client) SetRequestOptions(o RequestOptions) {
	o = o.normalized()
	c.optMu.Lock()
	c.opts = o
	c.optMu.Unlock()
	// 换档是人的决定：旧账号级降级是上一档留下的判断，留着会让新档在那些账号上
	// 静默失效，运维以为切了档其实没有。
	c.ResetShapeDegrade()
}

// RequestOpts 是读侧唯一入口。
func (c *Client) RequestOpts() RequestOptions {
	c.optMu.RLock()
	defer c.optMu.RUnlock()
	return c.opts
}

// PromoteReasoning 报告是否把「思考原文」当正文补发。
func (c *Client) PromoteReasoning() bool {
	return c.RequestOpts().ReasoningFallback == ReasoningFallbackPromote
}
