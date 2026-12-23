// claim.go 是「用官方客户端完成当日每日积分领取」的总流程。
//
// 顺序不可调换（每一步都是踩出来的）：
//
//	关客户端 → 写 auth.json → 带 --remote-debugging-port 启动 → 等页面 →
//	点页面上的「领取积分」→ 用服务端余额确认到底有没有到账
//
// 先关再写：客户端退出时会把内存里的旧 token 回写 auth.json，先写就被覆盖。
// 带端口启动：客户端默认不开 CDP，必须自己带参数起。
//
// 为什么最后一步改成查服务端余额：2026-12-09 实测发现点完按钮后客户端可能弹
// 阿里云滑块、按钮变「领取中」且尺寸归零，看上去「按钮消失了」但一分没到账。
// 拿界面当成功依据会误报，只有 daily_points 真的涨了才算领到。
package clientclaim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

// 领取结果的状态取值。
const (
	StatusClaimed = "claimed" // 服务端余额确认到账
	StatusNothing = "nothing" // 页面上没有可点的领取按钮（今天已领过或当前不可领）
	StatusStuck   = "stuck"   // 点了按钮但没拿到到账确认（多半卡在人机验证）
)

// DefaultAPIBase 是查余额用的上游地址，e2e 时可覆盖成假上游。
const DefaultAPIBase = "https://xiaohuanxiong.com"

// Result 是 ClaimDaily 的结果，字段都直接给面板/日志用。
type Result struct {
	Status   string        `json:"status"`
	Exe      string        `json:"client_path,omitempty"`
	Port     int           `json:"debug_port,omitempty"`
	Killed   int           `json:"killed"`
	Backup   string        `json:"backup,omitempty"`
	AuthFile string        `json:"auth_file,omitempty"`
	Detail   string        `json:"detail,omitempty"`
	Elapsed  time.Duration `json:"-"`
}

// Options 控制 ClaimDaily 的行为，零值即默认。
type Options struct {
	ExePath       string        // 客户端可执行路径，空则从运行进程反查
	Port          int           // CDP 端口，0 则自动挑一个空闲的
	APIBase       string        // 查余额的上游基址，空则用 DefaultAPIBase
	StartTimeout  time.Duration // 等客户端页面就绪的上限，默认 50s
	ButtonTimeout time.Duration // 等「领取积分」按钮渲染出来的上限，默认 60s（冷启动首屏要拉账号信息）
	ClaimTimeout  time.Duration // 点击后确认到账的上限，默认 60s
	Logf          func(format string, args ...any)
}

