package scheduler

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rsfree/xhx2api/internal/auth"
	"github.com/rsfree/xhx2api/internal/clientclaim"
)

// TestClaimViaClientSerializes 验证「用客户端领分」在并发下被串行化。
//
// 背景：checkinAll 默认 Concurrency=2，两个 worker 同时跑客户端领分会各自
// Stop/写 auth.json/Start，后写的凭证覆盖先写的，点击可能点在别人的账号上。
// 这里用假 claim 记录同时在跑的数量，断言峰值恒为 1。
func TestClaimViaClientSerializes(t *testing.T) {
	s := New(nil, nil, Config{CheckinViaClient: true, ClientPath: `C:\fake\client.exe`})
	s.confirmClaimFn = func(context.Context, *auth.Auth) bool { return true }

	var inFlight, peak int32
	var started int32
	var mu sync.Mutex
	var order []string

	s.clientClaim = func(ctx context.Context, data auth.Data, opt clientclaim.Options) (clientclaim.Result, error) {
		n := atomic.AddInt32(&inFlight, 1)
		for {
			cur := atomic.LoadInt32(&peak)
			if n <= cur || atomic.CompareAndSwapInt32(&peak, cur, n) {
				break
			}
		}
		mu.Lock()
		order = append(order, data.UID)
		mu.Unlock()
		atomic.AddInt32(&started, 1)
		time.Sleep(30 * time.Millisecond) // 模拟杀进程 + 重启 + 点击
		atomic.AddInt32(&inFlight, -1)
		return clientclaim.Result{Status: clientclaim.StatusClaimed}, nil
	}

	uids := []string{"u1", "u2", "u3", "u4"}
	var wg sync.WaitGroup
	for _, uid := range uids {
		wg.Add(1)
		go func(uid string) {
			defer wg.Done()
			a, err := auth.Parse([]byte(`{"uid":"` + uid + `","access_token":"tok-` + uid + `"}`))
			if err != nil {
				t.Errorf("构造账号失败: %v", err)
				return
			}
			if _, err := s.claimViaClient(context.Background(), a); err != nil {
				t.Errorf("claimViaClient(%s) 出错: %v", uid, err)
			}
		}(uid)
	}
	wg.Wait()

	if peak != 1 {
		t.Fatalf("客户端领分被并发执行，峰值并发 = %d，期望 1", peak)
	}
	if started != int32(len(uids)) {
		t.Fatalf("执行次数 = %d，期望 %d", started, len(uids))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(order) != len(uids) {
		t.Fatalf("记录顺序长度 = %d，期望 %d", len(order), len(uids))
	}
}

// TestClaimViaClientFallsBackToDefault 确认没注入实现时不会 panic（用默认入口，
// 但因为 exe 路径不存在会立刻报错，不碰真实客户端）。
func TestClaimViaClientFallsBackToDefault(t *testing.T) {
	s := New(nil, nil, Config{CheckinViaClient: true, ClientPath: `C:\nonexistent\xhx-test-client.exe`})
	s.claimRetryDelay = 0 // 不睡 30 秒，避免测试白等
	a, err := auth.Parse([]byte(`{"uid":"u9","access_token":"tok"}`))
	if err != nil {
		t.Fatalf("构造账号失败: %v", err)
	}
	if _, err := s.claimViaClient(context.Background(), a); err == nil {
		t.Fatal("exe 不存在时应当报错")
	}
}

// TestClaimViaClientRetriesThenGivesUp 验证：回读一直失败时会按 retryDelay 重试，
// 用尽 claimMaxRetries 后停手（不无限重试，否则一个坏号会卡住整轮签到）。
func TestClaimViaClientRetriesThenGivesUp(t *testing.T) {
	s := New(nil, nil, Config{CheckinViaClient: true, ClientPath: `C:\fake\client.exe`})
	s.claimMaxRetries = 2
	s.claimRetryDelay = time.Millisecond

	var calls int32
	s.clientClaim = func(context.Context, auth.Data, clientclaim.Options) (clientclaim.Result, error) {
		atomic.AddInt32(&calls, 1)
		return clientclaim.Result{Status: clientclaim.StatusStuck}, nil
	}
	s.confirmClaimFn = func(context.Context, *auth.Auth) bool { return false }

	a, err := auth.Parse([]byte(`{"uid":"u1","access_token":"tok"}`))
	if err != nil {
		t.Fatalf("构造账号失败: %v", err)
	}
	res, _ := s.claimViaClient(context.Background(), a)
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("尝试次数 = %d，期望 3（首次 + 2 次重试）", got)
	}
	if res.Status != clientclaim.StatusStuck {
		t.Fatalf("最终状态 = %s，期望 stuck", res.Status)
	}
}

