// accountgroup.go 账号分组：给账号页提供「按组查看」与「按组一键开关调度」。
//
// 分组是纯展示偏好，不进 pool.Entry、也不进 auths/*.json：
//  1. 凭证文件只保存上游身份，改分组不该让凭证文件产生 diff；
//  2. 池状态文件会被热加载/落盘，混进展示字段会让池的职责变模糊；
//  3. 与 accounts-order.json 一样存 panel 的 DataDir，换台机器打开面板仍是同一套分组。
//
// 坏数据一律降级为空分组（同 accountorder 的约束）：分组读不出来不能让账号页 500。
package panel

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	// maxGroupNameRunes 限制分组名长度：分组条是单行 chips，名字太长会把开关挤出去。
	maxGroupNameRunes = 24
	// maxAccountGroups 防止有人塞一个超大分组文件把面板打满。
	maxAccountGroups = 200
)

// errGroupStore 区分「用户输入不合法」（400）与「落盘失败」（500）。
var errGroupStore = errors.New("分组存储失败")

type accountGroupFile struct {
	Order  []string          `json:"order"`
	Assign map[string]string `json:"assign"`
}

// accountGroups 是持久化的「组名顺序 + uid→组名」映射。
//
// 只存组名顺序与归属，不存成员数组：成员由当前池里的账号反查，
// 账号被删后不会留下一个看不见的幽灵成员。
type accountGroups struct {
	mu     sync.RWMutex
	path   string
	order  []string
	assign map[string]string
}

func newAccountGroups(dataDir string) *accountGroups {
	g := &accountGroups{assign: map[string]string{}}
	if dataDir != "" {
		g.path = filepath.Join(dataDir, "account-groups.json")
		g.load()
	}
	return g
}

// load 读磁盘；任何异常都降级为空分组。
func (g *accountGroups) load() {
	raw, err := os.ReadFile(g.path)
	if err != nil {
		return
	}
	var payload accountGroupFile
	if json.Unmarshal(raw, &payload) != nil {
		return
	}
	order := make([]string, 0, len(payload.Order))
	seen := make(map[string]bool, len(payload.Order))
	for _, rawName := range payload.Order {
		name, err := normalizeGroupName(rawName)
		if err != nil || seen[name] || len(order) >= maxAccountGroups {
			continue
		}
		seen[name] = true
		order = append(order, name)
	}
	assign := make(map[string]string, len(payload.Assign))
	for uid, name := range payload.Assign {
		uid = strings.TrimSpace(uid)
		name = strings.TrimSpace(name)
		if uid == "" || !seen[name] {
			continue
		}
		assign[uid] = name
	}
	g.order, g.assign = order, assign
}

// List 返回组名副本（按创建顺序）。
func (g *accountGroups) List() []string {
	if g == nil {
		return nil
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]string, len(g.order))
	copy(out, g.order)
	return out
}

