package usage

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func recordSpeed(rec *Recorder, uid, protocol string, completion, ttfb, dur int64) {
	rec.Record(Event{
		UID: uid, Protocol: protocol, Status: 200,
		Completion: completion, TTFBMS: ttfb, DurationMS: dur,
	})
}

// 速率分母必须是「生成耗时」= DurationMS − TTFBMS：TTFBMS 只是首帧延迟，
// DurationMS 还含选号/重试，两者相减才是真正吐 token 的那段。
func TestSpeedUsesGenerationTime(t *testing.T) {
	rec := New("")
	rec.Record(Event{
		UID: "u1", Protocol: "chat", Status: 200,
		Completion: 100, TTFBMS: 1000, DurationMS: 6000,
	})
	got := rec.SpeedByUID()["u1"]
	// 100 tok / (6000-1000)ms = 20 tok/s
	if got.Samples != 1 || math.Abs(got.TokPerSec-20) > 1e-9 {
		t.Fatalf("生成耗时口径错误: %+v, want samples=1 rate≈20", got)
	}

	// DurationMS 缺失（旧事件/其他调用方）时退回 TTFBMS，行为与修复前一致。
	legacy := New("")
	legacy.Record(Event{UID: "u-legacy", Protocol: "chat", Status: 200, Completion: 100, TTFBMS: 1000})
	if got := legacy.SpeedByUID()["u-legacy"]; got.Samples != 1 || math.Abs(got.TokPerSec-100) > 1e-9 {
		t.Fatalf("DurationMS 缺失时应退回 TTFBMS: %+v, want 100", got)
	}

	// DurationMS 比 TTFBMS 还小（异常事件）同样退回 TTFBMS，不允许除负数。
	broken := New("")
	broken.Record(Event{UID: "u-broken", Protocol: "chat", Status: 200, Completion: 100, TTFBMS: 1000, DurationMS: 500})
	if got := broken.SpeedByUID()["u-broken"]; got.Samples != 1 || math.Abs(got.TokPerSec-100) > 1e-9 {
		t.Fatalf("DurationMS<TTFBMS 时应退回 TTFBMS: %+v, want 100", got)
	}

	// 奇数个样本取中间值：10, 30, 20 → 中位数 20。
	odd := New("")
	for _, rate := range []int64{10, 30, 20} {
		recordSpeed(odd, "odd", "chat", rate, 1000, 2000)
	}
	if got := odd.SpeedByUID()["odd"]; got.Samples != 3 || math.Abs(got.TokPerSec-20) > 1e-9 {
		t.Fatalf("奇数中位数错误: %+v, want 20", got)
	}

	// 偶数个样本取中间两值平均：10, 30, 20, 40 → (20+30)/2 = 25。
	even := New("")
	for _, rate := range []int64{10, 30, 20, 40} {
		recordSpeed(even, "even", "chat", rate, 1000, 2000)
	}
	if got := even.SpeedByUID()["even"]; got.Samples != 4 || math.Abs(got.TokPerSec-25) > 1e-9 {
		t.Fatalf("偶数中位数错误: %+v, want 25", got)
	}

	// 1 位小数：1 token / 3ms = 333.333… → 333.3。
	round := New("")
	recordSpeed(round, "round", "chat", 1, 1, 4)
	if got := round.SpeedByUID()["round"]; got.Samples != 1 || math.Abs(got.TokPerSec-333.3) > 1e-9 {
		t.Fatalf("小数保留错误: %+v, want 333.3", got)
	}
}

