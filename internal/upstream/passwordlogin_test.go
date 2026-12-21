package upstream

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// decryptCredential 是 EncryptCredential 的逆向，只用于测试里核对发出去的字段。
func decryptCredential(t *testing.T, enc string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil || len(raw) < aes.BlockSize {
		t.Fatalf("密文格式不对: %q (%v)", enc, err)
	}
	block, err := aes.NewCipher([]byte(CredentialKey))
	if err != nil {
		t.Fatalf("密钥: %v", err)
	}
	iv, ct := raw[:aes.BlockSize], raw[aes.BlockSize:]
	out := make([]byte, len(ct))
	cipher.NewCFBDecrypter(block, iv).XORKeyStream(out, ct)
	return string(out)
}

func fakeLoginJWT() string {
	return "eyJhbGciOiJIUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(
		[]byte(`{"sub":"pu-01a1b2c3","exp":1893456000}`)) + ".sig"
}

// TestLoginWithPasswordSendsEncryptedCredentialsAndStoresRefresh 守卫请求形状与入池字段：
// 手机号/密码都要 AES 加密、国家码默认 86、换到票先 confirm 再取资料，独立 refresh_token 要留下。
func TestLoginWithPasswordSendsEncryptedCredentialsAndStoresRefresh(t *testing.T) {
	fakeJWT := fakeLoginJWT()
	var reqs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs = append(reqs, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/iam/v1/auth/login/password/phone":
			if r.Method != http.MethodPost {
				t.Errorf("密码登录应为 POST，实际 %s", r.Method)
			}
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("请求体不是合法 JSON: %v", err)
			}
			if body["nation_code"] != "86" {
				t.Errorf("国家码应默认 86，实际 %q", body["nation_code"])
			}
			if p := decryptCredential(t, body["phone"]); p != "13800000000" {
				t.Errorf("手机号解密后应为 13800000000，实际 %q", p)
			}
			if p := decryptCredential(t, body["password"]); p != "S3cret!密码" {
				t.Errorf("密码解密后应一致，实际 %q", p)
			}
			fmt.Fprintf(w, `{"code":"OK","message":"success","data":{"access_token":%q,"refresh_token":"rt-independent","name":"RaccoonNick"}}`, fakeJWT)
		case "/api/web/auth/v1/iam/confirm":
			fmt.Fprint(w, `{"code":0,"message":"success"}`)
		case "/api/web/auth/v1/user_info":
			fmt.Fprint(w, `{"code":0,"message":"success","data":{"id":"7815106","name":"RaccoonNick"}}`)
		case "/api/web/auth/v1/devices_current_bind":
			fmt.Fprint(w, `{"code":0,"message":"success","data":{"device_id":"dev-x","trusted_device":true}}`)
		default:
			t.Errorf("意外端点: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := New()
	c.SetAgentHosts(srv.URL, srv.URL+"/api/web/auth/v1")
	c.SetAPIHosts(srv.URL, srv.URL)
	a, err := c.LoginWithPassword(context.Background(), "", "138 0000 0000", "S3cret!密码")
	if err != nil {
		t.Fatalf("密码登录失败: %v（已请求: %v）", err, reqs)
	}
	if a.UID != "7815106" {
		t.Fatalf("uid 应由 user_info 纠正为数字，实际 %q", a.UID)
	}
	if !a.CanRefresh() || a.RefreshTokenValue() != "rt-independent" {
		t.Fatalf("上游下发的独立 refresh_token 应保留，实际 %q（CanRefresh=%v）", a.RefreshTokenValue(), a.CanRefresh())
	}
	// 面板保存密码后要能「续期凭证」重登，必须知道这次登录用的规范手机号与区号；
	// 资料接口没有返回手机号，就回退成登录用的入参。
	if a.Phone != "13800000000" || a.NationCode != "86" {
		t.Fatalf("登录应带回手机号/区号供续期：phone=%q nation=%q", a.Phone, a.NationCode)
	}
	idx := func(p string) int {
		for i, v := range reqs {
			if v == p {
				return i
			}
		}
		return -1
	}
	if confirm, profile := idx("/api/web/auth/v1/iam/confirm"), idx("/api/web/auth/v1/user_info"); confirm < 0 || profile < 0 || confirm > profile {
		t.Fatalf("必须先 confirm 再 user_info，实际 %v", reqs)
	}
}

// TestLoginWithPasswordWithoutRefreshTokenCannotRefresh 守卫「上游不给 refresh_token 时如实表现为不可续期」。
func TestLoginWithPasswordWithoutRefreshTokenCannotRefresh(t *testing.T) {
	fakeJWT := fakeLoginJWT()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/iam/v1/auth/login/password/phone":
			// refresh_token 与 access 相同（旧占位串）不算续期凭证。
			fmt.Fprintf(w, `{"code":"OK","message":"success","data":{"access_token":%q,"refresh_token":%q}}`, fakeJWT, fakeJWT)
		case "/api/web/auth/v1/iam/confirm":
			fmt.Fprint(w, `{"code":0,"message":"success"}`)
		case "/api/web/auth/v1/user_info":
			fmt.Fprint(w, `{"code":0,"message":"success","data":{"id":"7815106","name":"RaccoonNick"}}`)
		default:
			fmt.Fprint(w, `{"code":0,"message":"success","data":{}}`)
		}
	}))
	defer srv.Close()
	c := New()
	c.SetAgentHosts(srv.URL, srv.URL+"/api/web/auth/v1")
	c.SetAPIHosts(srv.URL, srv.URL)
	a, err := c.LoginWithPassword(context.Background(), "86", "13800000000", "pw")
	if err != nil {
		t.Fatalf("密码登录失败: %v", err)
	}
	if a.CanRefresh() {
		t.Fatalf("占位串不应算可续期: %q", a.RefreshTokenValue())
	}
	if a.RefreshTokenValue() != "" {
		t.Fatalf("与 access 相同的占位串不应存为 refresh_token，实际 %q", a.RefreshTokenValue())
	}
}

// TestLoginWithPasswordErrorMapping 守卫错误归类：密码错归 ErrPasswordRejected（面板映射 400），
// 空密码/空手机号本地直接拒绝且不发请求。
func TestLoginWithPasswordErrorMapping(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"code":"COMMON_INVALID_ARGUMENT","message":"password incorrect"}`)
	}))
	defer srv.Close()
	c := New()
	c.SetAgentHosts(srv.URL, srv.URL+"/api/web/auth/v1")
	c.SetAPIHosts(srv.URL, srv.URL)

	if _, err := c.LoginWithPassword(context.Background(), "86", "13800000000", ""); !errors.Is(err, ErrPasswordRejected) {
		t.Fatalf("空密码应报 ErrPasswordRejected，实际 %v", err)
	}
	if _, err := c.LoginWithPassword(context.Background(), "86", "", "pw"); !errors.Is(err, ErrPhoneRejected) {
		t.Fatalf("空手机号应报 ErrPhoneRejected，实际 %v", err)
	}
	if hits != 0 {
		t.Fatalf("本地校验失败时不应打上游，实际发了 %d 次请求", hits)
	}
	if _, err := c.LoginWithPassword(context.Background(), "86", "13800000000", "wrong"); !errors.Is(err, ErrPasswordRejected) {
		t.Fatalf("上游密码错误应归 ErrPasswordRejected，实际 %v", err)
	}
}
