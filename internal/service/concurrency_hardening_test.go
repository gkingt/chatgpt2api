package service

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
)

func TestProxyServiceClearanceSingleflightAndTransportPool(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(40 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok",
			"solution": map[string]any{
				"userAgent": "TestUA/1.0",
				"cookies": []map[string]any{
					{"name": "cf_clearance", "value": "abc123", "domain": ".chatgpt.com"},
				},
			},
		})
	}))
	defer srv.Close()

	cfg := &config.Config{
		ProxyRuntime: config.ProxyRuntime{
			Enabled: true,
			Clearance: config.ClearanceSettings{
				Mode:            "flaresolverr",
				FlareSolverrURL: srv.URL,
				TimeoutSeconds:  10,
				RefreshInterval: 300,
			},
		},
	}
	ps := NewProxyService(cfg)

	// 验证高并发 Transport 连接池参数已调优
	tr, ok := ps.Client("", false, false).Transport.(*http.Transport)
	if !ok || tr.MaxIdleConnsPerHost < 64 {
		t.Fatalf("expected tuned http.Transport MaxIdleConnsPerHost >= 64, got %+v", tr)
	}

	// 32 并发同时触发过期 Clearance 刷新，应通过 singleflight 合并为 1 次 FlareSolverr 请求
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ua, cookies := ps.UpstreamClearance(context.Background(), "https://chatgpt.com")
			if ua != "TestUA/1.0" || cookies["cf_clearance"] != "abc123" {
				t.Errorf("unexpected clearance: ua=%q cookies=%v", ua, cookies)
			}
		}()
	}
	wg.Wait()
	if got := hits.Load(); got != 1 {
		t.Fatalf("flaresolverr hits = %d, want 1", got)
	}
}

