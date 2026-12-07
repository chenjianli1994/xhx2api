package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/creditweight"
	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/usage"
)

func newWeightPanel(t *testing.T) (*Panel, *pool.Pool, *creditweight.Feed) {
	t.Helper()
	dir := t.TempDir()
	rec := usage.New(dir + "/usage.json")
	feed := creditweight.NewFeed(dir+"/credit-weight-plan.json", rec)
	p := pool.New(pool.Config{StateFile: dir + "/state.json"})
	p.SyncToDir([]*auth.Auth{{Data: auth.Data{UID: "u1", Nickname: "u1", AccessToken: "tok"}}})
	p.SetCreditMultiplier(feed.Multiplier)
	return New(Config{Pool: p, Usage: rec, Credit: feed, DataDir: dir}), p, feed
}

func postWeight(p *Panel, uid, body string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /panel/api/accounts/{uid}/weight", p.accountWeight)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/panel/api/accounts/"+uid+"/weight", strings.NewReader(body)))
	return rec
}

func putPlan(p *Panel, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	p.weightPlanSet(rec, httptest.NewRequest(http.MethodPut, "/panel/api/accounts/weight-plan", strings.NewReader(body)))
	return rec
}

// 权重 0 / 越界必须 400，而不是「顺手改成 1」。
//
// 静默归一化的危害：用户以为设置生效了，实际权重根本没变，
// 再去查选号为什么「不听话」会发现两边都在骗自己。
func TestAccountWeightRejectsInvalidValue(t *testing.T) {
	pn, p, _ := newWeightPanel(t)
	for _, body := range []string{`{"weight":0}`, `{"weight":-1}`, `{"weight":11}`} {
		if rec := postWeight(pn, "u1", body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s 应当 400，得到 %d %s", body, rec.Code, rec.Body.String())
		}
	}
	for _, e := range p.List() {
		if e.WeightManual != 1 {
			t.Fatalf("被拒的请求不该改动权重，得到 %v", e.WeightManual)
		}
	}
}

func TestAccountWeightSets(t *testing.T) {
	pn, p, _ := newWeightPanel(t)
	rec := postWeight(pn, "u1", `{"weight":2.5}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Weight float64 `json:"weight"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Weight != 2.5 {
		t.Fatalf("响应=%s err=%v", rec.Body.String(), err)
	}
	for _, e := range p.List() {
		if e.WeightManual != 2.5 {
			t.Fatalf("WeightManual=%v want 2.5", e.WeightManual)
		}
	}
	if rec := postWeight(pn, "不存在", `{"weight":2}`); rec.Code != http.StatusNotFound {
		t.Fatalf("未知账号应当 404，得到 %d", rec.Code)
	}
}

// 阈值越界必须 400：Normalize 的「回落 5 + 关闭计划」只用于读坏文件，
// 不能拿来接用户输入——那会把「改阈值」变成「悄悄关掉倍率」。
func TestWeightPlanRejectsInvalidThreshold(t *testing.T) {
	pn, _, feed := newWeightPanel(t)
	before := feed.Plan()
	for _, body := range []string{`{"plus_from":-1}`, `{"plus_from":1000001}`} {
		if rec := putPlan(pn, body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s 应当 400，得到 %d %s", body, rec.Code, rec.Body.String())
		}
	}
	if after := feed.Plan(); after != before {
		t.Fatalf("被拒的请求改了计划: %+v → %+v", before, after)
	}
	if rec := putPlan(pn, `{"plus_from":8,"enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
	if got := feed.Plan(); !got.Enabled || got.PlusFrom != 8 {
		t.Fatalf("计划=%+v want enabled, plus_from=8", got)
	}
}

// 空数据必须是 []，不能是 null：前端按长度渲染，null 会打断渲染分支。
func TestAccountsDailyEmptyIsArray(t *testing.T) {
	pn, _, _ := newWeightPanel(t)
	rec := httptest.NewRecorder()
	pn.accountsDaily(rec, httptest.NewRequest(http.MethodGet, "/panel/api/accounts/daily", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, `"daily":null`) {
		t.Fatalf("daily 不能是 null: %s", body)
	}
	if !strings.Contains(body, `"daily":[]`) {
		t.Fatalf("daily 应当是空数组: %s", body)
	}
}
