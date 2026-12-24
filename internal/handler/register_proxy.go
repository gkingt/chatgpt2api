package handler

import (
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// RegisterProxyHandler 将管理后台的 /api/register/* 与 /api/sync/* 请求安全反代到独立 Python 注册机旁路服务。
// 仅挂在管理员路由组下，由 Go 服务端注入 REGISTER_AUTH_KEY，避免向浏览器暴露旁路密钥或开放额外公网端口。
type RegisterProxyHandler struct {
	targetURL *url.URL
	authKey   string
	proxy     *httputil.ReverseProxy
	sseProxy  *httputil.ReverseProxy
}

func NewRegisterProxyHandler(sidecarURL string, authKey string) *RegisterProxyHandler {
	raw := strings.TrimRight(strings.TrimSpace(sidecarURL), "/")
	if raw == "" {
		return &RegisterProxyHandler{}
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return &RegisterProxyHandler{}
	}

	h := &RegisterProxyHandler{
		targetURL: parsed,
		authKey:   strings.TrimSpace(authKey),
	}

	baseTransport := func(responseHeaderTimeout time.Duration) *http.Transport {
		return &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: responseHeaderTimeout,
		}
	}

	newProxy := func(flushInterval time.Duration, responseHeaderTimeout time.Duration) *httputil.ReverseProxy {
		rp := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(parsed)
				pr.Out.Host = parsed.Host
				if h.authKey != "" {
					pr.Out.Header.Set("Authorization", "Bearer "+h.authKey)
				} else {
					pr.Out.Header.Del("Authorization")
				}
				pr.Out.Header.Del("X-API-Key")
				pr.Out.Header.Del("Cookie")
			},
			ModifyResponse: func(resp *http.Response) error {
				if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
					_ = resp.Body.Close()
					msg := `{"error":"注册机旁路鉴权失败，请检查 Go 主服务与 register-sidecar 的 REGISTER_AUTH_KEY 是否一致","code":"register_sidecar_auth_failed"}`
					resp.StatusCode = http.StatusBadGateway
					resp.Status = "502 Bad Gateway"
					resp.Header.Set("Content-Type", "application/json; charset=utf-8")
					resp.Header.Del("Content-Length")
					resp.ContentLength = int64(len(msg))
					resp.Body = io.NopCloser(strings.NewReader(msg))
				}
				return nil
			},
			Transport:     baseTransport(responseHeaderTimeout),
			FlushInterval: flushInterval,
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, _ error) {
				if r.Context().Err() != nil {
					return
				}
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"注册机旁路服务未运行或不可达，请确认已通过 docker compose --profile register up -d 启动 register-sidecar","code":"register_sidecar_unreachable"}`))
			},
		}
		return rp
	}

	h.proxy = newProxy(0, 30*time.Second)
	h.sseProxy = newProxy(-1, 15*time.Second)
	return h
}

func (h *RegisterProxyHandler) RegisterRoutes(admin *gin.RouterGroup) {
	admin.GET("/register", h.forwardJSON)
	admin.POST("/register", h.forwardJSON)
	admin.POST("/register/start", h.forwardJSON)
	admin.POST("/register/stop", h.forwardJSON)
	admin.POST("/register/reset", h.forwardJSON)
	admin.POST("/register/outlook-pool/reset", h.forwardJSON)
	admin.GET("/register/events", h.forwardSSE)
	admin.GET("/sync/status", h.forwardJSON)
	admin.POST("/sync/retry", h.forwardJSON)
}

func (h *RegisterProxyHandler) ensureConfigured(c *gin.Context) bool {
	if h == nil || h.targetURL == nil || h.proxy == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": "注册机旁路服务未配置，请在环境变量中设置 REGISTER_SIDECAR_URL 与 REGISTER_AUTH_KEY",
			"code":  "register_sidecar_unconfigured",
		})
		return false
	}
	return true
}

// proxyResponseWriter 屏蔽 Gin responseWriter 的废弃 CloseNotify 断言，
// 让 httputil.ReverseProxy 统一通过 r.Context().Done() 感知断连，兼容 HTTP/2 与 httptest.ResponseRecorder。
type proxyResponseWriter struct {
	w gin.ResponseWriter
}

func (p proxyResponseWriter) Header() http.Header         { return p.w.Header() }
func (p proxyResponseWriter) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p proxyResponseWriter) WriteHeader(code int)        { p.w.WriteHeader(code) }
func (p proxyResponseWriter) Flush()                      { p.w.Flush() }

func (h *RegisterProxyHandler) forwardJSON(c *gin.Context) {
	if !h.ensureConfigured(c) {
		return
	}
	h.proxy.ServeHTTP(proxyResponseWriter{w: c.Writer}, c.Request)
}

func (h *RegisterProxyHandler) forwardSSE(c *gin.Context) {
	if !h.ensureConfigured(c) {
		return
	}
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")
	h.sseProxy.ServeHTTP(proxyResponseWriter{w: c.Writer}, c.Request)
}