// TestClaimViaClientConfirmOverridesStuck 验证回读能把「客户端没给确认」纠正成成功：
// 客户端那次超时/被滑块拦下，但流水其实已经到账。
func TestClaimViaClientConfirmOverridesStuck(t *testing.T) {
	s := New(nil, nil, Config{CheckinViaClient: true, ClientPath: `C:\fake\client.exe`})
	s.claimRetryDelay = time.Millisecond

	var calls int32
	s.clientClaim = func(context.Context, auth.Data, clientclaim.Options) (clientclaim.Result, error) {
		atomic.AddInt32(&calls, 1)
		return clientclaim.Result{Status: clientclaim.StatusStuck}, nil
	}
	s.confirmClaimFn = func(context.Context, *auth.Auth) bool { return true }

	a, err := auth.Parse([]byte(`{"uid":"u1","access_token":"tok"}`))
	if err != nil {
		t.Fatalf("构造账号失败: %v", err)
	}
	res, err := s.claimViaClient(context.Background(), a)
	if err != nil {
		t.Fatalf("不应返回错误: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("回读已确认仍重试了，调用次数 = %d", got)
	}
	if res.Status != clientclaim.StatusClaimed || !strings.Contains(res.Detail, "回读确认") {
		t.Fatalf("结果 = %+v，期望 claimed + 回读确认说明", res)
	}
}

// TestClaimViaClientRetryWaitsForLock 验证重试仍被 clientMu 串行：
// 一个号在重试时，另一个号不能插进来动客户端。
func TestClaimViaClientRetryWaitsForLock(t *testing.T) {
	s := New(nil, nil, Config{CheckinViaClient: true, ClientPath: `C:\fake\client.exe`})
	s.claimMaxRetries = 2
	s.claimRetryDelay = 40 * time.Millisecond

	var inFlight, peak int32
	s.clientClaim = func(ctx context.Context, d auth.Data, _ clientclaim.Options) (clientclaim.Result, error) {
		n := atomic.AddInt32(&inFlight, 1)
		for {
			cur := atomic.LoadInt32(&peak)
			if n <= cur || atomic.CompareAndSwapInt32(&peak, cur, n) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
		atomic.AddInt32(&inFlight, -1)
		if d.UID == "u1" {
			return clientclaim.Result{Status: clientclaim.StatusStuck}, nil
		}
		return clientclaim.Result{Status: clientclaim.StatusClaimed}, nil
	}
	s.confirmClaimFn = func(_ context.Context, a *auth.Auth) bool { return a.UID == "u2" }

	var wg sync.WaitGroup
	for _, uid := range []string{"u1", "u2"} {
		wg.Add(1)
		go func(uid string) {
			defer wg.Done()
			a, err := auth.Parse([]byte(`{"uid":"` + uid + `","access_token":"tok"}`))
			if err != nil {
				t.Errorf("构造账号失败: %v", err)
				return
			}
			_, _ = s.claimViaClient(context.Background(), a)
		}(uid)
	}
	wg.Wait()
	if peak != 1 {
		t.Fatalf("重试期间出现并发，峰值 = %d", peak)
	}
}