// Assignments 返回 uid→组名副本，供一键开关按组筛账号。
func (g *accountGroups) Assignments() map[string]string {
	if g == nil {
		return nil
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make(map[string]string, len(g.assign))
	for uid, name := range g.assign {
		out[uid] = name
	}
	return out
}

// Of 返回账号所在分组（空串 = 未分组）。
func (g *accountGroups) Of(uid string) string {
	if g == nil {
		return ""
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.assign[uid]
}

// Exists 报告分组是否存在。
func (g *accountGroups) Exists(name string) bool {
	if g == nil {
		return false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, n := range g.order {
		if n == name {
			return true
		}
	}
	return false
}

// Create 新建分组。返回清洗后的组名。
func (g *accountGroups) Create(raw string) (string, error) {
	if g == nil {
		return "", errors.New("分组存储未初始化")
	}
	name, err := normalizeGroupName(raw)
	if err != nil {
		return "", err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, n := range g.order {
		if n == name {
			return "", fmt.Errorf("分组「%s」已存在", name)
		}
	}
	if len(g.order) >= maxAccountGroups {
		return "", fmt.Errorf("分组数量最多 %d 个", maxAccountGroups)
	}
	order := append(append([]string{}, g.order...), name)
	if err := g.saveLocked(order, g.assign); err != nil {
		return "", err
	}
	g.order = order
	return name, nil
}

// Rename 改名并同步所有成员的归属。
func (g *accountGroups) Rename(oldRaw, newRaw string) (string, error) {
	if g == nil {
		return "", errors.New("分组存储未初始化")
	}
	oldName := strings.TrimSpace(oldRaw)
	newName, err := normalizeGroupName(newRaw)
	if err != nil {
		return "", err
	}
	if oldName == newName {
		return newName, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !containsGroup(g.order, oldName) {
		return "", fmt.Errorf("分组「%s」不存在", oldName)
	}
	if containsGroup(g.order, newName) {
		return "", fmt.Errorf("分组「%s」已存在", newName)
	}
	order := make([]string, len(g.order))
	for i, n := range g.order {
		if n == oldName {
			order[i] = newName
		} else {
			order[i] = n
		}
	}
	assign := make(map[string]string, len(g.assign))
	for uid, name := range g.assign {
		if name == oldName {
			name = newName
		}
		assign[uid] = name
	}
	if err := g.saveLocked(order, assign); err != nil {
		return "", err
	}
	g.order, g.assign = order, assign
	return newName, nil
}

// Delete 删除分组；成员回到未分组，账号本身不动。
func (g *accountGroups) Delete(raw string) error {
	if g == nil {
		return errors.New("分组存储未初始化")
	}
	name := strings.TrimSpace(raw)
	g.mu.Lock()
	defer g.mu.Unlock()
	if !containsGroup(g.order, name) {
		return fmt.Errorf("分组「%s」不存在", name)
	}
	order := make([]string, 0, len(g.order)-1)
	for _, n := range g.order {
		if n != name {
			order = append(order, n)
		}
	}
	assign := make(map[string]string, len(g.assign))
	for uid, n := range g.assign {
		if n != name {
			assign[uid] = n
		}
	}
	if err := g.saveLocked(order, assign); err != nil {
		return err
	}
	g.order, g.assign = order, assign
	return nil
}

// Assign 设置账号归属；rawGroup 为空表示移出分组。
func (g *accountGroups) Assign(uid, rawGroup string) error {
	if g == nil {
		return errors.New("分组存储未初始化")
	}
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return errors.New("缺少账号 uid")
	}
	name := ""
	if strings.TrimSpace(rawGroup) != "" {
		var err error
		name, err = normalizeGroupName(rawGroup)
		if err != nil {
			return err
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if name != "" && !containsGroup(g.order, name) {
		return fmt.Errorf("分组「%s」不存在", name)
	}
	assign := make(map[string]string, len(g.assign))
	for id, n := range g.assign {
		assign[id] = n
	}
	if name == "" {
		delete(assign, uid)
	} else {
		assign[uid] = name
	}
	if err := g.saveLocked(g.order, assign); err != nil {
		return err
	}
	g.assign = assign
	return nil
}

// AssignMany 把一批账号一次性加入同一分组；rawGroup 为空表示移出分组。
// 批量操作只写一次盘：200 个账号逐个 Assign 会把整份 JSON 重写 200 次，
// 中途失败还会留下半组状态。这里先校验组名，再复制归属表，最后一次原子落盘。
func (g *accountGroups) AssignMany(uids []string, rawGroup string) error {
	if g == nil {
		return errors.New("分组存储未初始化")
	}
	name := ""
	if strings.TrimSpace(rawGroup) != "" {
		var err error
		name, err = normalizeGroupName(rawGroup)
		if err != nil {
			return err
		}
	}
	clean := make([]string, 0, len(uids))
	for _, uid := range uids {
		if uid = strings.TrimSpace(uid); uid != "" {
			clean = append(clean, uid)
		}
	}
	if len(clean) == 0 {
		return errors.New("没有可归属的账号")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if name != "" && !containsGroup(g.order, name) {
		return fmt.Errorf("分组「%s」不存在", name)
	}
	assign := make(map[string]string, len(g.assign)+len(clean))
	for id, n := range g.assign {
		assign[id] = n
	}
	for _, uid := range clean {
		if name == "" {
			delete(assign, uid)
		} else {
			assign[uid] = name
		}
	}
	if err := g.saveLocked(g.order, assign); err != nil {
		return err
	}
	g.assign = assign
	return nil
}

// saveLocked 原子写盘；调用方必须持有写锁。
func (g *accountGroups) saveLocked(order []string, assign map[string]string) error {
	if g.path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(accountGroupFile{Order: order, Assign: assign}, "", "  ")
	if err != nil {
		return fmt.Errorf("%w: %v", errGroupStore, err)
	}
	if err := os.MkdirAll(filepath.Dir(g.path), 0o700); err != nil {
		return fmt.Errorf("%w: %v", errGroupStore, err)
	}
	tmp := g.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("%w: %v", errGroupStore, err)
	}
	if err := os.Rename(tmp, g.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("%w: %v", errGroupStore, err)
	}
	return nil
}

func containsGroup(order []string, name string) bool {
	for _, n := range order {
		if n == name {
			return true
		}
	}
	return false
}

// normalizeGroupName 清洗组名：去首尾空白、限长、拒绝控制字符与前端保留值。
func normalizeGroupName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", errors.New("分组名不能为空")
	}
	if !utf8.ValidString(name) {
		return "", errors.New("分组名包含非法字符")
	}
	if utf8.RuneCountInString(name) > maxGroupNameRunes {
		return "", fmt.Errorf("分组名最多 %d 个字", maxGroupNameRunes)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", errors.New("分组名不能包含换行或控制字符")
		}
	}
	if name == "__all__" || name == "__none__" {
		return "", errors.New("分组名不能用保留字")
	}
	return name, nil
}

// writeGroupErr 把分组错误映射成 HTTP 状态：用户输入 400，落盘失败 500。
func writeGroupErr(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	if errors.Is(err, errGroupStore) {
		status = http.StatusInternalServerError
	}
	writeErr(w, status, err.Error())
}

func (p *Panel) accountGroupCreate(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &payload); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	name, err := p.groups.Create(payload.Name)
	if err != nil {
		writeGroupErr(w, err)
		return
	}
	log.Printf("[panel] 新建账号分组：%s", name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name})
}

func (p *Panel) accountGroupRename(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Name    string `json:"name"`
		NewName string `json:"new_name"`
	}
	if err := decodeJSON(r, &payload); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	name, err := p.groups.Rename(payload.Name, payload.NewName)
	if err != nil {
		writeGroupErr(w, err)
		return
	}
	log.Printf("[panel] 账号分组改名：%s → %s", strings.TrimSpace(payload.Name), name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name})
}

