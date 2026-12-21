package auth

import "testing"

// IsIAMToken 的口径必须与官方客户端 isIamToken 一致：iss 以 /iam 结尾才是 IAM 票。
func TestIsIAMToken(t *testing.T) {
	cases := []struct {
		name string
		tok  string
		want bool
	}{
		{"IAM 票", makeJWT(t, map[string]any{"iss": "https://xiaohuanxiong.com/iam", "sub": "pu-1"}), true},
		{"IAM 票尾斜杠", makeJWT(t, map[string]any{"iss": "https://xiaohuanxiong.com/iam/", "sub": "pu-1"}), true},
		{"legacy 票", makeJWT(t, map[string]any{"iss": "https://xiaohuanxiong.com", "sub": "u-1"}), false},
		{"非 IAM 的相似路径", makeJWT(t, map[string]any{"iss": "https://xiaohuanxiong.com/iam-legacy", "sub": "u-1"}), false},
		{"缺 iss", makeJWT(t, map[string]any{"sub": "u-1"}), false},
		{"不透明串", "old-access", false},
		{"空串", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsIAMToken(tc.tok); got != tc.want {
				t.Fatalf("IsIAMToken(%q) = %v，期望 %v", tc.tok, got, tc.want)
			}
		})
	}
}

// 能不能续期只看是否带独立 refresh_token：浏览器授权换票下发的 refresh_token 与
// access_token 不同（哪怕 access 是 IAM 票）可以续期；旧版把 access 抄进 refresh_token
// 字段的占位串（两串相同）不是续期凭证。
func TestCanRefreshUsesIndependentRefreshToken(t *testing.T) {
	iam := makeJWT(t, map[string]any{"iss": "https://xiaohuanxiong.com/iam", "sub": "pu-1"})
	legacy := makeJWT(t, map[string]any{"iss": "https://xiaohuanxiong.com", "sub": "u-1"})
	cases := []struct {
		name string
		data Data
		want bool
	}{
		{"IAM 票 refresh 与 access 同串", Data{AccessToken: iam, RefreshToken: iam}, false},
		{"IAM 票带独立 refresh_token", Data{AccessToken: iam, RefreshToken: "ref"}, true},
		{"不透明 access refresh 与 access 同串", Data{AccessToken: "tok", RefreshToken: "tok"}, false},
		{"legacy 票带 refresh_token", Data{AccessToken: legacy, RefreshToken: "ref"}, true},
		{"不透明 access 带 refresh_token", Data{AccessToken: "tok", RefreshToken: "ref"}, true},
		{"legacy 票无 refresh_token", Data{AccessToken: legacy}, false},
		{"IAM 票无 refresh_token", Data{AccessToken: iam}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := &Auth{Data: tc.data}
			if got := a.CanRefresh(); got != tc.want {
				t.Fatalf("CanRefresh() = %v，期望 %v", got, tc.want)
			}
		})
	}
}
