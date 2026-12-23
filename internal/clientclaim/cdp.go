// cdp.go 负责和官方客户端渲染进程说话（Chrome DevTools Protocol）。
//
// 为什么必须走 CDP：每日积分的 captcha 票据由客户端渲染进程内的阿里云 SDK
// 实例签发，服务端只认这种票（2026-12-09 实测：外部 6 种环境出的票全被
// 1000201 拒）。所以「自动领」只能是「驱动官方客户端点它自己的按钮」。
package clientclaim

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"strings"
	"time"
)

type cdpTarget struct {
	Type string `json:"type"`
	URL  string `json:"url"`
	WS   string `json:"webSocketDebuggerUrl"`
}

// listTargets 读 CDP 的 target 列表。
func listTargets(port int) ([]cdpTarget, error) {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/json/list", port))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out []cdpTarget
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// waitShellPage 等客户端把主页面加载出来，返回该页面的 WS 地址。
//
// 客户端从启动到渲染出 local-agent 页面大约 8–15 秒（机器慢的更久），
// 所以这里轮询而不是固定 sleep。
func waitShellPage(port int, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if targets, err := listTargets(port); err == nil {
			for _, t := range targets {
				if t.Type == "page" && t.WS != "" && strings.HasPrefix(t.URL, "raccoon-desktop://shell") {
					return t.WS, nil
				}
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return "", errors.New("等客户端页面就绪超时（CDP 端口没起来或页面没加载）")
}

type cdpConn struct {
	ws *wsConn
	id int
}

func dialCDP(wsURL string) (*cdpConn, error) {
	ws, err := wsDial(wsURL, 15*time.Second)
	if err != nil {
		return nil, err
	}
	return &cdpConn{ws: ws}, nil
}

func (c *cdpConn) Close() error { return c.ws.Close() }

// enableFocusEmulation 让页面按「已聚焦」处理输入。
//
// 2026-12-23 实测：客户端窗口退到后台时，本机 CDP 的 Input.dispatchMouseEvent
// 每条要等约 5 秒才回包（Page.bringToFront 无效）。一条 50 点的滑块轨迹因此拖了
// 约 4 分钟，面板上的验证码看着像没人动；坐标点击也因按下/抬起相隔十秒而落空。
// 打开焦点仿真后同一条命令 3–29 毫秒返回。覆盖仅属于本次 CDP 连接，断开即撤销。
func (c *cdpConn) enableFocusEmulation() error {
	_, err := c.call("Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true})
	return err
}

// call 发一条 CDP 命令并等它的响应（跳过事件与无关消息）。
func (c *cdpConn) call(method string, params any) (json.RawMessage, error) {
	c.id++
	id := c.id
	body, err := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if err := c.ws.WriteText(body); err != nil {
		return nil, fmt.Errorf("发送 CDP 命令失败: %w", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		msg, err := c.ws.ReadText(deadline)
		if err != nil {
			return nil, fmt.Errorf("读取 CDP 响应失败: %w", err)
		}
		var m struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(msg, &m) != nil || m.ID != id {
			continue
		}
		if m.Error != nil {
			return nil, fmt.Errorf("CDP %s 失败: %s", method, m.Error.Message)
		}
		return m.Result, nil
	}
}

// evalString 在页面里求值并拿回字符串结果。
func (c *cdpConn) evalString(expr string) (string, error) {
	res, err := c.call("Runtime.evaluate", map[string]any{
		"expression": expr, "returnByValue": true, "awaitPromise": true,
	})
	if err != nil {
		return "", err
	}
	var r struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return "", err
	}
	if r.ExceptionDetails != nil {
		return "", fmt.Errorf("页面求值出错: %s", r.ExceptionDetails.Text)
	}
	switch v := r.Result.Value.(type) {
	case nil:
		return "", nil
	case string:
		return v, nil
	default:
		return fmt.Sprintf("%v", v), nil
	}
}

// claimButtonJS 找「领取积分」按钮并把它滚进视口，返回中心点坐标（JSON）。
//
// 用 innerText 精确等于「领取积分」而不是模糊匹配：页面上还有「今日积分
// 待领取」这类文本节点，模糊匹配会点到容器上。
const claimButtonJS = `(() => {
  // 只认「领取积分」与「重新领取」两种可点状态。
  // 「领取中」是点击后等待人机验证的状态，尺寸会变成 0×0，这里必须排除，
  // 否则会对着一个不可见的按钮重复点击。
  const els = [...document.querySelectorAll('button')].filter(el => ['领取积分','重新领取'].includes((el.innerText||'').trim()));
  if (!els.length) return '';
  const el = els[0];
  try { el.scrollIntoView({block: 'center', behavior: 'instant'}); } catch (e) {}
  // behavior 必须是 instant：页面若设了 scroll-behavior:smooth，平滑滚动途中取到的
  // rect 是动画中途值，按它点击会落在错的位置。
  const r = el.getBoundingClientRect();
  if (r.width < 4 || r.height < 4) return '';
  const x = Math.round(r.x + r.width / 2), y = Math.round(r.y + r.height / 2);
  // 命中校验：Input 域的事件是按坐标投递的，被模态框盖住时点击会落在盖住它的
  // 那一层上（2026-12-10 实测：客户端启动时的提示弹窗就是这么被「点掉」的，
  // 领取按钮一次都没被点到，而页面看起来一切正常）。所以坐标必须同时报出
  // 「这个点最上层是谁」和「是不是按钮自己」。
  const top = document.elementFromPoint(x, y);
  const hit = !!top && (top === el || el.contains(top));
  let blocker = '';
  if (!hit) {
    if (!top) blocker = '视口外';
    else {
      const cn = typeof top.className === 'string' ? top.className : '';
      blocker = (top.id ? '#' + top.id : '') + (top.tagName || '').toLowerCase() +
        (cn ? '.' + cn.trim().split(/\s+/).slice(0, 2).join('.') : '');
    }
  }
  return JSON.stringify({x: x, y: y, hit: hit, blocker: blocker});
})()`

// claimStateJS 返回领取按钮当前的文案，用来区分「领取中」「重新领取」这些中间态。
const claimStateJS = `(() => {
  const b = [...document.querySelectorAll('button')].find(el => {
    const t = (el.innerText||'').trim();
    return ['领取积分','领取中','重新领取','已领取'].includes(t);
  });
  return b ? (b.innerText||'').trim() : '';
})()`

// captchaCloseJS 取验证码弹窗右上角关闭按钮的中心点。
const captchaCloseJS = `(() => {
  const b = document.getElementById('aliyunCaptcha-btn-close');
  if (!b) return '';
  const r = b.getBoundingClientRect();
  return JSON.stringify({x: Math.round(r.x + r.width / 2), y: Math.round(r.y + r.height / 2)});
})()`

// dismissCaptcha 关掉验证码弹窗。
//
// 关掉是必须的：弹窗挂着时客户端会一直停在「领取中」，用户下次打开客户端
// 点什么都领不了。注意这里只负责「收尾」——先由 solveCaptchaSlider 尝试自动
// 拖动（Input 域的真实鼠标序列能触发阿里云 SDK，2026-12-14 实测可通过），
// 只有拖不过时才关窗丢掉这次领取、回「重新领取」交给下一轮。
func (c *cdpConn) dismissCaptcha() error {
	s, err := c.evalString(captchaCloseJS)
	if err != nil {
		return err
	}
	if s == "" {
		return nil
	}
	var pt struct {
		X int `json:"x"`
		Y int `json:"y"`
	}
	if json.Unmarshal([]byte(s), &pt) != nil {
		return nil
	}
	return c.clickPoint(pt.X, pt.Y)
}

// popupCloseJS 找「点掉就能让页面回到常态」的模态框入口，并**直接对元素派发 click**。
//
// 专门用于启动提示（更新说明、公告、引导）与「积分已到账」这类弹窗，它们会盖在
// 领取按钮和活动卡片上。只认明确的关闭类文案，避免误点「立即更新」「前往设置」
// 这种会改变客户端状态的按钮。
//
// 为什么不再按坐标点：关闭类按钮常常压在活动卡片上方，弹窗一收（或正在收）时
// 同一个坐标就落到卡片上，活动页被打开——2026-12-14 用户反馈的「经常点到下面
// 那个活动去」就是这么发生的。元素 click 只作用于这个元素本身，与布局无关。
// `<a>` 除外：它的 click 会导航，交回 Go 侧走坐标/ESC，不在这里盲点。
const popupCloseJS = `(() => {
  const texts = ['我知道了','知道了','稍后再说','稍后','跳过','关闭','确定','不再提示','以后再说'];
  const els = [...document.querySelectorAll('button,[role="button"],a')].filter(el => {
    const t = (el.innerText || el.getAttribute('aria-label') || '').trim();
    if (!t) return false;
    if (!texts.some(x => t === x || (t.length <= 8 && t.includes(x)))) return false;
    const r = el.getBoundingClientRect();
    return r.width > 8 && r.height > 8;
  });
  if (!els.length) return '';
  const el = els[0];
  const text = (el.innerText || el.getAttribute('aria-label') || '').trim();
  if (el.tagName.toLowerCase() === 'a') return JSON.stringify({text: text, via: 'link'});
  el.click();
  return JSON.stringify({text: text, via: 'element'});
})()`

// dismissPopup 关掉盖住页面的提示弹窗，返回关掉的那个按钮文案（没关成返回空串）。
//
// 顺序是「先找关闭按钮，再按 ESC」：只有 ESC 时某些框架的弹窗不会自己收，
// 而 ESC 也不会误触弹窗里的业务按钮，所以放在第二步做兜底。
// 关闭类按钮一律走元素 click（见 popupCloseJS 的注释），只有 `<a>` 才退回坐标。
func (c *cdpConn) dismissPopup() string {
	if s, err := c.evalString(popupCloseJS); err == nil && strings.TrimSpace(s) != "" {
		var hit struct {
			Text string `json:"text"`
			Via  string `json:"via"`
		}
		if json.Unmarshal([]byte(s), &hit) == nil {
			if hit.Via == "element" {
				return hit.Text
			}
			// 链接类不盲点：坐标点击会连带把下面的活动卡片一起点掉，改走 ESC。
		}
	}
	if err := c.pressEscape(); err == nil {
		return "ESC"
	}
	return ""
}

// pressEscape 发一次 ESC。用 keyDown+keyUp 成对发，只发 keyUp 时 React 监听不到。
func (c *cdpConn) pressEscape() error {
	for _, t := range []string{"keyDown", "keyUp"} {
		if _, err := c.call("Input.dispatchKeyEvent", map[string]any{
			"type": t, "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27, "nativeVirtualKeyCode": 27,
		}); err != nil {
			return err
		}
		time.Sleep(40 * time.Millisecond)
	}
	return nil
}

// claimAfterClickJS 判断「点下去之后页面有没有反应」。
//
// 这是唯一可靠的命中判据：领取按钮在等它的这几秒里位置会变（先渲染按钮，
// 随后活动卡片插到同一位置把按钮挤走），坐标在点击瞬间就可能失效。
// 所以不看「点到了哪个元素」，只看「点完之后页面有没有进入领取态」。
const claimAfterClickJS = `(() => {
  if (document.getElementById('aliyunCaptcha-window-popup')) return 'captcha';
  const texts = [...document.querySelectorAll('button')].map(b => (b.innerText || '').trim());
  if (texts.includes('领取中')) return 'claiming';
  if (texts.includes('已领取')) return 'claimed';
  if (texts.some(t => t === '领取积分' || t === '重新领取')) return 'idle';
  return 'gone';
})()`

// currentURL 读页面地址。用来区分「按钮消失=进入领取中」与「页面被导航走=点错了」。
func (c *cdpConn) currentURL() string {
	s, err := c.evalString(`String(location.href || '')`)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

// goBack 退回上一页，撤销误点活动卡片造成的导航。
func (c *cdpConn) goBack() {
	_, _ = c.evalString(`(() => { history.back(); return 'ok'; })()`)
}

// claimByElementJS 直接对按钮派发 click，作为坐标点空时的兜底。
//
// 坐标点击失效的场景（按钮被挤走、被弹窗盖住）里，这一条仍可能打中按钮本身；
// 它不会触发阿里云验证码的交互，但「领取积分」是 React 的普通按钮，
// 合成点击可以命中它的 onClick。
const claimByElementJS = `(() => {
  const b = [...document.querySelectorAll('button')].find(el => ['领取积分','重新领取'].includes((el.innerText||'').trim()));
  if (!b) return '';
  b.click();
  return 'ok';
})()`

// clickByElement 在页面里直接对领取按钮派发合成 click，返回是否找到了按钮。
func (c *cdpConn) clickByElement() (bool, error) {
	s, err := c.evalString(claimByElementJS)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(s) == "ok", nil
}

// dragRect 是 viewport 里的一个矩形（CSS px，与 CDP Input 域坐标同单位）。
type dragRect struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

// captchaSliderState 是滑块弹窗的当前状态。
//
// Shown 只有在弹窗真的可见（display 不是 none、矩形有面积）时才为 true：
// 客户端把弹窗挂在 DOM 里常驻，只是 display:none，拿「元素存在」当判据会一直误判。
type captchaSliderState struct {
	Shown  bool      `json:"shown"`
	Slider *dragRect `json:"slider"`
	Track  *dragRect `json:"track"`
	Err    string    `json:"err"`
	Tip    string    `json:"tip"`
}

// captchaSliderJS 读滑块弹窗的可见性与滑块/轨道坐标。
//
// 元素 id 来自客户端里的阿里云 SDK 1.3.0 真实 DOM（2026-12-14 实测抓取）：
// 手柄 #aliyunCaptcha-sliding-slider，轨道 #aliyunCaptcha-sliding-body，
// 失败提示 #aliyunCaptcha-sliding-errorCode / #aliyunCaptcha-sliding-failTip。
const captchaSliderJS = `(() => {
  const p = document.getElementById('aliyunCaptcha-window-popup');
  if (!p) return JSON.stringify({shown: false});
  const cs = getComputedStyle(p);
  const pr = p.getBoundingClientRect();
  if (cs.display === 'none' || cs.visibility === 'hidden' || pr.width <= 0) return JSON.stringify({shown: false});
  const s = document.getElementById('aliyunCaptcha-sliding-slider');
  const t = document.getElementById('aliyunCaptcha-sliding-body');
  const e = document.getElementById('aliyunCaptcha-sliding-errorCode');
  const f = document.getElementById('aliyunCaptcha-sliding-failTip');
  if (!s || !t) return JSON.stringify({shown: true});
  const r = el => { const q = el.getBoundingClientRect(); return {x: q.x, y: q.y, w: q.width, h: q.height}; };
  return JSON.stringify({shown: true, slider: r(s), track: r(t), err: ((e && e.innerText) || '').trim(), tip: ((f && f.innerText) || '').trim()});
})()`

// readCaptchaSlider 读一次滑块状态。
func (c *cdpConn) readCaptchaSlider() (captchaSliderState, error) {
	var st captchaSliderState
	s, err := c.evalString(captchaSliderJS)
	if err != nil {
		return st, err
	}
	if strings.TrimSpace(s) == "" {
		return st, nil
	}
	if err := json.Unmarshal([]byte(s), &st); err != nil {
		return st, fmt.Errorf("解析滑块状态失败: %w (%s)", err, s)
	}
	return st, nil
}

// solveCaptchaSlider 自动把阿里云滑块拖到最右边，返回是否通过。
//
// 为什么必须走 Input 域：阿里云 SDK 监听的是 mousedown/mousemove/mouseup 的
// 真实事件（isTrusted 为真），Runtime 里派发的合成事件它一律不认。CDP 的
// Input.dispatchMouseEvent 走浏览器输入管线，isTrusted=true，因此能触发它。
//
// 2026-12-14 实测：这条轨迹一次通过 —— 弹窗消失、服务端 status=claimed、
// daily_points 从 1489 涨到 1789。失败时（err/tip 里有「验证失败」）阿里云会
// 把滑块复位，所以这里再拖一次；两次都不过就交给上层关窗重试。
func (c *cdpConn) solveCaptchaSlider() (bool, error) {
	for round := 1; round <= 2; round++ {
		st, err := c.readCaptchaSlider()
		if err != nil {
			return false, err
		}
		if !st.Shown {
			// 弹窗已经没了：要么上一轮已经通过，要么被别处关掉了，都按「无需再拖」处理。
			return true, nil
		}
		if st.Slider == nil || st.Track == nil {
			return false, nil
		}
		if err := c.dragSlider(st.Slider, st.Track); err != nil {
			return false, err
		}
		// 等 SDK 出结果：通过则弹窗关闭，失败则 errorCode 里写字并把滑块复位。
		for i := 0; i < 8; i++ {
			time.Sleep(180 * time.Millisecond)
			next, nerr := c.readCaptchaSlider()
			if nerr != nil {
				return false, nerr
			}
			if !next.Shown {
				return true, nil
			}
			if next.Err != "" || next.Tip != "" {
				break
			}
		}
	}
	return false, nil
}

// dragSlider 按人类轨迹把滑块从左侧拖到轨道右端。
func (c *cdpConn) dragSlider(slider, track *dragRect) error {
	startX := slider.X + slider.W/2
	startY := slider.Y + slider.H/2
	// 终点留 2px 余量：手柄中心对到轨道右端再往里收一点，否则会顶到边界被 SDK 当成异常。
	targetX := track.X + track.W - slider.W/2 - 2

	// 每轮用新的随机源：同一进程里连续拖多个号，轨迹不能完全一样。
	rnd := rand.New(rand.NewSource(time.Now().UnixNano()))
	pts := sliderDragPath(startX, startY, targetX, rnd)

	for _, p := range pts {
		ev := map[string]any{
			"type": "mouseMoved", "x": p.X, "y": p.Y, "button": "none", "buttons": 0,
		}
		switch p.Action {
		case dragPress:
			ev["type"] = "mousePressed"
			ev["button"] = "left"
			ev["buttons"] = 1
			ev["clickCount"] = 1
		case dragRelease:
			ev["type"] = "mouseReleased"
			ev["button"] = "left"
			ev["buttons"] = 0
			ev["clickCount"] = 1
		}
		if _, err := c.call("Input.dispatchMouseEvent", ev); err != nil {
			return err
		}
		if p.DelayMs > 0 {
			time.Sleep(time.Duration(p.DelayMs) * time.Millisecond)
		}
	}
	return nil
}

// clickPoint 发一次真实鼠标点击（合成事件不触发阿里云 SDK 的回调，必须走
// Input 域的输入事件）。
func (c *cdpConn) clickPoint(x, y int) error {
	steps := []map[string]any{
		{"type": "mouseMoved", "x": x, "y": y},
		{"type": "mousePressed", "x": x, "y": y, "button": "left", "clickCount": 1},
		{"type": "mouseReleased", "x": x, "y": y, "button": "left", "clickCount": 1},
	}
	for _, p := range steps {
		if _, err := c.call("Input.dispatchMouseEvent", p); err != nil {
			return err
		}
		time.Sleep(60 * time.Millisecond)
	}
	return nil
}
