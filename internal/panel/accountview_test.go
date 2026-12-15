package panel

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/usage"
)

// newSpeedPanel 搭一个带独立 usage.Recorder 的面板：既有 newWeightPanel 只回
// (*Panel, *pool.Pool)，拿不到 recorder，无法往里灌速率样本。
func newSpeedPanel(t *testing.T, withUsage bool) (*Panel, *pool.Pool, *usage.Recorder) {
	t.Helper()
	dir := t.TempDir()
	p := pool.New(pool.Config{StateFile: dir + "/state.json"})
	p.SyncToDir([]*auth.Auth{
		{Data: auth.Data{UID: "u1", Nickname: "u1", AccessToken: "tok1"}},
		{Data: auth.Data{UID: "u2", Nickname: "u2", AccessToken: "tok2"}},
	})
	var rec *usage.Recorder
	cfg := Config{Pool: p, DataDir: dir}
	if withUsage {
		rec = usage.New("")
		cfg.Usage = rec
	}
	return New(cfg), p, rec
}

func viewsByUID(views []accountView) map[string]accountView {
	out := make(map[string]accountView, len(views))
	for _, v := range views {
		out[v.UID] = v
	}
	return out
}

func TestAccountViewsCarriesSpeed(t *testing.T) {
	pn, p, rec := newSpeedPanel(t, true)
	// 两条有效流式样本：100 tok/s 与 200 tok/s → 中位数 150，样本数 2。
	rec.Record(usage.Event{UID: "u1", Protocol: "chat", Stream: true, Status: 200, Completion: 100, TTFBMS: 1000})
	rec.Record(usage.Event{UID: "u1", Protocol: "chat", Stream: true, Status: 200, Completion: 200, TTFBMS: 1000})

	got := viewsByUID(pn.accountViews(p.List()))
	if len(got) != 2 {
		t.Fatalf("账号数=%d，期望 2", len(got))
	}
	u1, ok := got["u1"]
	if !ok {
		t.Fatal("缺少 u1")
	}
	if u1.SpeedTokPerSec != 150 || u1.SpeedSamples != 2 {
		t.Fatalf("u1 速率=(%v, %d)，期望 (150, 2)", u1.SpeedTokPerSec, u1.SpeedSamples)
	}
	u2, ok := got["u2"]
	if !ok {
		t.Fatal("缺少 u2")
	}
	if u2.SpeedTokPerSec != 0 || u2.SpeedSamples != 0 {
		t.Fatalf("u2 无样本应为零值，得到 (%v, %d)", u2.SpeedTokPerSec, u2.SpeedSamples)
	}
}

func TestAccountViewsNilUsageSafe(t *testing.T) {
	pn, p, _ := newSpeedPanel(t, false)
	views := pn.accountViews(p.List())
	if len(views) != 2 {
		t.Fatalf("账号数=%d，期望 2", len(views))
	}
	for _, v := range views {
		if v.SpeedTokPerSec != 0 || v.SpeedSamples != 0 {
			t.Fatalf("%s 无 recorder 时应为零值，得到 (%v, %d)", v.UID, v.SpeedTokPerSec, v.SpeedSamples)
		}
	}
}

func TestAccountViewJSONHasNewFields(t *testing.T) {
	v := accountView{
		Entry: pool.Entry{
			UID:           "u1",
			RefreshedAt:   "2026-12-14T10:00:00Z",
			SessionCapped: true,
		},
		SpeedTokPerSec: 123.4,
		SpeedSamples:   7,
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	// 逐键扫描顶层对象，重复键会在这里暴露（Unmarshal 进 map 会静默吞掉重复）。
	seen := map[string]int{}
	dec := json.NewDecoder(bytes.NewReader(b))
	tok, err := dec.Token()
	if err != nil {
		t.Fatalf("读顶层 token: %v", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		t.Fatalf("顶层不是对象: %s", b)
	}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			t.Fatalf("读 key: %v", err)
		}
		key, ok := kt.(string)
		if !ok {
			t.Fatalf("key 不是字符串: %v", kt)
		}
		seen[key]++
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			t.Fatalf("读 key %s 的值: %v", key, err)
		}
	}
	if _, err := dec.Token(); err != nil {
		t.Fatalf("读结束 token: %v", err)
	}

	for _, key := range []string{"speed_tok_per_sec", "speed_samples", "refreshed_at", "session_capped"} {
		if seen[key] != 1 {
			t.Fatalf("顶层键 %s 出现 %d 次，期望 1 次；JSON=%s", key, seen[key], b)
		}
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	var rate float64
	if err := json.Unmarshal(top["speed_tok_per_sec"], &rate); err != nil || rate != 123.4 {
		t.Fatalf("speed_tok_per_sec=%s err=%v", top["speed_tok_per_sec"], err)
	}
	var samples int
	if err := json.Unmarshal(top["speed_samples"], &samples); err != nil || samples != 7 {
		t.Fatalf("speed_samples=%s err=%v", top["speed_samples"], err)
	}
	var refreshedAt string
	if err := json.Unmarshal(top["refreshed_at"], &refreshedAt); err != nil || refreshedAt != "2026-12-14T10:00:00Z" {
		t.Fatalf("refreshed_at=%s err=%v", top["refreshed_at"], err)
	}
	var capped bool
	if err := json.Unmarshal(top["session_capped"], &capped); err != nil || !capped {
		t.Fatalf("session_capped=%s err=%v", top["session_capped"], err)
	}
}
