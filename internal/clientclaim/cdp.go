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

// captchaOpenJS 判断阿里云验证码弹窗是否已经弹出。
//
// 2026-12-09 实测：点「领取积分」后上游并不是每次都会放行——有的号直接到账，
// 有的号会弹 aliyunCaptcha-window-popup 要滑块。弹窗一出现，按钮就变成
// 「领取中」且尺寸归零，页面看起来像「按钮消失了」，但其实一分没领到。
const captchaOpenJS = `!!document.getElementById('aliyunCaptcha-window-popup')`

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
// 点什么都领不了。滑块本身用 CDP 合成事件拖不动（实测 pointer/mouse 两种
// 事件都拿不到，阿里云只接受真实输入），所以这里只负责把弹窗收掉、让状态
// 回到「重新领取」，把剩下的一步留给人在客户端点。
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

// popupCloseJS 找「点掉就能让页面回到常态」的模态框入口。
//
// 专门用于启动时那一类提示（更新说明、公告、引导），它们会盖在领取按钮上；
// 只认明确的关闭类文案，避免误点「立即更新」「前往设置」这种会改变客户端状态的按钮。
const popupCloseJS = `(() => {
  const texts = ['我知道了','知道了','稍后再说','稍后','跳过','关闭','确定','不再提示','以后再说'];
  const els = [...document.querySelectorAll('button,a,[role="button"]')].filter(el => {
    const t = (el.innerText || el.getAttribute('aria-label') || '').trim();
    if (!t) return false;
    if (!texts.some(x => t === x || (t.length <= 8 && t.includes(x)))) return false;
    const r = el.getBoundingClientRect();
    return r.width > 8 && r.height > 8;
  });
  if (!els.length) return '';
  const el = els[0];
  const r = el.getBoundingClientRect();
  return JSON.stringify({x: Math.round(r.x + r.width / 2), y: Math.round(r.y + r.height / 2), text: (el.innerText || el.getAttribute('aria-label') || '').trim()});
})()`

// dismissPopup 关掉盖住页面的提示弹窗，返回关掉的那个按钮文案（没关成返回空串）。
//
// 顺序是「先找关闭按钮，再按 ESC」：只有 ESC 时某些框架的弹窗不会自己收，
// 而 ESC 也不会误触弹窗里的业务按钮，所以放在第二步做兜底。
func (c *cdpConn) dismissPopup() string {
	if s, err := c.evalString(popupCloseJS); err == nil && strings.TrimSpace(s) != "" {
		var hit struct {
			X    int    `json:"x"`
			Y    int    `json:"y"`
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(s), &hit) == nil {
			if c.clickPoint(hit.X, hit.Y) == nil {
				return hit.Text
			}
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
