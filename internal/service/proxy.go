package service

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	fhttp "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
	netproxy "golang.org/x/net/proxy"
	"golang.org/x/sync/singleflight"
)

type Clearance struct {
	Cookies   map[string]string
	UserAgent string
	ExpiresAt time.Time
}

type ProxyService struct {
	config         *config.Config
	mu             sync.RWMutex
	clearance      map[string]Clearance
	clearanceGroup singleflight.Group
	clearanceWg    sync.WaitGroup
	baseCtx        context.Context
	baseCancel     context.CancelFunc
	clientMu       sync.RWMutex
	clients        map[string]*http.Client
	tlsClient      map[string]tls_client.HttpClient
}

func NewProxyService(config *config.Config) *ProxyService {
	baseCtx, baseCancel := context.WithCancel(context.Background())
	return &ProxyService{
		config:     config,
		clearance:  map[string]Clearance{},
		clients:    map[string]*http.Client{},
		tlsClient:  map[string]tls_client.HttpClient{},
		baseCtx:    baseCtx,
		baseCancel: baseCancel,
	}
}

func (s *ProxyService) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if s.baseCancel != nil {
		s.baseCancel()
	}
	done := make(chan struct{})
	go func() {
		s.clearanceWg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *ProxyService) Client(accountProxy string, resource bool, upstream bool) *http.Client {
	proxyURL, _ := s.proxy(accountProxy, resource, upstream)
	s.clientMu.RLock()
	if client := s.clients[proxyURL]; client != nil {
		s.clientMu.RUnlock()
		return client
	}
	s.clientMu.RUnlock()

	s.clientMu.Lock()
	defer s.clientMu.Unlock()
	if client := s.clients[proxyURL]; client != nil {
		return client
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 256
	transport.MaxIdleConnsPerHost = 128
	transport.MaxConnsPerHost = 256
	transport.IdleConnTimeout = 90 * time.Second
	if proxyURL != "" {
		parsed, err := url.Parse(normalizeProxyURL(proxyURL))
		if err == nil && (parsed.Scheme == "socks5" || parsed.Scheme == "socks5h") {
			var auth *netproxy.Auth
			if parsed.User != nil {
				password, _ := parsed.User.Password()
				auth = &netproxy.Auth{User: parsed.User.Username(), Password: password}
			}
			if dialer, err := netproxy.SOCKS5("tcp", parsed.Host, auth, netproxy.Direct); err == nil {
				transport.DialContext = func(_ context.Context, network string, address string) (net.Conn, error) {
					return dialer.Dial(network, address)
				}
			}
		} else if err == nil {
			transport.Proxy = http.ProxyURL(parsed)
		}
	}
	client := &http.Client{Transport: transport, Timeout: 300 * time.Second}
	s.clients[proxyURL] = client
	return client
}

// TLSClient 每次生产调用创建独立 TLS 客户端（不再按 proxyURL 全局复用单条 HTTP/2 连接），
// 避免动态代理池下所有账号挤在同一条 CONNECT 隧道上导致单节点卡顿雪崩；
// s.tlsClient 仅保留为只读覆盖表供单元测试注入 stub。
func (s *ProxyService) TLSClient(accountProxy string, resource bool, timeoutSeconds ...int) (tls_client.HttpClient, error) {
	proxyURL, _ := s.proxy(accountProxy, resource, true)
	timeout := 180
	if len(timeoutSeconds) > 0 && timeoutSeconds[0] > 0 {
		timeout = timeoutSeconds[0]
	}
	key := proxyURL + "|" + strconv.Itoa(timeout)
	s.clientMu.RLock()
	client := s.tlsClient[key]
	if client == nil && len(timeoutSeconds) == 0 {
		client = s.tlsClient[proxyURL+"|300"]
	}
	s.clientMu.RUnlock()
	if client != nil {
		return client, nil
	}

	idleTimeout := 30 * time.Second
	options := []tls_client.HttpClientOption{
		tls_client.WithTimeoutSeconds(timeout),
		tls_client.WithClientProfile(profiles.Chrome_146),
		tls_client.WithRandomTLSExtensionOrder(),
		tls_client.WithTransportOptions(&tls_client.TransportOptions{
			IdleConnTimeout:     &idleTimeout,
			MaxIdleConns:        4,
			MaxIdleConnsPerHost: 2,
		}),
	}
	if proxyURL != "" {
		options = append(options, tls_client.WithProxyUrl(normalizeProxyURL(proxyURL)))
	}
	return tls_client.NewHttpClient(tls_client.NewNoopLogger(), options...)
}

func (s *ProxyService) UpstreamClearance(ctx context.Context, targetURL string) (string, map[string]string) {
	runtimeCfg := s.config.ProxyRuntimeSnapshot()
	if !runtimeCfg.Enabled || runtimeCfg.Clearance.Mode == "none" {
		return "", nil
	}
	host := "chatgpt.com"
	if parsed, err := url.Parse(targetURL); err == nil && parsed.Hostname() != "" {
		host = parsed.Hostname()
	}
	bundle := s.CachedClearance(host)
	if !bundle.ExpiresAt.IsZero() && time.Now().Before(bundle.ExpiresAt) {
		return bundle.UserAgent, bundle.Cookies
	}
	// singleflight DoChan 按 host 去重并响应调用方取消，防止 Clearance 过期瞬间冲击 FlareSolverr 或阻塞已断连请求
	ch := s.clearanceGroup.DoChan(host, func() (any, error) {
		s.clearanceWg.Add(1)
		defer s.clearanceWg.Done()
		if fresh := s.CachedClearance(host); !fresh.ExpiresAt.IsZero() && time.Now().Before(fresh.ExpiresAt) {
			return fresh, nil
		}
		timeoutSec := runtimeCfg.Clearance.TimeoutSeconds
		if timeoutSec <= 0 {
			timeoutSec = 60
		}
		parent := s.baseCtx
		if parent == nil {
			parent = context.Background()
		}
		refreshCtx, cancel := context.WithTimeout(parent, time.Duration(timeoutSec+5)*time.Second)
		defer cancel()
		return s.RefreshClearance(refreshCtx, targetURL)
	})
	select {
	case res := <-ch:
		if res.Err == nil {
			if refreshed, ok := res.Val.(Clearance); ok {
				return refreshed.UserAgent, refreshed.Cookies
			}
		}
	case <-ctx.Done():
	}
	return bundle.UserAgent, bundle.Cookies
}

func (s *ProxyService) RefreshClearance(ctx context.Context, targetURL string) (Clearance, error) {
	runtimeCfg := s.config.ProxyRuntimeSnapshot()
	settings := runtimeCfg.Clearance
	if !runtimeCfg.Enabled || settings.Mode == "none" {
		return Clearance{}, errors.New("clearance is disabled")
	}
	parsed, err := url.Parse(targetURL)
	if err != nil {
		return Clearance{}, err
	}
	if settings.Mode == "manual" {
		cookies := parseCookies(settings.CFCookies)
		if settings.CFClearance != "" {
			cookies["cf_clearance"] = settings.CFClearance
		}
		bundle := Clearance{Cookies: cookies, UserAgent: settings.UserAgent, ExpiresAt: time.Now().Add(time.Duration(settings.RefreshInterval) * time.Second)}
		s.mu.Lock()
		s.clearance[parsed.Hostname()] = bundle
		s.mu.Unlock()
		return bundle, nil
	}
	payload, _ := json.Marshal(map[string]any{"cmd": "request.get", "url": targetURL, "maxTimeout": settings.TimeoutSeconds * 1000, "proxy": map[string]string{"url": s.config.ProxyRuntime.ProxyURL}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, settings.FlareSolverrURL+"/v1", strings.NewReader(string(payload)))
	if err != nil {
		return Clearance{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := s.Client("", false, false).Do(req)
	if err != nil {
		return Clearance{}, err
	}
	defer response.Body.Close()
	var result struct {
		Status   string `json:"status"`
		Solution struct {
			UserAgent string `json:"userAgent"`
			Cookies   []struct {
				Name   string `json:"name"`
				Value  string `json:"value"`
				Domain string `json:"domain"`
			} `json:"cookies"`
		} `json:"solution"`
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return Clearance{}, err
	}
	if result.Status != "ok" {
		return Clearance{}, errors.New("clearance refresh returned no bundle")
	}
	cookies := map[string]string{}
	for _, item := range result.Solution.Cookies {
		if item.Domain == "" || parsed.Hostname() == strings.TrimPrefix(item.Domain, ".") || strings.HasSuffix(parsed.Hostname(), item.Domain) {
			cookies[item.Name] = item.Value
		}
	}
	bundle := Clearance{Cookies: cookies, UserAgent: result.Solution.UserAgent, ExpiresAt: time.Now().Add(time.Duration(settings.RefreshInterval) * time.Second)}
	s.mu.Lock()
	s.clearance[parsed.Hostname()] = bundle
	s.mu.Unlock()
	return bundle, nil
}

func (s *ProxyService) CachedClearance(host string) Clearance {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.clearance[host]
}

func (s *ProxyService) Status() map[string]any {
	s.mu.RLock()
	hosts := make([]string, 0, len(s.clearance))
	for host := range s.clearance {
		hosts = append(hosts, host)
	}
	s.mu.RUnlock()
	runtime := s.config.ProxyRuntime
	proxyURL, proxySource := s.proxy("", false, true)
	return map[string]any{"enabled": runtime.Enabled, "egress_mode": runtime.EgressMode, "proxy_source": proxySource, "has_proxy": proxyURL != "", "clearance_enabled": runtime.Enabled && runtime.Clearance.Mode != "none", "clearance_mode": runtime.Clearance.Mode, "has_clearance_bundle": len(hosts) > 0, "cached_clearance_hosts": hosts}
}

func (s *ProxyService) Test(ctx context.Context, proxyURL string) map[string]any {
	started := time.Now()
	proxySource := "input"
	if proxyURL == "" {
		proxyURL, proxySource = s.proxy("", false, true)
	}
	client, err := s.TLSClient(proxyURL, false)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "latency_ms": time.Since(started).Milliseconds(), "error": redactProxyCredentials(err.Error()), "proxy_source": proxySource, "has_proxy": proxyURL != ""}
	}
	defer client.CloseIdleConnections()
	req, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodGet, "https://chatgpt.com/api/auth/csrf", nil)
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "latency_ms": time.Since(started).Milliseconds(), "error": redactProxyCredentials(err.Error()), "proxy_source": proxySource, "has_proxy": proxyURL != ""}
	}
	response, err := client.Do(req)
	latency := time.Since(started).Milliseconds()
	if err != nil {
		return map[string]any{"ok": false, "status": 0, "latency_ms": latency, "error": redactProxyCredentials(err.Error()), "proxy_source": proxySource, "has_proxy": proxyURL != ""}
	}
	defer response.Body.Close()
	return map[string]any{"ok": response.StatusCode < 500, "status": response.StatusCode, "latency_ms": latency, "error": nil, "proxy_source": proxySource, "has_proxy": proxyURL != ""}
}

