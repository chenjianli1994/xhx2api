package auth

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// 账号密码登录的登录凭据（password / nation_code）必须随账号文件持久化并
// 在重启后还原：Parse 是白名单提取，漏登会让「续期凭证」退回不可用。
func TestPasswordLoginCredentialPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	a := &Auth{Data: Data{
		UID: "u-pwd", AccessToken: "tok", RefreshToken: "",
		Phone: "13800000000", Password: "S3cret!密码", NationCode: "86",
		Note: "备注", Credit: 120,
	}}
	if err := a.Save(dir); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// 磁盘文件按 0600 创建：密码与访问票都在这份文件里（Windows 不保留
	// POSIX 权限位，Stat 恒报 666，只在类 Unix 上校验）。
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(dir, FileNameFor("u-pwd")))
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("账号文件权限 = %o，期望 600", perm)
		}
	}

	loaded, err := LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	if len(loaded) != 1 {
		t.Fatalf("账号数 = %d，期望 1", len(loaded))
	}
	snap := loaded[0].Snapshot()
	if snap.Password != "S3cret!密码" {
		t.Fatalf("重启后密码丢失: %q", snap.Password)
	}
	if snap.NationCode != "86" {
		t.Fatalf("重启后国家码丢失: %q", snap.NationCode)
	}
	if snap.Phone != "13800000000" || snap.Credit != 120 {
		t.Fatalf("手机号/积分未保留: phone=%q credit=%d", snap.Phone, snap.Credit)
	}
}

// Parse 导入路径也应认这两个字段（面板「导入账号」粘贴账号密码登录导出的
// 账号文件再导入时不能丢密码）。
func TestParseRestoresPasswordLoginCredential(t *testing.T) {
	a, err := Parse([]byte(`{"uid":"u1","access_token":"tok","phone":"13800000000","password":"pw-123","nation_code":"1"}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	snap := a.Snapshot()
	if snap.Password != "pw-123" || snap.NationCode != "1" {
		t.Fatalf("Parse 后凭据丢失: password=%q nation=%q", snap.Password, snap.NationCode)
	}
}
