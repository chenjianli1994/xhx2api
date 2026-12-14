// slider_path_test.go 守的是「轨迹像人」这条不变量：阿里云滑动验证判定失败时
// 不会给出可读的错误原因，只能靠离线断言把轨迹形状钉住，改参数时才有回归。
package clientclaim

import (
	"math/rand"
	"testing"
)

func TestSliderDragPathShape(t *testing.T) {
	const startX, startY, targetX = 500.0, 387.0, 778.0
	rnd := rand.New(rand.NewSource(20261214))
	pts := sliderDragPath(startX, startY, targetX, rnd)

	if len(pts) < 35 {
		t.Fatalf("轨迹点太少：%d，阿里云会把短轨迹当脚本", len(pts))
	}

	// 1) 必须是 move → press → move… → release 的顺序，且只有一个 press/release。
	press, release := -1, -1
	for i, p := range pts {
		switch p.Action {
		case dragPress:
			if press >= 0 {
				t.Fatalf("出现多个 press：%d 和 %d", press, i)
			}
			press = i
		case dragRelease:
			if release >= 0 {
				t.Fatalf("出现多个 release：%d 和 %d", release, i)
			}
			release = i
		}
	}
	if press < 0 || release < 0 || press > release {
		t.Fatalf("press/release 顺序不对：press=%d release=%d", press, release)
	}

	// 2) 按下点必须在滑块中心（否则 SDK 认为用户没抓住手柄）。
	if d := abs(pts[press].X - startX); d > 0.5 {
		t.Fatalf("press 点 X=%.2f 偏离滑块中心 %.2f 超过 0.5px", pts[press].X, startX)
	}

	// 3) 终点必须落在轨道右端（误差 1px 内），并带一次过冲。
	last := pts[len(pts)-1]
	if d := abs(last.X - targetX); d > 1 {
		t.Fatalf("终点 X=%.2f 偏离目标 %.2f 超过 1px", last.X, targetX)
	}
	overshoot := false
	for _, p := range pts[press:release] {
		if p.X > targetX+1 {
			overshoot = true
		}
	}
	if !overshoot {
		t.Fatal("轨迹里没有过冲段：真手拖到底会冲过头再回正")
	}

	// 4) y 抖动有界且末段收敛（脱轨或抖太狠都会被判异常）。
	for i, p := range pts {
		if d := abs(p.Y - startY); d > 6.1 {
			t.Fatalf("第 %d 个点 y 抖动 %.2f 超过 6px", i, d)
		}
	}
	if d := abs(last.Y - startY); d > 0.1 {
		t.Fatalf("抬起时 y 偏离起点 %.2f，末段要收敛回起点高度", d)
	}

	// 5) 总耗时落在人类区间：太快像脚本，太慢会顶穿领取超时。
	if ms := dragTotalMs(pts); ms < 700 || ms > 2200 {
		t.Fatalf("轨迹总耗时 %dms 不在 700–2200ms 的人类区间", ms)
	}

	// 6) 前段位移必须明显大于末段（ease-out），避免退化成匀速。
	mid := press + (release-press)/3
	firstThird := pts[mid].X - startX
	lastThird := targetX - pts[release-(release-press)/3].X
	if firstThird <= lastThird {
		t.Fatalf("不是 ease-out：前 1/3 位移 %.1f 没有大于后 1/3 位移 %.1f", firstThird, lastThird)
	}
}

// TestSliderDragPathVaries 保证同进程连续拖多个号时轨迹不同：
// 完全相同的轨迹序列在多号场景下会被风控当成脚本。
func TestSliderDragPathVaries(t *testing.T) {
	a := sliderDragPath(500, 387, 778, rand.New(rand.NewSource(1)))
	b := sliderDragPath(500, 387, 778, rand.New(rand.NewSource(2)))
	if len(a) != len(b) {
		return
	}
	same := 0
	for i := range a {
		if abs(a[i].X-b[i].X) < 0.001 && a[i].DelayMs == b[i].DelayMs {
			same++
		}
	}
	if same == len(a) {
		t.Fatal("两个随机源生成了完全相同的轨迹")
	}
}

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}
