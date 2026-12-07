package panel

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rsfree/xhx2api/internal/pool"
)

func entries(uids ...string) []pool.Entry {
	out := make([]pool.Entry, 0, len(uids))
	for _, uid := range uids {
		out = append(out, pool.Entry{UID: uid})
	}
	return out
}

func uidsOf(es []pool.Entry) []string {
	out := make([]string, 0, len(es))
	for _, e := range es {
		out = append(out, e.UID)
	}
	return out
}

// 未知 uid 必须追加到末尾：放到最前会把用户排好的顺序整体挤下屏。
func TestOrderApplyAppendsUnknownAtEnd(t *testing.T) {
	o := newAccountOrder("")
	if _, err := o.Set([]string{"c", "a"}); err != nil {
		t.Fatal(err)
	}
	got := uidsOf(o.Apply(entries("a", "b", "c", "d")))
	want := []string{"c", "a", "b", "d"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}

// 去重保首次出现、丢弃空串、超上限截断。
func TestNormalizeOrder(t *testing.T) {
	got, err := normalizeOrder([]string{"a", "", "b", "a", "  "})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("got %v", got)
	}
	big := make([]string, 0, maxOrderEntries+10)
	for i := 0; i < maxOrderEntries+10; i++ {
		big = append(big, "u"+string(rune('a'+i%26))+string(rune('a'+i/26%26)))
	}
	trimmed, _ := normalizeOrder(big)
	if len(trimmed) > maxOrderEntries {
		t.Fatalf("未截断: %d", len(trimmed))
	}
}

// 坏文件不能抛错，只能退回池内顺序（展示偏好不该让账号页 500）。
func TestOrderBadFileFallsBackToPoolOrder(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "accounts-order.json")
	if err := os.WriteFile(path, []byte("{不是 json"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := newAccountOrder(dir)
	if list := o.List(); len(list) != 0 {
		t.Fatalf("坏文件应当读成空顺序，得到 %v", list)
	}
	got := uidsOf(o.Apply(entries("b", "a")))
	if got[0] != "b" || got[1] != "a" {
		t.Fatalf("应当保持池顺序，得到 %v", got)
	}
}

// Move 边界：第一位再上移不动、最后一位再下移不动、未知 uid 原样返回。
func TestOrderMoveEdgeCases(t *testing.T) {
	o := newAccountOrder("")
	if _, err := o.Set([]string{"a", "b", "c"}); err != nil {
		t.Fatal(err)
	}
	all := []string{"a", "b", "c"}

	got, err := o.Move(all, "a", -1)
	if err != nil {
		t.Fatal(err)
	}
	if got[0] != "a" {
		t.Fatalf("首位上移不该变: %v", got)
	}
	got, _ = o.Move(all, "c", 1)
	if got[2] != "c" {
		t.Fatalf("末位下移不该变: %v", got)
	}
	got, _ = o.Move(all, "b", -1)
	if got[0] != "b" || got[1] != "a" || got[2] != "c" {
		t.Fatalf("b 上移结果: %v", got)
	}
	got, _ = o.Move(all, "不存在", 1)
	if len(got) != 3 {
		t.Fatalf("未知 uid 应原样返回: %v", got)
	}
}

// 顺序要落盘：换进程打开面板应当还是同一个顺序。
func TestOrderPersists(t *testing.T) {
	dir := t.TempDir()
	o := newAccountOrder(dir)
	if _, err := o.Set([]string{"z", "y"}); err != nil {
		t.Fatal(err)
	}
	again := newAccountOrder(dir)
	if got := again.List(); len(got) != 2 || got[0] != "z" {
		t.Fatalf("重载顺序=%v", got)
	}
}
