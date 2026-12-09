package upstream

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

// todayCST 返回东八区「今天」的指定时刻（RFC3339）。
//
// 流水时间不能写死日期：PointAudit 只统计「今天」的行，写死 2026-12-07 的用例
// 隔一天跑就全变 0——测试会随时间腐烂，而不是因为代码改坏。
func todayCST(hh, mm, ss int) string {
	zone := time.FixedZone("CST", 8*3600)
	now := time.Now().In(zone)
	return time.Date(now.Year(), now.Month(), now.Day(), hh, mm, ss, 0, zone).Format(time.RFC3339)
}

// 2026-12-07 实测复现的 bug：积分页把「已领过」的一次性奖励显示成「可补领」，
// 点下去上游幂等回 granted=false，用户看到「没有可补领的奖励」。
//
// 根因是 PointAudit 用 type=all 的最近 100 条流水判「领没领过」——重度账号一天
// 几百次对话，100 条只覆盖几小时，今天 10:00 领的奖励到 22:00 已被消费行挤出去。
// 修法：来源归类改走 type=income（只含发放行）。
func TestPointAuditSourcesIgnoreSpendFlood(t *testing.T) {
	var sawIncome, sawAll bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/balance"):
			_, _ = w.Write([]byte(`{"code":0,"data":{"available_points":8831,"daily_points":0,"monthly_points":0,"reward_points":8831,"topup_points":0}}`))
		case strings.HasSuffix(r.URL.Path, "/bills"):
			var items []map[string]any
			if r.URL.Query().Get("type") == "income" {
				sawIncome = true
				items = []map[string]any{
					{"points": 3000, "event_name": "移动端登录奖励", "biz_type": "reward_grant", "created_at": todayCST(10, 44, 8)},
					{"points": 3000, "event_name": "桌面端登录奖励", "biz_type": "reward_grant", "created_at": todayCST(10, 0, 23)},
					{"points": 300, "event_name": "每日积分发放", "biz_type": "daily_grant", "created_at": todayCST(10, 0, 23)},
					{"points": 3000, "event_name": "新人注册礼包", "biz_type": "reward_grant", "created_at": todayCST(10, 0, 15)},
				}
			} else {
				sawAll = true
				// 100 条全是消费：模拟重度账号把窗口打满。
				for i := 0; i < 100; i++ {
					items = append(items, map[string]any{
						"points": -5, "event_name": "扣除 LLM 对话积分", "biz_type": "consume",
						"created_at": todayCST(22, 0, 0),
					})
				}
			}
			b, _ := json.Marshal(map[string]any{"code": 0, "data": map[string]any{"items": items}})
			_, _ = w.Write(b)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := New()
	c.SetAPIHosts(srv.URL, srv.URL)
	a := &auth.Auth{Data: auth.Data{UID: "u-1", AccessToken: "tok"}}

	audit, err := c.PointAudit(context.Background(), a)
	if err != nil {
		t.Fatalf("PointAudit: %v", err)
	}
	if !sawIncome {
		t.Fatal("PointAudit 没有发 type=income 的流水请求：来源归类仍会被消费行挤爆")
	}
	if !sawAll {
		t.Fatal("PointAudit 没有发 type=all 的流水请求：消耗统计会缺数据")
	}

	want := map[string]struct {
		claimed bool
		points  int64
	}{
		"new_user":      {true, 3000},
		"desktop_login": {true, 3000},
		"mobile_login":  {true, 3000},
		"daily":         {true, 300},
	}
	for _, s := range audit.Sources {
		w, ok := want[s.Key]
		if !ok {
			if s.Claimed {
				t.Errorf("来源 %s 不该被判已领（points=%d）", s.Key, s.Points)
			}
			continue
		}
		if s.Claimed != w.claimed || s.Points != w.points {
			t.Errorf("来源 %s: claimed=%v points=%d，期望 claimed=%v points=%d",
				s.Key, s.Claimed, s.Points, w.claimed, w.points)
		}
	}
	// 消耗仍按 type=all 统计：100 条 × 5 分。
	if audit.SpentToday != 500 {
		t.Errorf("SpentToday = %d，期望 500", audit.SpentToday)
	}
	if audit.Remain != 8831 {
		t.Errorf("Remain = %d，期望 8831", audit.Remain)
	}
}

// income 拉不到时要退回 all 的行判定（旧行为兜底，不能因为一次失败就全判「未领」）。
func TestPointAuditFallsBackWhenIncomeFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/balance"):
			_, _ = w.Write([]byte(`{"code":0,"data":{"available_points":100,"reward_points":100}}`))
		case strings.HasSuffix(r.URL.Path, "/bills"):
			if r.URL.Query().Get("type") == "income" {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"code":500000,"message":"boom"}`))
				return
			}
			b, _ := json.Marshal(map[string]any{"code": 0, "data": map[string]any{"items": []map[string]any{
				{"points": 3000, "event_name": "桌面端登录奖励", "biz_type": "reward_grant", "created_at": todayCST(10, 0, 23)},
			}}})
			_, _ = w.Write(b)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := New()
	c.SetAPIHosts(srv.URL, srv.URL)
	a := &auth.Auth{Data: auth.Data{UID: "u-2", AccessToken: "tok"}}

	audit, err := c.PointAudit(context.Background(), a)
	if err != nil {
		t.Fatalf("PointAudit: %v", err)
	}
	for _, s := range audit.Sources {
		if s.Key == "desktop_login" && !s.Claimed {
			t.Fatal("income 失败时应退回 all 的行判定，桌面端奖励不该被判未领")
		}
	}
}