func TestLogServiceCoalescingAndFinalDurability(t *testing.T) {
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "logs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	logs := NewLogService(repo)
	ident := Identity{ID: "u1", Name: "tester", Role: "user"}

	// 连续快速创建、并发追加中间事件并立刻终态保存，验证最终态立即可查且不被旧 running 覆盖
	call := logs.NewCallLog(ident, "/v1/chat/completions", "auto", "文本生成", "hello", time.Now())
	var addWg sync.WaitGroup
	addWg.Add(1)
	go func() {
		defer addWg.Done()
		for range 20 {
			call.Add("阶段更新", map[string]any{"step": "mid"})
		}
	}()
	call.Save("调用完成", "success", map[string]any{"account_email": "a@example.com"})
	addWg.Wait()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := logs.Close(ctx); err != nil {
		t.Fatalf("LogService.Close error: %v", err)
	}

	items, total, err := logs.List(context.Background(), "", "", 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(items) != 1 {
		t.Fatalf("total=%d len=%d, want 1", total, len(items))
	}
	if items[0].Status != "success" {
		t.Fatalf("final log status = %q, want success (must not be overwritten by running)", items[0].Status)
	}
}

func TestAIServiceDoProtocolSingleflightAndImageUsageWithoutB64(t *testing.T) {
	cfg := &config.Config{Cache: config.CacheSettings{Enabled: true, TTLSeconds: 60, MaxEntries: 32}}
	ai := NewAIService(nil, nil, nil, nil, nil, cfg)

	var calls atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			val, _, err := ai.DoProtocol(context.Background(), "k1", func(_ context.Context) (any, error) {
				calls.Add(1)
				time.Sleep(30 * time.Millisecond)
				return "ok", nil
			})
			if err != nil || val != "ok" {
				t.Errorf("DoProtocol got (%v, %v)", val, err)
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("singleflight calls = %d, want 1", calls.Load())
	}

	// 验证 leader 取消时只要仍有 follower 等待，共享计算继续完成并返回给 follower
	started := make(chan struct{})
	release := make(chan struct{})
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderErrCh := make(chan error, 1)
	go func() {
		_, _, err := ai.DoProtocol(leaderCtx, "k-leader-cancel", func(callCtx context.Context) (any, error) {
			close(started)
			select {
			case <-release:
				return "shared-ok", nil
			case <-callCtx.Done():
				return nil, callCtx.Err()
			}
		})
		leaderErrCh <- err
	}()
	<-started
	followerDone := make(chan string, 1)
	go func() {
		val, joined, err := ai.DoProtocol(context.Background(), "k-leader-cancel", func(_ context.Context) (any, error) {
			return "unexpected", nil
		})
		if err != nil || !joined {
			t.Errorf("follower expected joined success, got val=%v joined=%v err=%v", val, joined, err)
			followerDone <- ""
			return
		}
		followerDone <- val.(string)
	}()
	time.Sleep(15 * time.Millisecond)
	cancelLeader()
	if err := <-leaderErrCh; err == nil {
		t.Fatal("expected leader context cancellation error")
	}
	close(release)
	if got := <-followerDone; got != "shared-ok" {
		t.Fatalf("follower result = %q, want shared-ok", got)
	}

	// 验证唯一等待者（或全部等待者）退出时，共享上游 callCtx 立即被取消（杜绝 5 分钟僵尸计算）
	allCanceledCh := make(chan struct{})
	soleStarted := make(chan struct{})
	soleCtx, cancelSole := context.WithCancel(context.Background())
	go func() {
		_, _, _ = ai.DoProtocol(soleCtx, "k-all-cancel", func(callCtx context.Context) (any, error) {
			close(soleStarted)
			<-callCtx.Done()
			close(allCanceledCh)
			return nil, callCtx.Err()
		})
	}()
	<-soleStarted
	cancelSole()
	select {
	case <-allCanceledCh:
	case <-time.After(time.Second):
		t.Fatal("expected shared computation callCtx to be canceled when last waiter exited")
	}
	if err := ai.Close(context.Background()); err != nil {
		t.Fatalf("AIService.Close error: %v", err)
	}

	// 验证 ImageUsage 在无 B64（url 模式）下仍可利用 Width/Height 精确计费
	buf := bytes.NewBuffer(nil)
	img := image.NewRGBA(image.Rect(0, 0, 512, 512))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	_ = png.Encode(buf, img)
	w, h, ok := imageDimensions(buf.Bytes())
	if !ok || w != 512 || h != 512 {
		t.Fatalf("imageDimensions = (%d, %d, %v), want (512, 512, true)", w, h, ok)
	}

	usage := ImageUsage(
		ImageRequest{Prompt: "a cat", Model: "gpt-image-2.6", Quality: "medium", ResponseFormat: "url"},
		[]ImageResult{{URL: "https://example.com/a.png", Width: 512, Height: 512}},
	)
	if usage["output_tokens"].(int) <= 0 {
		t.Fatalf("expected positive output_tokens from Width/Height, got %v", usage)
	}
}

func TestAuthServiceTouchThrottleAndConcurrency(t *testing.T) {
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	auth := NewAuthService(repo, "admin-key")
	item, err := auth.Create(context.Background(), "u1", "sk-test-concurrent", []string{"free"}, []string{"web"})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ident, authErr := auth.Authenticate(context.Background(), "Bearer sk-test-concurrent", true)
			if authErr != nil || ident.ID != item.ID {
				t.Errorf("Authenticate failed: %v %+v", authErr, ident)
			}
		}()
	}
	wg.Wait()

	// 等待异步 touch 落盘
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		saved, err := repo.APIKeyByID(context.Background(), item.ID)
		if err == nil && saved.LastUsedAt != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("expected LastUsedAt to be asynchronously persisted")
}

func TestProxyServiceTLSClientIsolation(t *testing.T) {
	ps := NewProxyService(&config.Config{})
	c1, err := ps.TLSClient("http://127.0.0.1:2260", false)
	if err != nil {
		t.Fatalf("TLSClient #1 error: %v", err)
	}
	defer c1.CloseIdleConnections()

	c2, err := ps.TLSClient("http://127.0.0.1:2260", false)
	if err != nil {
		t.Fatalf("TLSClient #2 error: %v", err)
	}
	defer c2.CloseIdleConnections()

	if c1 == c2 {
		t.Fatalf("TLSClient must not return a globally shared singleton across calls")
	}
}
