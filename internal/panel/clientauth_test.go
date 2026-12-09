package panel

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/rsfree/xhx2api/internal/auth"
)

func TestMarshalClientAuth(t *testing.T) {
	raw, err := marshalClientAuth(auth.Data{AccessToken: "at", RefreshToken: "rt"})
	if err != nil {
		t.Fatalf("marshalClientAuth: %v", err)
	}
	var got map[string]string
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("不是合法 JSON: %v", err)
	}
	if got["access_token"] != "at" {
		t.Errorf("access_token = %q, want at", got["access_token"])
	}
	if got["refresh_token"] != "rt" {
		t.Errorf("refresh_token = %q, want rt", got["refresh_token"])
	}
	// 客户端读 office_identity 判个人/企业身份；写成 personal 才会走个人
	// 每日积分那条链路，企业身份去读的是另一套额度。
	if got["office_identity"] != "personal" {
		t.Errorf("office_identity = %q, want personal", got["office_identity"])
	}

	// 没有 refresh_token 时不该出现这个键：客户端会把它当真值去续期。
	raw, err = marshalClientAuth(auth.Data{AccessToken: "at"})
	if err != nil {
		t.Fatalf("marshalClientAuth(no refresh): %v", err)
	}
	got = map[string]string{}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("不是合法 JSON: %v", err)
	}
	if _, ok := got["refresh_token"]; ok {
		t.Error("没有 refresh_token 时不该写出该键")
	}

	if _, err := marshalClientAuth(auth.Data{}); err == nil {
		t.Error("没有 access_token 时应当报错")
	}
}

func TestWriteClientAuthFileBackupAndReplace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "auth.json")

	backup, err := writeClientAuthFile(path, []byte(`{"v":1}`))
	if err != nil {
		t.Fatalf("首次写入: %v", err)
	}
	if backup != "" {
		t.Errorf("首次写入不该产生备份，得到 %q", backup)
	}
	if got, _ := os.ReadFile(path); string(got) != `{"v":1}` {
		t.Errorf("首次写入内容 = %q", string(got))
	}

	// 第二次写入：必须留一份旧内容的备份，且备份里是旧值。
	backup, err = writeClientAuthFile(path, []byte(`{"v":2}`))
	if err != nil {
		t.Fatalf("二次写入: %v", err)
	}
	if backup == "" {
		t.Fatal("覆盖已有登录态时必须备份")
	}
	if got, _ := os.ReadFile(backup); string(got) != `{"v":1}` {
		t.Errorf("备份内容 = %q, want 旧值 {\"v\":1}", string(got))
	}
	if got, _ := os.ReadFile(path); string(got) != `{"v":2}` {
		t.Errorf("覆盖后内容 = %q", string(got))
	}
	// 写 .tmp 再 rename：残留的 .tmp 会让下次 rename 变成覆盖一个脏文件。
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Error("不该残留 .tmp 文件")
	}
}

func TestResolveClientAuthPathPrefersExistingAuthFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))

	// 都没有 auth.json 时，落到第一个候选目录（客户端从未登录过的机器）。
	got, err := resolveClientAuthPath()
	if err != nil {
		t.Fatalf("resolveClientAuthPath: %v", err)
	}
	want := filepath.Join(home, ".office-raccoon", "agent", "config", "auth.json")
	if got != want {
		t.Errorf("空环境路径 = %q, want %q", got, want)
	}

	// 老路径（%APPDATA%\office-raccoon）里已有 auth.json 时必须选它：
	// 那才是客户端当前真正在读的那份，写到新目录等于没生效。
	old := filepath.Join(home, "AppData", "Roaming", "office-raccoon", "agent", "config")
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = resolveClientAuthPath()
	if err != nil {
		t.Fatalf("resolveClientAuthPath: %v", err)
	}
	if got != filepath.Join(old, "auth.json") {
		t.Errorf("已有 auth.json 时应选它，得到 %q", got)
	}
}
