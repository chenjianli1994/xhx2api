package server

import "testing"

// TestCachedTokens 守「缓存命中 token 不计费」的解析：两套 usage 命名都要认，
// 取不到一律 0（宁可多估，不能把整条请求估成 0 分）。
func TestCachedTokens(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want int64
	}{
		{"chat 命名（float64）", map[string]any{
			"prompt_tokens_details": map[string]any{"cached_tokens": float64(90000)},
		}, 90000},
		{"Responses 命名（int）", map[string]any{
			"input_tokens_details": map[string]any{"cached_tokens": 123},
		}, 123},
		{"cache_read 别名", map[string]any{
			"prompt_tokens_details": map[string]any{"cache_read_tokens": int64(77)},
		}, 77},
		{"没有明细", map[string]any{"prompt_tokens": float64(10)}, 0},
		{"nil", nil, 0},
	}
	for _, c := range cases {
		if got := cachedTokens(c.in); got != c.want {
			t.Errorf("%s: cachedTokens=%d want %d", c.name, got, c.want)
		}
	}
}
