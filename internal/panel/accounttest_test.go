package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/pool"
	"github.com/rsfree/xhx2api/internal/upstream"
)

// newProbePanel 搭一个假上游：`/chat/completions` 按 status 决定这次「测连通」的
// 结论，body 决定能不能读到模型回显与正文。别的路径一律 404。
func newProbePanel(t *testing.T, status int) (*Panel, *pool.Pool) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/web/llm/v2/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			if status == http.StatusTooManyRequests {
				_, _ = w.Write([]byte(`{"error":{"code":200109,"message":"检测到异常调用或非官方客户端访问，账号已临时限制使用 [200109]","type":"rate_limit_error"}}`))
			} else {
				_, _ = w.Write([]byte(`{"error":{"message":"model not found"}}`))
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"model\":\"m-test\",\"choices\":[{\"delta\":{\"content\":\"pong\"},\"index\":0}]}\n\n")
		fmt.Fprint(w, "data: {\"model\":\"m-test\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	up := upstream.New()
	up.SetAgentHosts(srv.URL+"/api/web/llm/v2", srv.URL+"/api/web/auth/v1")
	up.SetAPIHosts(srv.URL+"/api/web/points/v1", srv.URL)
	up.SetPersistHook(func(*auth.Auth) error { return nil })

	dir := t.TempDir()
	p := pool.New(pool.Config{StateFile: dir + "/state.json"})
	p.SyncToDir([]*auth.Auth{{Data: auth.Data{
		UID: "u1", Nickname: "号一", AccessToken: "tok", ExpiresAt: time.Now().Add(24 * time.Hour).UnixMilli(),
	}}})
	return New(Config{Pool: p, Upstream: up, DataDir: dir, DefaultModel: "m-test"}), p
}

func postTest(p *Panel, uid, body string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /panel/api/accounts/{uid}/test", p.accountTest)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/panel/api/accounts/"+uid+"/test", strings.NewReader(body)))
	return rec
}

type probeBody struct {
	UID          string `json:"uid"`
	State        string `json:"state"`
	LatencyMS    int64  `json:"latency_ms"`
	FirstTokenMS int64  `json:"first_token_ms"`
	Model        string `json:"model"`
	Reply        string `json:"reply"`
	Message      string `json:"message"`
}

func decodeProbe(t *testing.T, rec *httptest.ResponseRecorder) probeBody {
	t.Helper()
	var out probeBody
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是 JSON: %s (%v)", rec.Body.String(), err)
	}
	return out
}

// 模型探测成功 = 真的收到了 finish_reason，并且带上模型回显、首帧耗时与正文。
func TestAccountTestOK(t *testing.T) {
	pn, p := newProbePanel(t, http.StatusOK)
	// 先制造一个「登录态失效」计数：探测成功必须把它清零。
	p.Update("u1", func(st *pool.State) { st.SessionDead = 2 })

	rec := postTest(pn, "u1", `{"model":"m-test"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
	got := decodeProbe(t, rec)
	if got.State != upstream.ProbeOK {
		t.Fatalf("state = %s, want ok", got.State)
	}
	if got.Model != "m-test" || got.Reply != "pong" {
		t.Fatalf("model/reply = %q/%q", got.Model, got.Reply)
	}
	st, _ := p.Get("u1")
	if st.SessionDead != 0 {
		t.Fatalf("探测成功后 SessionDead 应为 0，得到 %d", st.SessionDead)
	}
}

// 429 / 200109 必须判成「账号被限流」，不是凭证失效，更不是 unknown。
func TestAccountTestLimited(t *testing.T) {
	pn, _ := newProbePanel(t, http.StatusTooManyRequests)
	got := decodeProbe(t, postTest(pn, "u1", `{"model":"m-test"}`))
	if got.State != upstream.ProbeLimited {
		t.Fatalf("state = %s, want limited", got.State)
	}
	if !strings.Contains(got.Message, "200109") {
		t.Fatalf("message 应带上游原话，得到 %q", got.Message)
	}
}

// 400（模型名/参数不对）是「上游拒绝这次请求」，不能报成掉线或没测准。
func TestAccountTestRejected(t *testing.T) {
	pn, _ := newProbePanel(t, http.StatusBadRequest)
	got := decodeProbe(t, postTest(pn, "u1", `{"model":"不存在的模型"}`))
	if got.State != upstream.ProbeRejected {
		t.Fatalf("state = %s, want rejected", got.State)
	}
}

func TestAccountTestUnknownUID(t *testing.T) {
	pn, _ := newProbePanel(t, http.StatusOK)
	if rec := postTest(pn, "不存在", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("未知账号应当 404，得到 %d", rec.Code)
	}
}

// 空 body 应当回落到面板默认模型，而不是报「没有模型」。
func TestAccountTestEmptyBodyUsesDefaultModel(t *testing.T) {
	pn, _ := newProbePanel(t, http.StatusOK)
	got := decodeProbe(t, postTest(pn, "u1", ""))
	if got.State != upstream.ProbeOK || got.Model != "m-test" {
		t.Fatalf("空 body 应回落默认模型，得到 %+v", got)
	}
}
