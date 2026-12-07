// accountorder.go 账号显示顺序（只影响面板展示，不影响选号）。
//
// 移植自 codearts-manager 的 accountorder：用户对「哪个号排在最上面」有稳定的
// 期待（常用号置顶、故障号压底），而账号池的 order 是按导入顺序固定的。
// 顺序存服务端而不是浏览器 localStorage：面板换台机器打开应该还是同一个顺序。
//
// 两条硬约束（都来自 codearts 的踩坑）：
//  1. 坏数据不能抛错——顺序只是展示偏好，读不出来就退回池内顺序，绝不能因此
//     让账号页 500；
//  2. 不在顺序里的账号追加到末尾——放最前会把用户排好的顺序整体挤下屏。
package panel

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/rsfree/xhx2api/internal/pool"
)

// maxOrderEntries 是顺序数组的上限：防止有人塞一个几十万条的文件把面板打满。
const maxOrderEntries = 5000

// accountOrder 是持久化的 uid 顺序。
type accountOrder struct {
	mu   sync.RWMutex
	path string
	uids []string
}

// newAccountOrder 从 dataDir 读顺序（文件不存在 = 空顺序）。
func newAccountOrder(dataDir string) *accountOrder {
	o := &accountOrder{}
	if dataDir != "" {
		o.path = filepath.Join(dataDir, "accounts-order.json")
		o.load()
	}
	return o
}

// load 读磁盘；任何异常都降级成空顺序（见文件头约束 1）。
func (o *accountOrder) load() {
	raw, err := os.ReadFile(o.path)
	if err != nil {
		return
	}
	var payload struct {
		UIDs []string `json:"uids"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return
	}
	uids, err := normalizeOrder(payload.UIDs)
	if err != nil {
		return
	}
	o.uids = uids
}

// normalizeOrder 校验并清洗顺序数组。
//
// 规则与 codearts 一致：必须是字符串数组、逐项 strip、重复项保留首次出现（不动声色地
// 去掉重复比报错好：重复只是用户误操作）、超上限截断。
func normalizeOrder(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		uid := strings.TrimSpace(raw)
		if uid == "" {
			continue
		}
		if seen[uid] {
			continue
		}
		seen[uid] = true
		out = append(out, uid)
		if len(out) >= maxOrderEntries {
			break
		}
	}
	return out, nil
}

// List 返回顺序副本。
func (o *accountOrder) List() []string {
	if o == nil {
		return nil
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	out := make([]string, len(o.uids))
	copy(out, o.uids)
	return out
}

// Set 校验、保存并落盘（原子替换）。
func (o *accountOrder) Set(uids []string) ([]string, error) {
	if o == nil {
		return nil, nil
	}
	clean, err := normalizeOrder(uids)
	if err != nil {
		return nil, err
	}
	o.mu.Lock()
	o.uids = clean
	o.mu.Unlock()
	if o.path == "" {
		return clean, nil
	}
	raw, mErr := json.MarshalIndent(struct {
		UIDs []string `json:"uids"`
	}{clean}, "", "  ")
	if mErr != nil {
		return nil, mErr
	}
	if err := os.MkdirAll(filepath.Dir(o.path), 0o700); err != nil {
		return nil, err
	}
	tmp := o.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, o.path); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	return clean, nil
}

// Apply 按顺序重排账号；不在顺序里的账号保持原有相对顺序追加到末尾。
//
// 注意这里排的是**副本**：调用方拿到的 Entry 是值切片，重排不会影响池本身
// （池内 order 决定轮转起点，面板展示顺序绝不能污染它）。
func (o *accountOrder) Apply(entries []pool.Entry) []pool.Entry {
	rank := map[string]int{}
	if o != nil {
		o.mu.RLock()
		for i, uid := range o.uids {
			if _, dup := rank[uid]; !dup {
				rank[uid] = i
			}
		}
		o.mu.RUnlock()
	}
	if len(rank) == 0 {
		return entries
	}
	out := make([]pool.Entry, len(entries))
	copy(out, entries)
	pos := func(e pool.Entry) int {
		if r, ok := rank[e.UID]; ok {
			return r
		}
		return maxOrderEntries // 不在顺序里的统一排到最后
	}
	// 稳定插入排序：账号数量级是几十，比 sort.Slice 更不容易引入「同 rank 抖动」。
	for i := 1; i < len(out); i++ {
		cur := out[i]
		j := i - 1
		for j >= 0 && pos(out[j]) > pos(cur) {
			out[j+1] = out[j]
			j--
		}
		out[j+1] = cur
	}
	return out
}

// Move 把 uid 在顺序里上移/下移一位，返回新顺序（供「上移/下移」按钮用）。
//
// 先把当前完整账号列表传进来：顺序里可能还没有这个号（新导入的），
// 这时以当前展示顺序为基准重建，用户点一次按钮就得到预期结果。
func (o *accountOrder) Move(all []string, uid string, delta int) ([]string, error) {
	if o == nil {
		return nil, nil
	}
	cur := o.ApplyToUIDs(all)
	idx := -1
	for i, id := range cur {
		if id == uid {
			idx = i
			break
		}
	}
	if idx < 0 {
		return cur, nil
	}
	target := idx + delta
	if target < 0 || target >= len(cur) {
		return cur, nil
	}
	cur[idx], cur[target] = cur[target], cur[idx]
	return o.Set(cur)
}

// ApplyToUIDs 把顺序套到 uid 列表上（Move 用它拿「当前生效顺序」）。
func (o *accountOrder) ApplyToUIDs(all []string) []string {
	rank := map[string]int{}
	if o != nil {
		o.mu.RLock()
		for i, uid := range o.uids {
			if _, dup := rank[uid]; !dup {
				rank[uid] = i
			}
		}
		o.mu.RUnlock()
	}
	out := make([]string, len(all))
	copy(out, all)
	pos := func(uid string) int {
		if r, ok := rank[uid]; ok {
			return r
		}
		return maxOrderEntries
	}
	for i := 1; i < len(out); i++ {
		cur := out[i]
		j := i - 1
		for j >= 0 && pos(out[j]) > pos(cur) {
			out[j+1] = out[j]
			j--
		}
		out[j+1] = cur
	}
	return out
}
