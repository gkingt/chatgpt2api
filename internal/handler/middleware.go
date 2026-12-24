package handler

import (
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/service"
	"github.com/gin-gonic/gin"
)

// ConcurrencyLimiter 控制 /v1 路由的全局与单密钥最大在途并发，超限时快速返回 429 保护服务与内存。
type ConcurrencyLimiter struct {
	maxGlobal int
	maxPerKey int
	inflight  atomic.Int64
	mu        sync.Mutex
	perKey    map[string]int
}

func NewConcurrencyLimiter(maxGlobal int, maxPerKey int) *ConcurrencyLimiter {
	return &ConcurrencyLimiter{
		maxGlobal: maxGlobal,
		maxPerKey: maxPerKey,
		perKey:    make(map[string]int),
	}
}

func (l *ConcurrencyLimiter) Stats() (inflight int64, maxInflight int) {
	if l == nil {
		return 0, 0
	}
	l.mu.Lock()
	maxLimit := l.maxGlobal
	l.mu.Unlock()
	return l.inflight.Load(), maxLimit
}

func (l *ConcurrencyLimiter) UpdateLimits(maxGlobal int, maxPerKey int) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.maxGlobal = max(0, maxGlobal)
	l.maxPerKey = max(0, maxPerKey)
	l.mu.Unlock()
}

func (l *ConcurrencyLimiter) acquire(keyID string) (bool, string) {
	if l == nil {
		return true, ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.maxGlobal > 0 && int(l.inflight.Load()) >= l.maxGlobal {
		return false, "server concurrency limit reached, please retry later"
	}
	if l.maxPerKey > 0 && keyID != "" && l.perKey[keyID] >= l.maxPerKey {
		return false, "api key concurrency limit reached, please retry later"
	}
	l.inflight.Add(1)
	if l.maxPerKey > 0 && keyID != "" {
		l.perKey[keyID]++
	}
	return true, ""
}

func (l *ConcurrencyLimiter) release(keyID string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.inflight.Add(-1)
	if l.maxPerKey > 0 && keyID != "" {
		if n := l.perKey[keyID] - 1; n <= 0 {
			delete(l.perKey, keyID)
		} else {
			l.perKey[keyID] = n
		}
	}
}

func (l *ConcurrencyLimiter) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		keyID := ""
		if value, exists := c.Get("identity"); exists {
			if ident, ok := value.(service.Identity); ok {
				keyID = ident.ID
			}
		}
		if ok, reason := l.acquire(keyID); !ok {
			c.Header("Retry-After", "5")
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
				"error": gin.H{
					"message": reason,
					"type":    "rate_limit_error",
					"param":   nil,
					"code":    "concurrency_limit_exceeded",
				},
			})
			return
		}
		defer l.release(keyID)
		c.Next()
	}
}

func Identity(auth *service.AuthService) gin.HandlerFunc {
	return func(c *gin.Context) {
		authorization := c.GetHeader("Authorization")
		if authorization == "" && c.GetHeader("x-api-key") != "" {
			authorization = "Bearer " + c.GetHeader("x-api-key")
		}
		identity, err := auth.Authenticate(c.Request.Context(), authorization, true)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"detail": gin.H{"error": service.ErrUnauthorized.Error()}})
			return
		}
		c.Set("identity", identity)
		c.Next()
	}
}

func Admin(c *gin.Context) {
	identity, exists := c.Get("identity")
	if !exists || identity.(service.Identity).Role != "admin" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"detail": gin.H{"error": "需要管理员权限才能执行这个操作"}})
		return
	}
	c.Next()
}

func LimitBody(cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, cfg.MaxUploadMB<<20)
		c.Next()
	}
}

func CORS(c *gin.Context) {
	c.Header("Access-Control-Allow-Origin", "*")
	c.Header("Access-Control-Allow-Headers", "*")
	c.Header("Access-Control-Allow-Methods", "*")
	if c.Request.Method == http.MethodOptions {
		c.AbortWithStatus(http.StatusNoContent)
		return
	}
	c.Next()
}

func identity(c *gin.Context) service.Identity {
	value, _ := c.Get("identity")
	return value.(service.Identity)
}

func writeResult(c *gin.Context, value any, err error) {
	if err != nil {
		writeError(c, http.StatusInternalServerError, err)
		return
	}
	c.JSON(http.StatusOK, value)
}

func writeError(c *gin.Context, status int, err error) {
	c.JSON(status, gin.H{"detail": gin.H{"error": err.Error()}})
}
