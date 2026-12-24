package handler

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/basketikun/chatgpt2api/internal/service"
	"github.com/gin-gonic/gin"
)

func TestConcurrencyLimiterGlobalAndPerKey(t *testing.T) {
	gin.SetMode(gin.TestMode)

	limiter := NewConcurrencyLimiter(200, 2)
	release := make(chan struct{})
	entered := make(chan struct{}, 250)

	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("identity", service.Identity{ID: c.GetHeader("X-Key-ID"), Role: "user"})
		c.Next()
	}, limiter.Middleware())
	engine.GET("/v1/ping", func(c *gin.Context) {
		entered <- struct{}{}
		<-release
		c.Status(http.StatusOK)
	})

	// 1. 单 Key 上限=2：先占满 2 个槽位，再并发到达的第 3 个请求必须立刻 429 并携带 Retry-After
	var wg sync.WaitGroup
	var ok1 atomic.Int32
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/v1/ping", nil)
			req.Header.Set("X-Key-ID", "key-a")
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			if rec.Code == http.StatusOK {
				ok1.Add(1)
			}
		}()
	}
	<-entered
	<-entered

	extraReq := httptest.NewRequest(http.MethodGet, "/v1/ping", nil)
	extraReq.Header.Set("X-Key-ID", "key-a")
	extraRec := httptest.NewRecorder()
	engine.ServeHTTP(extraRec, extraReq)
	if extraRec.Code != http.StatusTooManyRequests {
		close(release)
		wg.Wait()
		t.Fatalf("per-key 3rd request status = %d, want 429", extraRec.Code)
	}
	if extraRec.Header().Get("Retry-After") == "" {
		close(release)
		wg.Wait()
		t.Fatalf("expected Retry-After header on 429")
	}
	close(release)
	wg.Wait()
	if ok1.Load() != 2 {
		t.Fatalf("per-key ok = %d, want 2", ok1.Load())
	}

	// 2. 全局 200 并发压测：先占满 200 个全局槽位，随后 20 个超额并发请求全部立刻 429，释放后 inflight 归零
	release2 := make(chan struct{})
	entered2 := make(chan struct{}, 250)
	limiter2 := NewConcurrencyLimiter(200, 0)
	engine2 := gin.New()
	engine2.Use(limiter2.Middleware())
	engine2.GET("/v1/work", func(c *gin.Context) {
		entered2 <- struct{}{}
		<-release2
		c.Status(http.StatusOK)
	})

	var okCount, rejectCount atomic.Int32
	var activeWg sync.WaitGroup
	for range 200 {
		activeWg.Add(1)
		go func() {
			defer activeWg.Done()
			req := httptest.NewRequest(http.MethodGet, "/v1/work", nil)
			rec := httptest.NewRecorder()
			engine2.ServeHTTP(rec, req)
			if rec.Code == http.StatusOK {
				okCount.Add(1)
			}
		}()
	}
	for range 200 {
		<-entered2
	}
	inflight, maxLimit := limiter2.Stats()
	if inflight != 200 || maxLimit != 200 {
		close(release2)
		activeWg.Wait()
		t.Fatalf("Stats() = (%d, %d), want (200, 200)", inflight, maxLimit)
	}

	var extraWg sync.WaitGroup
	for range 20 {
		extraWg.Add(1)
		go func() {
			defer extraWg.Done()
			req := httptest.NewRequest(http.MethodGet, "/v1/work", nil)
			rec := httptest.NewRecorder()
			engine2.ServeHTTP(rec, req)
			if rec.Code == http.StatusTooManyRequests {
				rejectCount.Add(1)
			}
		}()
	}
	extraWg.Wait()
	close(release2)
	activeWg.Wait()
	if okCount.Load() != 200 || rejectCount.Load() != 20 {
		t.Fatalf("ok=%d rejected=%d, want 200/20", okCount.Load(), rejectCount.Load())
	}
	if after, _ := limiter2.Stats(); after != 0 {
		t.Fatalf("inflight after release = %d, want 0", after)
	}
}