func (p *Panel) accountGroupDelete(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &payload); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := p.groups.Delete(payload.Name); err != nil {
		writeGroupErr(w, err)
		return
	}
	log.Printf("[panel] 删除账号分组：%s", strings.TrimSpace(payload.Name))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (p *Panel) accountGroupAssign(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if p.cfg.Pool.AuthByUID(uid) == nil {
		writeErr(w, http.StatusNotFound, "账号不存在")
		return
	}
	var payload struct {
		Group string `json:"group"`
	}
	if err := decodeJSON(r, &payload); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := p.groups.Assign(uid, payload.Group); err != nil {
		writeGroupErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "group": p.groups.Of(uid)})
}

// accountGroupToggle 一键开关整组账号的调度开关。
//
// 与单行开关保持同一语义：关 = SetDisabled(true)（只退出选号）；
// 开 = Revive（清冷却/熔断并恢复暂停），否则「打开」后仍可能因为旧的冷却状态
// 继续不参与调度，按钮看起来没生效。
func (p *Panel) accountGroupToggle(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Name     string `json:"name"`
		Disabled bool   `json:"disabled"`
	}
	if err := decodeJSON(r, &payload); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(payload.Name)
	if name == "" {
		writeErr(w, http.StatusBadRequest, "缺少分组名")
		return
	}
	if !p.groups.Exists(name) {
		writeErr(w, http.StatusNotFound, "分组不存在: "+name)
		return
	}
	assign := p.groups.Assignments()
	total, applied := 0, 0
	for _, e := range p.cfg.Pool.List() {
		if assign[e.UID] != name {
			continue
		}
		total++
		var ok bool
		if payload.Disabled {
			ok = p.cfg.Pool.SetDisabled(e.UID, true)
		} else {
			ok = p.cfg.Pool.Revive(e.UID)
		}
		if ok {
			applied++
		}
	}
	action := "开启"
	if payload.Disabled {
		action = "关闭"
	}
	log.Printf("[panel] 分组 %s 一键%s调度：%d/%d 个账号", name, action, applied, total)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "name": name, "disabled": payload.Disabled,
		"total": total, "applied": applied,
	})
}