func (o *Options) normalize() {
	if o.StartTimeout <= 0 {
		o.StartTimeout = 50 * time.Second
	}
	if o.ButtonTimeout <= 0 {
		o.ButtonTimeout = 60 * time.Second
	}
	if o.ClaimTimeout <= 0 {
		o.ClaimTimeout = 60 * time.Second
	}
	if o.APIBase == "" {
		o.APIBase = DefaultAPIBase
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
}

// ClaimDaily 用官方客户端替一个账号领当日每日积分。
//
// 注意：它必然重启客户端，并把重启后的客户端留在「当前登录 = 这个账号」的
// 状态上。调用方要清楚这是「切号 + 领取」二合一，不是无副作用的查询。
// claimMu 保证「同一时刻只有一个账号在动客户端」。
//
// 客户端是单实例进程、登录态是单个 auth.json：两个账号并发领分会各自
// Stop/写凭证/Start 一遍，后写的覆盖先写的，点击甚至可能点在别人的账号上。
// 锁放在包里而不是调用方，是因为有两条独立入口——定时/全部签到走
// scheduler.claimViaClient，面板单号签到走 p.accountCheckin 直接调本函数，
// 只锁其中一条等于没锁（2026-12-11 补）。
var claimMu sync.Mutex

// ClaimDaily 串行执行一次客户端领分，见 claimDailyLocked 的顺序说明。
func ClaimDaily(ctx context.Context, d auth.Data, opt Options) (Result, error) {
	claimMu.Lock()
	defer claimMu.Unlock()
	return claimDailyLocked(ctx, d, opt)
}

func claimDailyLocked(ctx context.Context, d auth.Data, opt Options) (Result, error) {
	start := time.Now()
	opt.normalize()
	res := Result{Killed: 0}

	exe, err := ResolveExe(opt.ExePath)
	if err != nil {
		return res, err
	}
	res.Exe = exe

	payload, err := MarshalAuth(d)
	if err != nil {
		return res, err
	}
	authPath, err := ResolveAuthPath()
	if err != nil {
		return res, err
	}
	res.AuthFile = authPath

	// 1) 先关客户端（它在退出时会回写 auth.json）
	if killed, kerr := Stop(exe); kerr == nil {
		res.Killed = killed
	} else {
		opt.Logf("停止客户端失败（继续尝试）: %v", kerr)
	}

	// 2) 写登录态
	backup, werr := WriteAuthFile(authPath, payload)
	if werr != nil {
		return res, werr
	}
	res.Backup = backup

	// 3) 带调试端口启动
	port, perr := pickPort(opt.Port)
	if perr != nil {
		return res, perr
	}
	res.Port = port
	if err := Start(exe, fmt.Sprintf("--remote-debugging-port=%d", port)); err != nil {
		return res, err
	}

	// 4) 等页面
	wsURL, err := waitShellPage(port, opt.StartTimeout)
	if err != nil {
		return res, err
	}
	conn, err := dialCDP(wsURL)
	if err != nil {
		return res, err
	}
	defer conn.Close()
	if ferr := conn.enableFocusEmulation(); ferr != nil {
		opt.Logf("开启输入焦点仿真失败（点击与拖滑块可能变慢）: %v", ferr)
	}

	// 5) 等「领取积分」按钮出现（页面还要异步拉一次 setting_info，冷启动更慢）。
	// 等待期间顺手查服务端状态：已经领过的号不必等满超时，3-5 秒就能给结论。
	btnDeadline := time.Now().Add(opt.ButtonTimeout)
	var rect, lastStatus string
	for time.Now().Before(btnDeadline) {
		cur, eerr := conn.evalString(claimButtonJS)
		if eerr != nil {
			return res, eerr
		}
		if strings.TrimSpace(cur) != "" {
			rect = cur
			break
		}
		if st, serr := claimStatus(ctx, opt.APIBase, d.AccessToken); serr == nil {
			lastStatus = st
			if strings.EqualFold(st, "claimed") {
				res.Status = StatusClaimed
				res.Detail = "今日每日积分已领取（服务端状态为 claimed）"
				res.Elapsed = time.Since(start)
				return res, nil
			}
		}
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case <-time.After(1000 * time.Millisecond):
		}
	}
	if rect == "" {
		// 没有按钮有两种完全不同的原因：今天已经领过，或者当前账号不可领。
		// 只报「没有按钮」会让人误以为没签到，所以再问一次服务端的领取状态。
		if strings.EqualFold(lastStatus, "claimed") {
			res.Status = StatusClaimed
			res.Detail = "今日每日积分已领取（客户端页面已无「领取积分」按钮）"
		} else {
			res.Status = StatusNothing
			res.Detail = "客户端页面上没有「领取积分」按钮：今天可能已经领过，或当前账号不在可领状态"
		}
		res.Elapsed = time.Since(start)
		return res, nil
	}

	// 点击前先记一次余额基线，之后只认它涨没涨
	before, berr := dailyPoints(ctx, opt.APIBase, d.AccessToken)
	baselineOK := berr == nil
	if !baselineOK {
		opt.Logf("领取前查余额失败，只能用界面状态兜底判断: %v", berr)
	}

	// 6) 点它。上游不是每次都放行：有的号直接到账，有的号会弹
	// aliyunCaptcha-window-popup 要滑块。弹窗一出现，按钮就变「领取中」且尺寸归零，
	// 页面看着像「按钮消失了」，其实一分都没领到。
	//
	// 实测（2026-12-09）：弹一次滑块后把弹窗关掉、再点一次，往往就无感直通了
	// （PoC 第一次弹滑块、删掉重试即出票并到账）。所以这里做成有限重试：每次被
	// 拦都关窗重点，最多 3 次——不要一次失败就放弃，那正是「有时候验证过不了」的来源。
	//
	// 2026-12-14 起多了一步：拦下的第一反应是自动把滑块拖过去（solveCaptchaSlider）。
	// 实测拖过去就能出票到账，只有拖不过（阿里云判失败、滑块复位）才关窗重试。
	const claimClickAttempts = 3
	captchaBlocked := 0
	missed := 0
	for attempt := 1; attempt <= claimClickAttempts; attempt++ {
		// 重试时按钮通常已在页面上，不必再等满 60 秒——否则 3 轮最坏会顶穿面板 200s 超时。
		btnTimeout := opt.ButtonTimeout
		if attempt > 1 {
			btnTimeout = 20 * time.Second
		}
		rect, werr := waitStableButton(ctx, conn, btnTimeout)
		if werr != nil {
			return res, werr
		}
		if strings.TrimSpace(rect) == "" {
			// 第一次就找不到按钮 = 今天确实没有可领的；重试阶段找不到 = 已经领到或页面已变。
			if attempt == 1 {
				res.Status = StatusNothing
				res.Detail = "客户端页面上没有「领取积分」按钮：今天可能已经领过，或这个号没有领取资格"
				res.Elapsed = time.Since(start)
				return res, nil
			}
			break
		}
		pt, perr := parseClaimButton(rect)
		if perr != nil {
			return res, perr
		}
		if !pt.Hit {
			// 坐标点不可用：被弹窗 / 活动卡片盖住。先试着关掉遮挡物（只认
			// 「我知道了 / 跳过」这类关闭文案，不碰业务按钮），关掉后重新定位。
			// 关不掉的也不报错——clickClaimButton 会改用元素 click，它不受遮挡影响，
			// 而按坐标硬点正是「点到下面那个活动去」的原因。
			if closed := conn.dismissPopup(); closed != "" {
				opt.Logf("「领取积分」被 %s 盖住，已关闭弹窗（%s），重新定位", blockerName(pt.Blocker), closed)
				rect, werr = waitStableButton(ctx, conn, 15*time.Second)
				if werr != nil {
					return res, werr
				}
				if strings.TrimSpace(rect) == "" {
					break
				}
				if pt, perr = parseClaimButton(rect); perr != nil {
					return res, perr
				}
			}
		}
		clicked, cerr := clickClaimButton(ctx, conn, &opt, pt)
		if cerr != nil {
			return res, cerr
		}
		if !clicked {
			missed++
			// 落空：按钮被活动卡片挤走、或被别的东西盖住。重取坐标再试，
			// 但绝不无限重复——每次点击都可能撞上 claim_busy。
			if attempt < claimClickAttempts {
				opt.Logf("点击后 1.4 秒页面没有任何反应，判定这一下没点到「领取积分」（第 %d 次），重新定位", missed)
				select {
				case <-ctx.Done():
					return res, ctx.Err()
				case <-time.After(300 * time.Millisecond):
				}
				continue
			}
			res.Status = StatusStuck
			res.Detail = "点了「领取积分」但页面始终没进入领取态（按钮位置可能被活动页挤走），请到客户端手动点一次"
			res.Elapsed = time.Since(start)
			return res, nil
		}
		if attempt > 1 {
			opt.Logf("第 %d 次点击「领取积分」（上一次被拦下或落空）", attempt)
		}

		// 7) 等结果：服务端的领取状态与每日积分余额是最硬的证据，界面只用来
		// 判断「这次是不是被验证码挡住了」。
		blocked, done := waitClaimResult(ctx, conn, &opt, d, before, baselineOK, start, &res)
		if done {
			return res, nil
		}
		if blocked {
			// 弹窗出现了：先自己把滑块拖过去（2026-12-14 起不再是「只能人工拖」）。
			// 拖过之后弹窗关闭、按钮回到「领取中」，领取还在跑，所以要继续等结果，
			// 绝不能把这一次当成失败再点一遍——重复点击会撞上游 claim_busy。
			solved, serr := conn.solveCaptchaSlider()
			if serr != nil {
				opt.Logf("自动拖滑块出错: %v", serr)
			}
			if solved {
				opt.Logf("第 %d 次点击弹出阿里云滑块，已自动拖动通过，继续等到账", attempt)
				blocked, done = waitClaimResult(ctx, conn, &opt, d, before, baselineOK, start, &res)
				if done {
					return res, nil
				}
				if !blocked {
					break
				}
			} else if serr == nil {
				opt.Logf("第 %d 次点击弹出阿里云滑块，自动拖动没通过", attempt)
			}
		}
		if !blocked {
			// 没弹验证码、也没等到到账：说明不是「验证过不了」，而是别的原因（网络慢、
			// 上游处理中）。这时候绝不能重复点击——上游对同一 claim_token 的并发会回
			// 503 1000208 claim_busy，越点越糟。直接收手，交给下面的 stuck 文案。
			break
		}
		captchaBlocked++
		if derr := conn.dismissCaptcha(); derr != nil {
			opt.Logf("关闭人机验证弹窗失败: %v", derr)
		} else {
			opt.Logf("第 %d 次点击被阿里云人机验证拦下（自动拖动未通过），弹窗已关闭，稍后重试", attempt)
		}
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case <-time.After(time.Duration(700+attempt*300) * time.Millisecond):
		}
	}

	res.Elapsed = time.Since(start)
	if captchaBlocked > 0 {
		res.Status = StatusStuck
		res.Detail = fmt.Sprintf("连续 %d 次点击都弹出阿里云人机验证（滑块），自动拖动未通过；请到客户端手动拖一次滑块完成领取", captchaBlocked)
	} else if missed > 0 {
		res.Status = StatusStuck
		res.Detail = fmt.Sprintf("连续 %d 次点击都没打到「领取积分」上（按钮位置在等待期间被挤走），请到客户端手动点一次", missed)
	} else {
		res.Status = StatusStuck
		res.Detail = fmt.Sprintf("已点击「领取积分」，但 %d 秒内没查到每日积分到账，请到客户端确认", int(opt.ClaimTimeout.Seconds()))
	}
	return res, nil
}

