package pool

import (
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
)

// fakeJWT 造一张不验签的 JWT，只带 iss 与 exp；用来区分 IAM 票与普通票。
func fakeJWT(t *testing.T, iss string) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"iss": iss,
		"exp": time.Now().Add(20 * 24 * time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return "eyJhbGciOiJIUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

// has_refresh 是面板「刷新凭证」按钮与「不可续期」提示的唯一数据来源。
// IAM 票即使磁盘上留着与 access 同串的 refresh_token，也没有 legacy refresh grant，
// 必须报 false——否则界面会给出一个注定 400 的按钮。
func TestListHasRefreshFollowsCanRefresh(t *testing.T) {
	iam := fakeJWT(t, "https://xiaohuanxiong.com/iam")
	a1 := &auth.Auth{Data: auth.Data{UID: "iam", Nickname: "iam", AccessToken: iam, RefreshToken: iam}}
	a2 := &auth.Auth{Data: auth.Data{UID: "legacy", Nickname: "legacy", AccessToken: "plain-access", RefreshToken: "refresh-legacy"}}
	a3 := &auth.Auth{Data: auth.Data{UID: "no-refresh", Nickname: "no-refresh", AccessToken: "plain-access"}}

	p := New(Config{StateFile: t.TempDir() + "/state.json"})
	p.SyncToDir([]*auth.Auth{a1, a2, a3})

	want := map[string]bool{"iam": false, "legacy": true, "no-refresh": false}
	for _, e := range p.List() {
		if got, ok := want[e.UID]; !ok || e.HasRefresh != got {
			t.Fatalf("%s: HasRefresh = %v，期望 %v", e.UID, e.HasRefresh, got)
		}
	}
}