// 生图、失败/异常、零 token、无 TTFB（非流式）、空 uid 全部不入样；
// 三种对话协议都应正常入样。
func TestSpeedSkipsImagesInvalidAndMissingTTFB(t *testing.T) {
	rec := New("")
	base := Event{UID: "base", Protocol: "chat", Status: 200, Completion: 100, TTFBMS: 1000, DurationMS: 2000}

	ev := base
	ev.Protocol = "images"
	rec.Record(ev)

	ev = base
	ev.UID = "u-status"
	ev.Status = 500
	rec.Record(ev)

	ev = base
	ev.UID = "u-err"
	ev.ErrorKind = "upstream"
	rec.Record(ev)

	ev = base
	ev.UID = "u-zero"
	ev.Completion = 0
	rec.Record(ev)

	ev = base
	ev.UID = "u-nottfb"
	ev.TTFBMS = 0
	rec.Record(ev)

	ev = base
	ev.UID = ""
	rec.Record(ev)

	if got := rec.SpeedByUID(); len(got) != 0 {
		t.Fatalf("无效样本不应入样: %+v", got)
	}

	for _, proto := range []string{"chat", "messages", "responses"} {
		recordSpeed(rec, "u-"+proto, proto, 50, 1000, 2000)
	}
	got := rec.SpeedByUID()
	if len(got) != 3 {
		t.Fatalf("有效协议样本数错误: %+v", got)
	}
	for _, proto := range []string{"chat", "messages", "responses"} {
		if st, ok := got["u-"+proto]; !ok || st.Samples != 1 || math.Abs(st.TokPerSec-50) > 1e-9 {
			t.Fatalf("协议 %s 入样错误: %+v", proto, got["u-"+proto])
		}
	}
}

// 每 uid 只保留最近 10 条：前两条极慢样本被挤出，中位数只由最后 10 条算。
func TestSpeedKeepsLastTenSuccessful(t *testing.T) {
	rec := New("")
	recordSpeed(rec, "u1", "chat", 1, 1000, 2000)
	recordSpeed(rec, "u1", "chat", 1, 1000, 2000)
	for i := 0; i < 10; i++ {
		recordSpeed(rec, "u1", "chat", int64(100+10*i), 1000, 2000)
	}
	got := rec.SpeedByUID()["u1"]
	// 最后 10 条为 100..190，偶数中位数 = (140+150)/2 = 145。
	if got.Samples != 10 || math.Abs(got.TokPerSec-145) > 1e-9 {
		t.Fatalf("窗口结果错误: %+v, want samples=10 rate=145", got)
	}
}

func TestSpeedNotPersistedAndResetClears(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	rec := New(path)
	recordSpeed(rec, "u1", "chat", 100, 1000, 2000)
	if got := rec.SpeedByUID()["u1"]; got.Samples != 1 {
		t.Fatalf("记录后应有样本: %+v", got)
	}
	if err := rec.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读落盘文件: %v", err)
	}
	if strings.Contains(string(raw), `"speed"`) {
		t.Fatalf("speed 不应落盘: %s", raw)
	}

	reloaded := New(path)
	if got := reloaded.SpeedByUID(); len(got) != 0 {
		t.Fatalf("重启加载后 speed 应为空: %+v", got)
	}

	rec.Reset()
	if got := rec.SpeedByUID(); len(got) != 0 {
		t.Fatalf("Reset 后 speed 应为空: %+v", got)
	}
}

// New("") 后直接 Record 不 panic；noteSpeedLocked 对 nil map 也要能自愈。
// TestSpeedMapSelfHealsAfterNil 只覆盖「New("") 之后 speed map 被掏空仍能写」这一条：
// 真正的 &Recorder{} 零值不能直接 Record（accountDayLocked 会对 nil accDays 赋值 panic，
// 那是既有实现，不在速率特性范围内）。名字直说边界，避免后人对零值可用性产生误解。
func TestSpeedMapSelfHealsAfterNil(t *testing.T) {
	rec := New("")
	recordSpeed(rec, "u1", "chat", 100, 1000, 2000)
	if got := rec.SpeedByUID()["u1"]; got.Samples != 1 || math.Abs(got.TokPerSec-100) > 1e-9 {
		t.Fatalf("New(\"\") 记录后样本错误: %+v", got)
	}

	rec.speed = nil
	recordSpeed(rec, "u2", "chat", 50, 1000, 2000)
	if got := rec.SpeedByUID()["u2"]; got.Samples != 1 || math.Abs(got.TokPerSec-50) > 1e-9 {
		t.Fatalf("nil speed map 未自愈: %+v", got)
	}
}