func (s *ProxyService) proxy(accountProxy string, resource bool, upstream bool) (string, string) {
	if accountProxy != "" {
		return normalizeProxyURL(accountProxy), "account"
	}
	if upstream && s.config.ProxyRuntime.Enabled && s.config.ProxyRuntime.EgressMode == "single_proxy" {
		if resource && s.config.ProxyRuntime.ResourceProxyURL != "" {
			return normalizeProxyURL(s.config.ProxyRuntime.ResourceProxyURL), "runtime_resource"
		}
		if s.config.ProxyRuntime.ProxyURL != "" {
			return normalizeProxyURL(s.config.ProxyRuntime.ProxyURL), "runtime"
		}
	}
	if s.config.Proxy != "" {
		return normalizeProxyURL(s.config.Proxy), "global"
	}
	return "", "direct"
}

var proxyCredentials = regexp.MustCompile(`(?i)((?:https?|socks5h?|socks)://)[^\s/@:]+:[^\s/@]+@`)

func redactProxyCredentials(value string) string {
	return proxyCredentials.ReplaceAllString(value, `${1}[REDACTED]@`)
}

func normalizeProxyURL(value string) string {
	if !strings.Contains(value, "://") {
		value = "http://" + value
	}
	if strings.HasPrefix(value, "socks://") {
		return "socks5h://" + strings.TrimPrefix(value, "socks://")
	}
	if strings.HasPrefix(value, "socks5://") {
		return "socks5h://" + strings.TrimPrefix(value, "socks5://")
	}
	return value
}

func parseCookies(value string) map[string]string {
	result := map[string]string{}
	for _, item := range strings.Split(value, ";") {
		name, content, ok := strings.Cut(item, "=")
		if ok {
			result[name] = content
		}
	}
	return result
}
