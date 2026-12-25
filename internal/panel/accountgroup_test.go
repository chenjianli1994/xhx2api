package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAccountGroupStorePersistsAndNormalizes(t *testing.T) {
	dir := t.TempDir()
	g := newAccountGroups(dir)
	name, err := g.Create("  主力  ")
	if err != nil {
		t.Fatalf("建组失败: %v", err)
	}
	if name != "主力" {
		t.Fatalf("组名未清洗: %q", name)
	}
	if _, err := g.Create("主力"); err == nil {
		t.Fatal("同名分组应报错")
	}
	if _, err := g.Create("__all__"); err == nil {
		t.Fatal("保留字应被拒绝")
	}
	if _, err := g.Create(strings.Repeat("长", maxGroupNameRunes+1)); err == nil {
		t.Fatal("超长组名应被拒绝")
	}
	if err := g.Assign("u1", " 主力 "); err != nil {
		t.Fatalf("归属失败: %v", err)
	}
	if err := g.Assign("u2", "不存在"); err == nil {
		t.Fatal("归属到不存在的分组应报错")
	}

	// 重新读盘：换一个实例模拟进程重启，归属必须还在。
	reloaded := newAccountGroups(dir)
	if got := reloaded.Of("u1"); got != "主力" {
		t.Fatalf("重读后归属=%q，期望 主力", got)
	}
	if names := reloaded.List(); len(names) != 1 || names[0] != "主力" {
		t.Fatalf("重读后分组=%v", names)
	}

	newName, err := reloaded.Rename("主力", "备用")
	if err != nil {
		t.Fatalf("改名失败: %v", err)
	}
	if newName != "备用" || reloaded.Of("u1") != "备用" {
		t.Fatalf("改名后=(%q, %q)，期望 (备用, 备用)", newName, reloaded.Of("u1"))
	}
	if err := reloaded.Delete("备用"); err != nil {
		t.Fatalf("删除失败: %v", err)
	}
	if reloaded.Of("u1") != "" || len(reloaded.List()) != 0 {
		t.Fatalf("删除后仍有残留: %q %v", reloaded.Of("u1"), reloaded.List())
	}
	if again := newAccountGroups(dir); again.Of("u1") != "" || len(again.List()) != 0 {
		t.Fatal("删除未落盘")
	}
}

func TestAccountGroupToggleWholeGroup(t *testing.T) {
	pn, p, _ := newSpeedPanel(t, false)
	if _, err := pn.groups.Create("主力"); err != nil {
		t.Fatalf("建组失败: %v", err)
	}
	for _, uid := range []string{"u1", "u2"} {
		if err := pn.groups.Assign(uid, "主力"); err != nil {
			t.Fatalf("归属 %s 失败: %v", uid, err)
		}
	}
	// 一个已禁用、一个已暂停：整组开启必须把两种状态都恢复，否则按钮看似成功、
	// 实际仍有账号不参与调度。
	p.SetDisabled("u1", true)
	p.SetPaused("u2", true)

	call := func(disabled bool) map[string]any {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"name": "主力", "disabled": disabled})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/panel/api/accounts/groups/toggle", strings.NewReader(string(body)))
		pn.accountGroupToggle(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("toggle(%v) 状态=%d body=%s", disabled, rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("解析响应失败: %v", err)
		}
		return out
	}

	out := call(false)
	if out["total"].(float64) != 2 || out["applied"].(float64) != 2 {
		t.Fatalf("整组开启计数=%v", out)
	}
	for _, e := range p.List() {
		if e.Disabled || e.Paused {
			t.Fatalf("%s 开启后仍 disabled=%v paused=%v", e.UID, e.Disabled, e.Paused)
		}
	}

	out = call(true)
	if out["applied"].(float64) != 2 {
		t.Fatalf("整组关闭计数=%v", out)
	}
	for _, e := range p.List() {
		if !e.Disabled {
			t.Fatalf("%s 关闭后 disabled=false", e.UID)
		}
	}

	// 分组归属要出现在账号视图里（账号列第二行的分组入口靠它渲染）。
	views := viewsByUID(pn.accountViews(p.List()))
	if views["u1"].Group != "主力" {
		t.Fatalf("accountView.Group=%q，期望 主力", views["u1"].Group)
	}
}

func TestAccountGroupEndpointsRejectBadInput(t *testing.T) {
	pn, _, _ := newSpeedPanel(t, false)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/accounts/u1/group", strings.NewReader(`{"group":"不存在"}`))
	req.SetPathValue("uid", "u1")
	pn.accountGroupAssign(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("归属到不存在分组状态=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/panel/api/accounts/groups/toggle", strings.NewReader(`{"name":"不存在","disabled":true}`))
	pn.accountGroupToggle(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在分组 toggle 状态=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAccountsBatchAssignsGroup(t *testing.T) {
	pn, _, _ := newSpeedPanel(t, false)
	if _, err := pn.groups.Create("主力"); err != nil {
		t.Fatalf("建组失败: %v", err)
	}
	body := `{"action":"group","uids":["u1","u2","missing"],"group":"主力"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/accounts/batch", strings.NewReader(body))
	pn.accountsBatch(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("批量归组状态=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Succeeded int                 `json:"succeeded"`
		Results   []batchActionResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if out.Succeeded != 2 {
		t.Fatalf("成功数=%d，期望 2（missing 应单独失败）", out.Succeeded)
	}
	if pn.groups.Of("u1") != "主力" || pn.groups.Of("u2") != "主力" {
		t.Fatalf("批量归属未落盘: u1=%q u2=%q", pn.groups.Of("u1"), pn.groups.Of("u2"))
	}
	// 不存在的分组必须是 400，不能先写一半再报错。
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/panel/api/accounts/batch", strings.NewReader(`{"action":"group","uids":["u1"],"group":"不存在"}`))
	pn.accountsBatch(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("不存在分组批量归属状态=%d body=%s", rec.Code, rec.Body.String())
	}
}
