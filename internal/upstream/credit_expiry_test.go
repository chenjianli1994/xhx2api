package upstream

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

func dailyGrantBill(exp time.Time, points int) map[string]any {
	return map[string]any{
		"biz_type":  "daily_grant",
		"points":    points,
		"expire_at": exp.Format(time.RFC3339),
	}
}

// 每日积分的到期批次必须先扣掉已消费部分：消费行没有批次号，按上游 FEFO
// 从最早到期的批次开始扣；扣空的最早批次不该再报「N 分即将到期」。
func TestEarliestBatchExpiryDeductsSpent(t *testing.T) {
	now := time.Now()
	exp1 := now.Add(2 * time.Hour).Truncate(time.Second)
	exp2 := now.Add(24 * time.Hour).Truncate(time.Second)
	exp3 := now.Add(48 * time.Hour).Truncate(time.Second)
	expired := now.Add(-time.Hour).Truncate(time.Second)
	bills := []map[string]any{
		dailyGrantBill(exp1, 300),
		dailyGrantBill(exp2, 300),
		dailyGrantBill(exp3, 300),
		dailyGrantBill(expired, 300),
	}
	body, _ := json.Marshal(map[string]any{"code": 0, "data": map[string]any{"items": bills}})
	c, _ := fakeUpstream(t, map[string]http.HandlerFunc{
		"/points/balance": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"code":0,"data":{"available_points":10500,"daily_points":500,"reward_points":10000}}`)
		},
		"/points/bills": func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(body)
		},
	})
	a := &auth.Auth{Data: auth.Data{UID: "u", AccessToken: "tok"}}
	usage, err := c.UserEntUsageDetailWithExpiry(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if usage.Daily != 500 {
		t.Fatalf("Daily = %d，期望 500", usage.Daily)
	}
	if usage.Expire != exp2.Unix() || usage.ExpirePoints != 200 {
		t.Fatalf("到期批次 = %d/%d 分，期望 %d/200 分（最早一批 300 已被当日消费扣空）",
			usage.Expire, usage.ExpirePoints, exp2.Unix())
	}
	packs, _, err := c.BalancePackages(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	var dailyPack *CreditPackage
	for i := range packs {
		if packs[i].Name == "每日积分" {
			dailyPack = &packs[i]
		}
	}
	if dailyPack == nil || dailyPack.Expire != exp2.Unix() {
		t.Fatalf("构成页每日批次到期 = %+v，期望 %d", packs, exp2.Unix())
	}
}

func TestEarliestBatchExpiryNoDeductionOrAllConsumed(t *testing.T) {
	now := time.Now()
	exp1 := now.Add(2 * time.Hour).Truncate(time.Second)
	exp2 := now.Add(24 * time.Hour).Truncate(time.Second)
	bills := []map[string]any{
		dailyGrantBill(exp2, 300),
		dailyGrantBill(exp1, 300),
	}
	body, _ := json.Marshal(map[string]any{"code": 0, "data": map[string]any{"items": bills}})
	cases := []struct {
		name       string
		daily      int64
		wantExpire int64
		wantPoints int64
	}{
		{"未发生消费", 600, exp1.Unix(), 300},
		{"全部用完", 0, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := fakeUpstream(t, map[string]http.HandlerFunc{
				"/points/balance": func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprintf(w, `{"code":0,"data":{"available_points":%d,"daily_points":%d}}`, tc.daily+10000, tc.daily)
				},
				"/points/bills": func(w http.ResponseWriter, r *http.Request) {
					_, _ = w.Write(body)
				},
			})
			a := &auth.Auth{Data: auth.Data{UID: "u", AccessToken: "tok"}}
			usage, err := c.UserEntUsageDetailWithExpiry(context.Background(), a)
			if err != nil {
				t.Fatal(err)
			}
			if usage.Expire != tc.wantExpire || usage.ExpirePoints != tc.wantPoints {
				t.Fatalf("到期批次 = %d/%d 分，期望 %d/%d 分",
					usage.Expire, usage.ExpirePoints, tc.wantExpire, tc.wantPoints)
			}
		})
	}
}

// 顶部到期卡片按 1/3/7 天累进汇总；FEFO 扣减后的剩余才计入，扣空的批次不算。
func TestExpirySummaryBuckets(t *testing.T) {
	now := time.Now()
	bills := []map[string]any{
		dailyGrantBill(now.Add(2*time.Hour).Truncate(time.Second), 300),
		dailyGrantBill(now.Add(36*time.Hour).Truncate(time.Second), 300),
		dailyGrantBill(now.Add(5*24*time.Hour).Truncate(time.Second), 300),
		dailyGrantBill(now.Add(9*24*time.Hour).Truncate(time.Second), 300),
	}
	body, _ := json.Marshal(map[string]any{"code": 0, "data": map[string]any{"items": bills}})
	cases := []struct {
		name                   string
		daily                  int64
		want1d, want3d, want7d int64
		wantEarliestPoints     int64
	}{
		{"无消费", 1200, 300, 600, 900, 300},
		{"最早一批被扣空", 900, 0, 300, 600, 300},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := fakeUpstream(t, map[string]http.HandlerFunc{
				"/points/bills": func(w http.ResponseWriter, r *http.Request) {
					_, _ = w.Write(body)
				},
			})
			a := &auth.Auth{Data: auth.Data{UID: "u", AccessToken: "tok"}}
			sum := c.ExpirySummary(context.Background(), a, tc.daily)
			if sum.Within1d != tc.want1d || sum.Within3d != tc.want3d || sum.Within7d != tc.want7d {
				t.Fatalf("到期分布 = %d/%d/%d，期望 %d/%d/%d",
					sum.Within1d, sum.Within3d, sum.Within7d, tc.want1d, tc.want3d, tc.want7d)
			}
			if sum.EarliestPoints != tc.wantEarliestPoints {
				t.Fatalf("最早批次剩余 = %d，期望 %d", sum.EarliestPoints, tc.wantEarliestPoints)
			}
		})
	}
}
