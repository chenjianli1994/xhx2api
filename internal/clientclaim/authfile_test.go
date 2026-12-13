package clientclaim

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/rsfree/xhx2api/internal/auth"
)

func TestMarshalAuth(t *testing.T) {
	got, err := MarshalAuth(auth.Data{AccessToken: "at-1", RefreshToken: "rt-1"})
	if err != nil {
		t.Fatalf("MarshalAuth: %v", err)
	}
	var f AuthFile
	if err := json.Unmarshal(got, &f); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if f.AccessToken != "at-1" || f.RefreshToken != "rt-1" || f.OfficeIdentity != "personal" {
		t.Fatalf("字段不对: %+v", f)
	}
	// 没有 refresh_token 时不该出现这个键（客户端会拿它去续期，空串会更糟）。
	got2, _ := MarshalAuth(auth.Data{AccessToken: "at-2"})
	var m map[string]any
	_ = json.Unmarshal(got2, &m)
	if _, ok := m["refresh_token"]; ok {
		t.Fatalf("无 refresh_token 时不应写该键: %s", got2)
	}
	if _, err := MarshalAuth(auth.Data{}); err == nil {
		t.Fatal("没有 access_token 应该报错")
	}
}

func TestWriteAuthFileBackupAndReplace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent", "config", "auth.json")

	backup, err := WriteAuthFile(path, []byte(`{"access_token":"old"}`))
	if err != nil {
		t.Fatalf("首次写入: %v", err)
	}
	if backup != "" {
		t.Fatalf("首次写入不该有备份: %q", backup)
	}

	backup, err = WriteAuthFile(path, []byte(`{"access_token":"new"}`))
	if err != nil {
		t.Fatalf("二次写入: %v", err)
	}
	if backup == "" {
		t.Fatal("二次写入应该留下备份")
	}
	if b, err := os.ReadFile(backup); err != nil || string(b) != `{"access_token":"old"}` {
		t.Fatalf("备份内容不对: %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != `{"access_token":"new"}` {
		t.Fatalf("新内容不对: %q err=%v", string(b), err)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatal("不该残留 .tmp")
	}
}

func TestResolveAuthPathPrefersExistingFile(t *testing.T) {
	home := t.TempDir()
	appData := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", appData)

	// 两处都没有 auth.json 时落到第一个候选（home 下的 .office-raccoon）。
	got, err := ResolveAuthPath()
	if err != nil {
		t.Fatalf("ResolveAuthPath: %v", err)
	}
	want := filepath.Join(home, ".office-raccoon", "agent", "config", "auth.json")
	if got != want {
		t.Fatalf("默认路径 = %q, 期望 %q", got, want)
	}

	// 只有 APPDATA 下存在 auth.json 时，应该选它（那才是客户端在读的那份）。
	other := filepath.Join(appData, "office-raccoon", "agent", "config", "auth.json")
	if err := os.MkdirAll(filepath.Dir(other), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = ResolveAuthPath()
	if err != nil {
		t.Fatalf("ResolveAuthPath: %v", err)
	}
	if got != other {
		t.Fatalf("应优先已存在的 auth.json，得到 %q", got)
	}
}

func TestPickPort(t *testing.T) {
	p, err := pickPort(0)
	if err != nil {
		t.Fatalf("pickPort: %v", err)
	}
	if p < 9333 || p > 9340 {
		t.Fatalf("端口越界: %d", p)
	}
}
