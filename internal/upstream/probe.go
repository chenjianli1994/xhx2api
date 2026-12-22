package upstream

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

// 连通性探测的五种结论。口径抄自参考项目 credcheck：只有上游**明确**拒绝
// 才算掉线，网络超时 / 代理故障 / 5xx 一律是 unknown——把一次抖动写成
// 「掉线」，用户会去重新登录一个本来还能用的号。
const (
	ProbeOK       = "ok"       // 上游认账（模型探测时：真的出了一帧 finish_reason）
	ProbeDead     = "dead"     // 凭证被明确拒绝（401 / token revoked）
	ProbeLimited  = "limited"  // 凭证有效但账号被限流/封禁（429 / 200109）
	ProbeRejected = "rejected" // 凭证没问题，但上游拒绝这次请求（400：模型名/参数不对）
	ProbeUnknown  = "unknown"  // 没测准：超时、代理、5xx
)

// ProbeResult 是「测连通」的一次性结果。字段大多可空——探测只做一次
// user_info 请求，拿不到的资料就该是空的，而不是编一个默认值。
type ProbeResult struct {
	UID         string `json:"uid"`
	Nickname    string `json:"nickname,omitempty"`
	State       string `json:"state"`
	Message     string `json:"message,omitempty"`
	LatencyMS   int64  `json:"latency_ms"`
	DeviceState string `json:"device_state,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
	// 以下只在模型探测里填：模型名（上游回显或本次请求用的）、
	// 首帧到达耗时、正文前几十字。凭证探测不碰对话，故为空。
	Model        string `json:"model,omitempty"`
	FirstTokenMS int64  `json:"first_token_ms,omitempty"`
	Reply        string `json:"reply,omitempty"`
}

// ProbeAccount 用一个 user_info 请求验证「这张凭证现在还认不认」。
//
// 为什么不复用 GetUserInfo：那个接口在 user_info 失败时会**退回 JWT claims**，
// 于是 token 已被吊销也能返回成功——用来做导入兜底是对的，用来测连通等于
// 永远显示「正常」。这里直接打上游，失败就是失败。
//
// 代价是一次 GET（实测 0.3–1 秒），所以不放进列表轮询，只在用户点「测连通」时跑。
func (c *Client) ProbeAccount(ctx context.Context, a *auth.Auth) ProbeResult {
	res := ProbeResult{State: ProbeUnknown}
	if a == nil {
		res.Message = "账号不存在"
		return res
	}
	res.UID = a.UID

	start := time.Now()
	prof, err := c.UserProfile(ctx, a)
	// IAM 票需要先 confirm 才能读资料；不补这一步，一个健康的号会被测成掉线。
	// 与 GetUserInfo 同口径，只重试一次。
	if err != nil && isIAMConfirmRequired(err) {
		if cerr := c.ConfirmIAM(ctx, a.JWT()); cerr == nil {
			prof, err = c.UserProfile(ctx, a)
		}
	}
	res.LatencyMS = time.Since(start).Milliseconds()

	if err == nil {
		res.State = ProbeOK
		res.DeviceState = prof.DeviceState
		if !prof.CreatedAt.IsZero() {
			res.CreatedAt = prof.CreatedAt.Format(time.RFC3339)
		}
		// 昵称不在 UserProfile 里（它只回注册时间与设备态）；探测不额外多打一次
		// user_info，列表本来就有昵称。
		return res
	}

	res.State = probeState(err)
	res.Message = truncateMsg(err.Error(), 300)
	return res
}

// probeState 把错误折成五档。拆出来是为了能单测——探测的判据不能被
// 「某个错误恰好长什么样」这种偶然事实改变。
func probeState(err error) string {
	if err == nil {
		return ProbeOK
	}
	var ue *Error
	if errors.As(err, &ue) {
		switch ue.Kind {
		case ErrSessionDead:
			return ProbeDead
		case ErrSoftRate, ErrPlanLimit, ErrAccountLocked:
			// 429 / 200109 / 额度不足：凭证是好的，账号暂时不能用。
			return ProbeLimited
		case ErrClient:
			// 400 一类：请求本身被拒（模型名不存在、参数越界）。凭证没坏，
			// 但也绝不是「正常」——单独一档，免得用户以为号出问题。
			if ue.Status == http.StatusBadRequest || ue.Status == http.StatusUnprocessableEntity {
				return ProbeRejected
			}
		}
		// 5xx、502/504、404 都不足以判断凭证状态。
		return ProbeUnknown
	}
	// 非分类错误：拨号失败、DNS、context deadline 等，一律 unknown。
	return ProbeUnknown
}

// ProbeModel 用一次最小对话验证「这张凭证 + 这个模型」能不能真的出内容。
//
// 与 ProbeAccount 的分工：user_info 只证明凭证有效——对话域被限流（429/200109）
// 时它照样 200；只有真的发一次 chat 才知道模型通不通。这就是参考项目
// verify-credentials 那一档（模型目录 + 一次对话）。
//
// max_tokens 只给 16：探测不该烧额度；思考型模型可能把 16 全用在思考上、
// 正文为空，只要拿到 finish_reason 就算通——能不能出正文是另一回事，
// 不能用「回复为空」判模型不可用。
func (c *Client) ProbeModel(ctx context.Context, a *auth.Auth, model string) ProbeResult {
	res := ProbeResult{State: ProbeUnknown, Model: model}
	if a == nil {
		res.Message = "账号不存在"
		return res
	}
	res.UID = a.UID
	model = strings.TrimSpace(model)
	if model == "" {
		res.Message = "没有指定模型"
		return res
	}
	body, err := json.Marshal(map[string]any{
		"model":      model,
		"messages":   []map[string]string{{"role": "user", "content": "ping"}},
		"max_tokens": 16,
		"stream":     true,
	})
	if err != nil {
		res.Message = "序列化探测请求失败"
		return res
	}
	// 探测走的是真实对话，所以「形状档位」也可能是失败的成因：官方形状档一旦
	// 被上游按异常调用拒掉（429/200109），面板只会看到「账号被限」并把号记成
	// 掉线（accounttest 的 SessionDead++）。把档位打进日志，形状问题与账号问题
	// 才分得开。只在失败时打：成功的探测每次都写日志会把面板日志刷满。
	logFail := func(state, detail string) {
		log.Printf("WARN: [probe] model uid=%s model=%s shape=%s state=%s: %s",
			a.UID, model, c.OfficialShape(), state, detail)
	}

	start := time.Now()
	rc, _, _, err := c.ChatStream(ctx, a, body, "连通性测试")
	if err != nil {
		res.LatencyMS = time.Since(start).Milliseconds()
		res.State = probeState(err)
		res.Message = truncateMsg(err.Error(), 300)
		logFail(res.State, res.Message)
		return res
	}
	defer rc.Close()

	// 只读到 finish_reason 就收工：后面可能还有 [DONE] 与用量帧，与「通不通」无关。
	scan := bufio.NewScanner(rc)
	scan.Buffer(make([]byte, 0, 64<<10), 1<<20)
	firstMS, done := int64(0), false
	var reply strings.Builder
	for scan.Scan() {
		line := scan.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			break
		}
		if firstMS == 0 {
			firstMS = time.Since(start).Milliseconds()
		}
		var frame struct {
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(data), &frame) != nil {
			continue
		}
		if frame.Model != "" && res.Model == model {
			res.Model = frame.Model // 上游可能回显规范 id（带日期后缀）
		}
		for _, ch := range frame.Choices {
			if ch.Delta.Content != "" && reply.Len() < 200 {
				reply.WriteString(ch.Delta.Content)
			}
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				done = true
			}
		}
		if done {
			break
		}
	}

	res.LatencyMS = time.Since(start).Milliseconds()
	res.FirstTokenMS = firstMS
	if done {
		res.State = ProbeOK
		res.Reply = truncateMsg(reply.String(), 80)
		return res
	}
	// 200 却没给 finish_reason：流被截断，不能当成功。
	res.State = ProbeUnknown
	if err := scan.Err(); err != nil {
		res.Message = truncateMsg("读响应失败: "+err.Error(), 300)
	} else {
		res.Message = "上游已回但未给 finish_reason（流被截断）"
	}
	logFail(res.State, res.Message)
	return res
}

// truncateMsg 按**字符**截断，不能按字节——上游报文里常有中文，
// 按字节切会把 UTF-8 截成 `E3 80 3F` 这种坏字节，面板 JSON 直接报错。
func truncateMsg(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
