// slider_path.go 生成阿里云滑块验证的「人类手滑」轨迹。
//
// 为什么单独一层：轨迹是纯几何 + 随机，跟 CDP 无关，可以脱离客户端做回归测试。
// 2026-12-14 实测：34–46 段、ease-out 速度分布、±1.6px 的 y 抖动、末端 2–5px
// 过冲再回正，一次拖动即通过（弹窗消失、服务端 status=claimed、daily_points +300）。
// 而此前「CDP 拖不动滑块」的判断来自两点：只发 pointer 事件（阿里云 SDK 只监听
// mouse 序列），以及匀速直线轨迹（被判定为脚本）。
package clientclaim

import (
	"math"
	"math/rand"
)

// dragAction 是一次轨迹采样点要发的事件类型。
type dragAction int

const (
	dragMove dragAction = iota
	dragPress
	dragRelease
)

// dragPoint 是轨迹上的一个采样点（CSS px，viewport 坐标）。
//
// DelayMs 是「与上一个点之间的间隔」，不是绝对时间：执行层每发一个事件就按它
// 睡一下，轨迹的时间分布因此也带随机（同一天多个号不会产生完全相同的时序）。
type dragPoint struct {
	X, Y    float64
	DelayMs int
	Action  dragAction
}

// sliderDragPath 生成从滑块中心拖到轨道右端的轨迹。
//
// 形状要点（缺一条都可能被判定为脚本）：
//   - 按下前先有「悬停抖动」：真实鼠标移过去不会一像素不差地贴住手柄；
//   - 位移按 ease-out 分布（1-(1-p)^2.2）：起步快、接近终点慢；
//   - 拖动途中 y 有 ±1.6px 抖动，并在最后 15% 收敛回起点高度；
//   - 终点过冲 2–5px 再回正，模拟人类「过头一点再找补」；
//   - 段间间隔两端慢（10–22ms）、中段快（6–14ms）。
func sliderDragPath(startX, startY, targetX float64, rnd *rand.Rand) []dragPoint {
	dist := targetX - startX
	f := func(a, b float64) float64 { return a + rnd.Float64()*(b-a) }
	ease := func(p float64) float64 { return 1 - math.Pow(1-p, 2.2) }

	pts := make([]dragPoint, 0, 56)
	// 1) 悬停 → 贴到手柄 → 按下（按下后停顿 80–180ms 才动，和真手一致）
	pts = append(pts,
		dragPoint{X: startX - f(10, 25), Y: startY + f(-6, 6), DelayMs: int(f(120, 260)), Action: dragMove},
		dragPoint{X: startX, Y: startY, DelayMs: int(f(90, 200)), Action: dragMove},
		dragPoint{X: startX, Y: startY, DelayMs: int(f(80, 180)), Action: dragPress},
	)

	// 2) 主体位移
	steps := 34 + rnd.Intn(13) // 34..46
	for i := 1; i <= steps; i++ {
		p := float64(i) / float64(steps)
		x := startX + dist*ease(p) + f(-0.8, 0.8)
		y := startY
		if p <= 0.85 {
			y = startY + f(-1.6, 1.6)*(1-p*0.5)
		}
		delay := int(f(6, 14))
		if p < 0.25 || p > 0.75 {
			delay = int(f(10, 22))
		}
		pts = append(pts, dragPoint{X: x, Y: y, DelayMs: delay, Action: dragMove})
	}

	// 3) 过冲 → 回正 → 停顿 → 抬起
	pts = append(pts,
		dragPoint{X: targetX + f(2, 5), Y: startY + f(-1, 1), DelayMs: int(f(40, 90)), Action: dragMove},
		dragPoint{X: targetX, Y: startY, DelayMs: int(f(40, 90)), Action: dragMove},
		dragPoint{X: targetX, Y: startY, DelayMs: int(f(120, 260)), Action: dragRelease},
	)
	return pts
}

// dragTotalMs 返回轨迹的总耗时，用来给「轨迹够不够像人」的断言用。
func dragTotalMs(pts []dragPoint) int {
	sum := 0
	for _, p := range pts {
		sum += p.DelayMs
	}
	return sum
}