// waitClaimResult 点完一次后等结果。返回 (这次是否被人机验证挡住, 是否已出结论)；
// 已出结论时把 Status/Detail/Elapsed 直接写进 res。没出结论且 blocked=true 时，
// 上层负责关窗重点——「重新领取」+ 验证码弹窗就是这次没通过的信号。
func waitClaimResult(ctx context.Context, conn *cdpConn, opt *Options, d auth.Data, before float64, baselineOK bool, start time.Time, res *Result) (blocked bool, done bool) {
	deadline := time.Now().Add(opt.ClaimTimeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			res.Status = StatusStuck
			res.Detail = "等待领取结果时请求被取消"
			res.Elapsed = time.Since(start)
			return false, true
		case <-time.After(1000 * time.Millisecond):
		}

		// 滑块一露头就立刻交回上层去拖。原先只记下 blocked 继续等满 ClaimTimeout（60 秒），
		// 用户看到的是验证码挂在那里一分钟没人碰。按可见性判断而不是节点是否存在。
		if st, cerr := conn.readCaptchaSlider(); cerr == nil && st.Shown {
			return true, false
		}

		// 服务端的领取状态是最硬的证据：status 从 claimable 变成 claimed 就一定是领到了。
		if st, serr := claimStatus(ctx, opt.APIBase, d.AccessToken); serr == nil && strings.EqualFold(st, "claimed") {
			res.Status = StatusClaimed
			if baselineOK {
				if after, aerr := dailyPoints(ctx, opt.APIBase, d.AccessToken); aerr == nil {
					res.Detail = fmt.Sprintf("客户端领取到账：每日积分 %.0f → %.0f", before, after)
				} else {
					res.Detail = "客户端领取到账：服务端已标记为已领取"
				}
			} else {
				res.Detail = "客户端领取到账：服务端已标记为已领取"
			}
			res.Elapsed = time.Since(start)
			return false, true
		}

		if baselineOK {
			if after, aerr := dailyPoints(ctx, opt.APIBase, d.AccessToken); aerr == nil && after > before {
				res.Status = StatusClaimed
				res.Detail = fmt.Sprintf("客户端领取到账：每日积分 %.0f → %.0f", before, after)
				res.Elapsed = time.Since(start)
				return false, true
			}
		} else {
			// 查不到余额时退回界面判断，但必须确认没出现验证码弹窗（上面的网络调用期间可能刚弹出来）。
			if st, cerr := conn.readCaptchaSlider(); cerr == nil && st.Shown {
				return true, false
			}
			if cur, _ := conn.evalString(claimButtonJS); strings.TrimSpace(cur) == "" {
				if st, _ := conn.evalString(claimStateJS); strings.TrimSpace(st) != "重新领取" {
					res.Status = StatusClaimed
					res.Detail = "按钮已消失且未出现人机验证（本次未能查余额，按客户端行为视为成功）"
					res.Elapsed = time.Since(start)
					return false, true
				}
			}
		}
	}
	return false, false
}

