package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestRegisterProxyHandlerForwardsJSONAndSSEAndInjectsSecret(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var seenAuth string
	var seenAPIKey string
	var seenSSEAuth string
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/register":
			seenAuth = r.Header.Get("Authorization")
			seenAPIKey = r.Header.Get("X-API-Key")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"register":{"enabled":false,"threads":3}}`))
		case "/api/register/events":
			seenSSEAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = fmt.Fprint(w, "data: {\"enabled\":true,\"logs\":[]}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer sidecar.Close()

	engine := gin.New()
	admin := engine.Group("/api")
	NewRegisterProxyHandler(sidecar.URL, "sidecar-secret-123").RegisterRoutes(admin)

	// 1. JSON 转发并替换上游 Authorization 为 REGISTER_AUTH_KEY，同时剥离 X-API-Key 防止主服务密钥泄漏
	req := httptest.NewRequest(http.MethodGet, "/api/register", nil)
	req.Header.Set("Authorization", "Bearer browser-admin-key")
	req.Header.Set("X-API-Key", "browser-admin-key")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/register status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if seenAuth != "Bearer sidecar-secret-123" {
		t.Fatalf("sidecar Authorization = %q, want Bearer sidecar-secret-123", seenAuth)
	}
	if seenAPIKey != "" {
		t.Fatalf("sidecar X-API-Key = %q, want empty (must strip admin key)", seenAPIKey)
	}
	if !strings.Contains(rec.Body.String(), `"threads":3`) {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}

	// 2. SSE 事件流实时透传
	sseReq := httptest.NewRequest(http.MethodGet, "/api/register/events", nil)
	sseRec := httptest.NewRecorder()
	engine.ServeHTTP(sseRec, sseReq)
	if sseRec.Code != http.StatusOK {
		t.Fatalf("GET /api/register/events status = %d", sseRec.Code)
	}
	if seenSSEAuth != "Bearer sidecar-secret-123" {
		t.Fatalf("sidecar SSE Authorization = %q, want Bearer sidecar-secret-123", seenSSEAuth)
	}
	if !strings.Contains(sseRec.Body.String(), `data: {"enabled":true,"logs":[]}`) {
		t.Fatalf("unexpected SSE body: %s", sseRec.Body.String())
	}
}

func TestRegisterProxyHandlerUnconfiguredReturns503(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	NewRegisterProxyHandler("", "").RegisterRoutes(engine.Group("/api"))

	req := httptest.NewRequest(http.MethodGet, "/api/register", nil)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "register_sidecar_unconfigured") {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
}

func TestRegisterProxyHandlerRewritesSidecar401To502(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"detail":{"error":"invalid admin key"}}`))
	}))
	defer sidecar.Close()

	engine := gin.New()
	NewRegisterProxyHandler(sidecar.URL, "wrong-key").RegisterRoutes(engine.Group("/api"))

	req := httptest.NewRequest(http.MethodGet, "/api/register", nil)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (must not leak 401 and log out Go admin)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "register_sidecar_auth_failed") {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
}