// dailyPoints 读该账号当前「每日积分」余额，用作到账判断的基线/结果。
//
// 用 daily_points 而不是 available_points：后者混了奖励积分与消耗，
// 一次对话就能把差值抹掉，拿它判断会漏报。
func dailyPoints(ctx context.Context, base, token string) (float64, error) {
	if strings.TrimSpace(token) == "" {
		return 0, errors.New("没有 access_token")
	}
	url := strings.TrimRight(base, "/") + "/api/web/points/v1/balance"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	cl := &http.Client{Timeout: 12 * time.Second}
	resp, err := cl.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("查余额失败: HTTP %d", resp.StatusCode)
	}
	var out struct {
		Data struct {
			DailyPoints float64 `json:"daily_points"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	return out.Data.DailyPoints, nil
}

// claimStatus 读当日每日积分的领取状态（claimable / claimed / ...）。
//
// setting_info 里的 daily_point_claim 是官方客户端渲染「领取积分」按钮的依据，
// 它比页面 DOM 更可信：按钮没渲染出来时也能知道到底是「已领」还是「不可领」。
func claimStatus(ctx context.Context, base, token string) (string, error) {
	if strings.TrimSpace(token) == "" {
		return "", errors.New("没有 access_token")
	}
	url := strings.TrimRight(base, "/") + "/api/web/office/v3/setting_info"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	cl := &http.Client{Timeout: 12 * time.Second}
	resp, err := cl.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("查领取状态失败: HTTP %d", resp.StatusCode)
	}
	var out struct {
		Data struct {
			DailyPointClaim struct {
				Status string `json:"status"`
			} `json:"daily_point_claim"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	return out.Data.DailyPointClaim.Status, nil
}

// waitClaimButton 轮询按钮坐标，返回空串表示超时也没有按钮。
func waitClaimButton(ctx context.Context, conn *cdpConn, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	var last string
	for {
		cur, err := conn.evalString(claimButtonJS)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(cur) != "" {
			return cur, nil
		}
		last = cur
		if time.Now().After(deadline) {
			return last, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// claimButton 是 claimButtonJS 的返回结构。
//
// Hit 为 false 表示该坐标最上层并不是按钮本身（被弹窗/遮罩盖住），
// 这时候点击会落在别的元素上——2026-12-10 客户端启动提示就是这样被「点掉」的，
// 而按钮一次都没被点到。Blocker 用来在对用户解释时点名盖住它的是什么。
type claimButton struct {
	X       int    `json:"x"`
	Y       int    `json:"y"`
	Hit     bool   `json:"hit"`
	Blocker string `json:"blocker"`
}

func parseClaimButton(s string) (claimButton, error) {
	var cb claimButton
	if strings.TrimSpace(s) == "" {
		return cb, errors.New("没取到「领取积分」按钮坐标")
	}
	if err := json.Unmarshal([]byte(s), &cb); err != nil {
		return cb, fmt.Errorf("解析领取按钮坐标失败: %w (%s)", err, s)
	}
	return cb, nil
}

// clickClaimButton 点一次「领取积分」。
//
// 三条规则，都是踩出来的：
//
//  1. **点击前重新取一次坐标与命中**。传进来的 pt 可能是几百毫秒前的快照，而
//     活动卡片、公告会在这段时间插进同一条位置——按旧坐标点下去就点到了卡片上的
//     「立即参与」，客户端直接跳到活动页（2026-12-14 用户反馈「经常点到下面那个
//     活动去」）。claimButtonJS 每次都重新 scrollIntoView + 取 rect，成本只有几毫秒。
//  2. **被盖住（Hit=false）绝不按坐标点**。坐标事件是按点投递的，会落在盖住按钮的
//     那一层上；「领取积分」是普通 React 按钮，元素 click 能被它的 onClick 收到，
//     且与布局无关。代价是不带 user gesture，但领取请求本身不要求手势，滑块弹窗
//     由服务端返回触发。
//  3. **点完要能识别「点错并跳页」**。按钮消失既可能是进入「领取中」，也可能是页面
//     被导航走了；用点击前后的地址区分，后者立刻 history.back() 回退，交给上层重新
//     定位，绝不把「跳走了」当成「领取成功」。
func clickClaimButton(ctx context.Context, conn *cdpConn, opt *Options, pt claimButton) (bool, error) {
	if fresh, err := conn.evalString(claimButtonJS); err == nil && strings.TrimSpace(fresh) != "" {
		if np, perr := parseClaimButton(fresh); perr == nil {
			pt = np
		}
	}
	beforeURL := conn.currentURL()

	if !pt.Hit {
		ok, err := conn.clickByElement()
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
		opt.Logf("「领取积分」被 %s 盖住，改用元素点击（坐标点击会落到盖住它的那一层上）", blockerName(pt.Blocker))
		return claimReaction(ctx, conn, opt, beforeURL)
	}

	if err := conn.clickPoint(pt.X, pt.Y); err != nil {
		return false, err
	}
	ok, err := claimReaction(ctx, conn, opt, beforeURL)
	if err != nil || ok {
		return ok, err
	}
	// 坐标点击没反应：按钮在被点的那一瞬被挤走或被盖住，换元素 click 再试一次。
	// 「领取积分」是 React 的普通按钮，合成点击能命中它的 onClick。
	found, eerr := conn.clickByElement()
	if eerr != nil {
		return false, eerr
	}
	if !found {
		return false, nil
	}
	opt.Logf("坐标点击没有打中按钮，改用元素点击（按钮位置在点击瞬间发生了变化）")
	return claimReaction(ctx, conn, opt, beforeURL)
}

// claimReaction 等一次点击的后果，并在「点错跳页」时回退。
func claimReaction(ctx context.Context, conn *cdpConn, opt *Options, beforeURL string) (bool, error) {
	reacted, navigated, err := waitClaimReaction(ctx, conn, claimReactionRounds, beforeURL)
	if err != nil {
		return false, err
	}
	if navigated {
		opt.Logf("这一下点到了别的元素上（页面被导航到 %s），已回退，重新定位按钮", conn.currentURL())
		conn.goBack()
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(600 * time.Millisecond):
		}
		return false, nil
	}
	return reacted, nil
}

// blockerName 给遮挡元素起个能对上日志的名字。
func blockerName(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return "未知元素"
	}
	return raw
}

// claimReactionRounds × 120ms 是「判定落空」的窗口：太短会把服务端处理慢误判成
// 落空、接着多打一次（可能撞 claim_busy），太长则真的要白等 60 秒。
const claimReactionRounds = 12

// goneMeansNavigated 判断「按钮消失」是页面被导航走，还是正常进入领取态。
//
// 两个地址都拿得到才比较：CDP 偶发读不到 location（页面正在导航），读不到就按
// 「没导航」处理——宁可少回退一次，也不能把真正的领取中误判成点错而 back 掉。
func goneMeansNavigated(beforeURL, currentURL string) bool {
	if beforeURL == "" || currentURL == "" {
		return false
	}
	return beforeURL != currentURL
}

// waitClaimReaction 在窗口内看页面有没有进入领取态。
//
// 返回 (是否进入领取态, 是否被导航到别的页面)。`gone` 必须靠地址区分：按钮消失
// 通常是进入「领取中」，但点到活动卡片时页面同样会找不到按钮，把它当成成功会让
// 后续 60 秒空等到超时、报「已点击但没到账」——这正是「点到活动去」难以排查的原因。
func waitClaimReaction(ctx context.Context, conn *cdpConn, rounds int, beforeURL string) (bool, bool, error) {
	for i := 0; i < rounds; i++ {
		select {
		case <-ctx.Done():
			return false, false, ctx.Err()
		case <-time.After(120 * time.Millisecond):
		}
		st, err := conn.evalString(claimAfterClickJS)
		if err != nil {
			return false, false, err
		}
		switch s := strings.TrimSpace(st); s {
		case "", "idle":
			continue
		case "gone":
			if goneMeansNavigated(beforeURL, conn.currentURL()) {
				return false, true, nil
			}
			return true, false, nil
		default:
			return true, false, nil
		}
	}
	return false, false, nil
}

// waitStableButton 在 waitClaimButton 之上再要求「坐标连续两次一致」才返回。
//
// 页面冷启动后第一帧往往还在布局动画里，同一次调用里取到的 rect 可能是中间值；
// 按它点击就会落在错的位置（症状是「点了没反应」，极难排查）。多花 150ms 比对一次，
// 换掉这类偶发失败。
func waitStableButton(ctx context.Context, conn *cdpConn, timeout time.Duration) (string, error) {
	cur, err := waitClaimButton(ctx, conn, timeout)
	if err != nil || strings.TrimSpace(cur) == "" {
		return cur, err
	}
	for i := 0; i < 3; i++ {
		select {
		case <-ctx.Done():
			return cur, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
		next, nerr := conn.evalString(claimButtonJS)
		if nerr != nil {
			return cur, nerr
		}
		if strings.TrimSpace(next) == "" {
			// 两次之间按钮消失了（页面已切到「领取中」），交回上层重新判断。
			return next, nil
		}
		if sameButton(cur, next) {
			return next, nil
		}
		cur = next
	}
	return cur, nil
}

// sameButton 只比坐标：文案可能从「重新领取」变成「领取积分」，位置才是点击依据。
func sameButton(a, b string) bool {
	pa, ea := parseClaimButton(a)
	pb, eb := parseClaimButton(b)
	if ea != nil || eb != nil {
		return a == b
	}
	return pa.X == pb.X && pa.Y == pb.Y && pb.Hit
}

// pickPort 从 preferred 起找第一个可绑定的本地端口。
func pickPort(preferred int) (int, error) {
	start := preferred
	if start <= 0 {
		start = 9333
	}
	for p := start; p < start+8; p++ {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err == nil {
			ln.Close()
			return p, nil
		}
	}
	return 0, errors.New("本地 9333-9340 都被占用，无法给客户端开 CDP 端口")
}
