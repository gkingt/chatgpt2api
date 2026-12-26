package service

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	stdhttp "net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
)

type postConv401Stub struct {
	tls_client.HttpClient
	mu             sync.Mutex
	modeByTok      map[string]string // "poll_401" | "poll_401_fallback_404" | "download_url_401" | "cdn_401" | "slow_poll" | "policy" | "in_progress_copyright_then_img" | "ok"
	convCallsByTok map[string]int
	pollCountByCID map[string]int
	slowEnteredCh  chan struct{}
	slowEntered    sync.Once
	policyGateCh   chan struct{}
}

func (s *postConv401Stub) Do(req *http.Request) (*http.Response, error) {
	tok := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	s.mu.Lock()
	mode := s.modeByTok[tok]
	if s.convCallsByTok == nil {
		s.convCallsByTok = map[string]int{}
	}
	if req.URL.Path == "/backend-api/f/conversation" {
		s.convCallsByTok[tok]++
	}
	s.mu.Unlock()

	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")

	switch req.URL.Path {
	case "/":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("<html></html>"))}, nil
	case "/backend-api/sentinel/chat-requirements/prepare", "/backend-api/f/conversation/prepare":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	case "/backend-api/sentinel/chat-requirements/finalize":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"token":"test-only"}`))}, nil
	case "/backend-api/f/conversation":
		cid := "cid-" + mode
		if mode == "policy" {
			if s.policyGateCh != nil {
				select {
				case <-s.policyGateCh:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
			sse := fmt.Sprintf("data: {\"conversation_id\":%q,\"message\":{\"id\":\"m1\",\"author\":{\"role\":\"assistant\"},\"content\":{\"parts\":[\"抱歉，我暂时无法创建图像，因为该请求违反了我们的内容政策。\"]}}}\n\ndata: [DONE]\n", cid)
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(sse))}, nil
		}
		if mode == "unknown_text_bad_poll" {
			sse := fmt.Sprintf("data: {\"conversation_id\":%q,\"message\":{\"id\":\"m1\",\"author\":{\"role\":\"assistant\"},\"content\":{\"parts\":[\"正在为您处理，请稍候。\"]}}}\n\ndata: [DONE]\n", cid)
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(sse))}, nil
		}
		if mode == "slow_poll" && s.slowEnteredCh != nil {
			s.slowEntered.Do(func() { close(s.slowEnteredCh) })
		}
		sse := fmt.Sprintf("data: {\"conversation_id\":%q}\n\ndata: [DONE]\n", cid)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(sse))}, nil
	case "/backend-api/conversations/cid-policy":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"messages":[]}`))}, nil
	case "/backend-api/conversations/cid-async_policy":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"messages":[{"author":{"role":"assistant"},"status":"finished_successfully","recipient":"all","content":{"parts":["抱歉，我暂时无法创建图像，因为该请求违反了我们的内容政策。"]}}]}`))}, nil
	case "/backend-api/conversations/cid-async_quota":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"messages":[{"author":{"role":"assistant"},"status":"finished_successfully","recipient":"all","content":{"parts":["你的套餐目前额度不足，暂时无法创建图像，不过 17:11 后 会有更多额度可用。"]}}]}`))}, nil
	case "/backend-api/conversations/cid-in_progress_copyright_then_img":
		s.mu.Lock()
		if s.pollCountByCID == nil {
			s.pollCountByCID = map[string]int{}
		}
		s.pollCountByCID["in_progress_copyright"]++
		n := s.pollCountByCID["in_progress_copyright"]
		s.mu.Unlock()
		if n == 1 {
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"messages":[{"author":{"role":"user"},"content":{"parts":["画一张原创海报"]}},{"author":{"role":"assistant"},"status":"finished_successfully","recipient":"all","content":{"parts":["我会采用原创设计，避免涉及版权问题。"]}},{"author":{"role":"tool"},"status":"in_progress","content":{"parts":["正在生成图片……"]}}]}`))}, nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"messages":[{"author":{"role":"user"},"content":{"parts":["画一张原创海报"]}},{"author":{"role":"tool"},"status":"finished_successfully","content":{"parts":[{"content_type":"image_asset_pointer","metadata":{"generation":true},"asset_pointer":"file-service://mock-file"}]}}]}`))}, nil
	case "/backend-api/conversations/cid-unknown_text_bad_poll", "/backend-api/conversation/cid-unknown_text_bad_poll":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{invalid-json`))}, nil
	case "/backend-api/conversations/cid-slow_poll":
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(100 * time.Millisecond):
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"messages":[]}`))}, nil
		}
	case "/backend-api/conversations/cid-poll_401_fallback_404":
		return &http.Response{StatusCode: 401, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"token_revoked"}}`))}, nil
	case "/backend-api/conversation/cid-poll_401_fallback_404":
		return &http.Response{StatusCode: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"detail":"Not Found"}`))}, nil
	case "/backend-api/conversations/cid-poll_401", "/backend-api/conversation/cid-poll_401":
		if mode == "poll_401" {
			return &http.Response{StatusCode: 401, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"token_revoked","message":"Encountered invalidated oauth token"}}`))}, nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"messages":[{"author":{"role":"tool"},"content":{"parts":[{"content_type":"image_asset_pointer","metadata":{"generation":true},"asset_pointer":"file-service://mock-file"}]}}]}`))}, nil
	case "/backend-api/conversations/cid-download_url_401", "/backend-api/conversations/cid-cdn_401", "/backend-api/conversations/cid-ok":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"messages":[{"author":{"role":"tool"},"content":{"parts":[{"content_type":"image_asset_pointer","metadata":{"generation":true},"asset_pointer":"file-service://mock-file"}]}}]}`))}, nil
	case "/backend-api/files/download/mock-file":
		if mode == "download_url_401" {
			return &http.Response{StatusCode: 401, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"token_revoked"}}`))}, nil
		}
		if mode == "cdn_401" {
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"download_url":"https://cdn.invalid/cdn-401"}`))}, nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"download_url":"https://cdn.invalid/fixture"}`))}, nil
	case "/cdn-401":
		return &http.Response{StatusCode: 401, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("Signature expired"))}, nil
	case "/fixture":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(pngBytes)))}, nil
	default:
		return nil, fmt.Errorf("unexpected endpoint %s", req.URL.Path)
	}
}

func (*postConv401Stub) CloseIdleConnections() {}

func setupPostConvAI(t *testing.T, autoRemove bool, pollTimeout int, oauthTransport stdhttp.RoundTripper, accountsSpec map[string]string) (*repository.Repository, *AccountService, *AIService, *postConv401Stub, map[string]string) {
	t.Helper()
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "postconv.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	cfg := &config.Config{
		DefaultModel:   "gpt-6-2",
		ImageModelName: "gpt-image-2.6",
		Account:        config.AccountSettings{AutoRemoveInvalid: autoRemove},
		Image: config.ImageSettings{
			AccountConcurrency:     1,
			AccountRetries:         2,
			MaxAccountAttempts:     10,
			PollTimeoutSeconds:     pollTimeout,
			PollIntervalSeconds:    0.02,
			PollInitialWaitSeconds: 0.01,
			SignedURLRefreshes:     1,
			DownloadRetries:        0,
			DownloadURLRetries:     0,
		},
	}
	proxy := NewProxyService(cfg)
	stub := &postConv401Stub{modeByTok: map[string]string{}}
	proxy.tlsClient["|300"] = stub
	if oauthTransport != nil {
		proxy.clients[""] = &stdhttp.Client{Transport: oauthTransport}
	}
	accounts := NewAccountService(repo, proxy)
	tokByEmail := map[string]string{}
	emails := make([]string, 0, len(accountsSpec))
	for em := range accountsSpec {
		emails = append(emails, em)
	}
	for i := 0; i < len(emails); i++ {
		for j := i + 1; j < len(emails); j++ {
			if emails[j] < emails[i] {
				emails[i], emails[j] = emails[j], emails[i]
			}
		}
	}
	nowStr := time.Now().UTC().Format(time.RFC3339)
	for _, em := range emails {
		tok := makeJWT(em, "free", "client-web", time.Now().Add(48*time.Hour))
		tokByEmail[em] = tok
		stub.modeByTok[tok] = accountsSpec[em]
		emailCopy := em
		if _, _, err := repo.SaveAccounts(context.Background(), []repository.Account{{
			AccessToken:  tok,
			RefreshToken: "rt-" + em,
			Email:        &emailCopy,
			Type:         "free",
			Status:       "正常",
			CreatedAt:    nowStr,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	images := NewImageService(repo, cfg)
	images.root = t.TempDir()
	ai := NewAIService(accounts, nil, images, NewLogService(repo), proxy, cfg)
	return repo, accounts, ai, stub, tokByEmail
}

func TestWebPoll401RevokedDeletesAndSwitchesAccount(t *testing.T) {
	for _, autoRemove := range []bool{true, false} {
		t.Run(fmt.Sprintf("autoRemove_%v", autoRemove), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			oauth400 := oauthTransportFunc(func(r *stdhttp.Request) (*stdhttp.Response, error) {
				return &stdhttp.Response{
					StatusCode: stdhttp.StatusBadRequest,
					Header:     stdhttp.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant","error_description":"refresh token revoked"}`)),
				}, nil
			})
			repo, _, ai, _, _ := setupPostConvAI(t, autoRemove, 2, oauth400, map[string]string{
				"1-revoked@test": "poll_401",
				"2-healthy@test": "ok",
			})
			ident := Identity{ID: "u1", Routes: []string{"web"}}
			call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
			res, err := ai.Images(ctx, ImageRequest{Count: 1, Model: "gpt-image-2.6", Prompt: "draw"}, call)
			if err != nil || len(res) != 1 {
				t.Fatalf("expected failover after poll 401, got res=%d err=%v", len(res), err)
			}
			a1, err := repo.AccountByEmail(ctx, "1-revoked@test")
			if autoRemove {
				if !errors.Is(err, repository.ErrNotFound) {
					t.Fatalf("revoked account must be deleted when AutoRemoveInvalid=true, got err=%v acct=%+v", err, a1)
				}
			} else {
				if err != nil || a1.Status != "异常" {
					t.Fatalf("revoked account must be marked 异常 when AutoRemoveInvalid=false, got err=%v status=%q", err, a1.Status)
				}
			}
		})
	}
}

func TestWebPoll401RefreshesAndResumesWithoutRedraw(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	refreshedTok := makeJWT("1-refresh@test", "free", "client-web", time.Now().Add(72*time.Hour))
	oauthOK := oauthTransportFunc(func(r *stdhttp.Request) (*stdhttp.Response, error) {
		body := fmt.Sprintf(`{"access_token":%q,"refresh_token":"rt-new"}`, refreshedTok)
		return &stdhttp.Response{
			StatusCode: stdhttp.StatusOK,
			Header:     stdhttp.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})
	_, _, ai, stub, toks := setupPostConvAI(t, true, 2, oauthOK, map[string]string{
		"1-refresh@test": "poll_401",
	})
	stub.modeByTok[refreshedTok] = "ok"

	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
	res, err := ai.Images(ctx, ImageRequest{Count: 1, Model: "gpt-image-2.6", Prompt: "draw"}, call)
	if err != nil || len(res) != 1 {
		t.Fatalf("expected refresh and resume polling to succeed, got res=%d err=%v", len(res), err)
	}
	if stub.convCallsByTok[toks["1-refresh@test"]] != 1 || stub.convCallsByTok[refreshedTok] != 0 {
		t.Fatalf("must not redraw conversation after poll 401 refresh: old=%d new=%d", stub.convCallsByTok[toks["1-refresh@test"]], stub.convCallsByTok[refreshedTok])
	}
}

func TestWebDownloadURL401RevokedSwitchesAccount(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	oauth400 := oauthTransportFunc(func(r *stdhttp.Request) (*stdhttp.Response, error) {
		return &stdhttp.Response{
			StatusCode: stdhttp.StatusBadRequest,
			Header:     stdhttp.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)),
		}, nil
	})
	repo, _, ai, _, _ := setupPostConvAI(t, true, 2, oauth400, map[string]string{
		"1-dl401@test":   "download_url_401",
		"2-healthy@test": "ok",
	})
	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
	res, err := ai.Images(ctx, ImageRequest{Count: 1, Model: "gpt-image-2.6", Prompt: "draw"}, call)
	if err != nil || len(res) != 1 {
		t.Fatalf("expected failover after download URL 401, got res=%d err=%v", len(res), err)
	}
	if _, err := repo.AccountByEmail(ctx, "1-dl401@test"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("revoked account during download_url must be removed, got err=%v", err)
	}
}

func TestWebDownloadCDN401DoesNotMarkAccountInvalid(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	oauth400 := oauthTransportFunc(func(r *stdhttp.Request) (*stdhttp.Response, error) {
		return &stdhttp.Response{
			StatusCode: stdhttp.StatusBadRequest,
			Header:     stdhttp.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)),
		}, nil
	})
	repo, _, ai, _, _ := setupPostConvAI(t, true, 2, oauth400, map[string]string{
		"1-cdn401@test": "cdn_401",
	})
	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
	if _, err := ai.Images(ctx, ImageRequest{Count: 1, Model: "gpt-image-2.6", Prompt: "draw"}, call); err == nil {
		t.Fatal("expected CDN 401 to fail download")
	}
	acct, err := repo.AccountByEmail(ctx, "1-cdn401@test")
	if err != nil || acct.Status != "正常" {
		t.Fatalf("external CDN 401 must NOT delete or mark account invalid: err=%v status=%q", err, acct.Status)
	}
}

func TestWebPoll401RefreshNetworkErrorPreservesAccount(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	oauthNetErr := oauthTransportFunc(func(r *stdhttp.Request) (*stdhttp.Response, error) {
		return nil, errors.New("proxy dial timeout")
	})
	repo, _, ai, _, _ := setupPostConvAI(t, true, 2, oauthNetErr, map[string]string{
		"1-neterr@test":  "poll_401",
		"2-healthy@test": "ok",
	})
	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
	res, err := ai.Images(ctx, ImageRequest{Count: 1, Model: "gpt-image-2.6", Prompt: "draw"}, call)
	if err != nil || len(res) != 1 {
		t.Fatalf("expected failover to account 2 on transient refresh failure, got res=%d err=%v", len(res), err)
	}
	acct, err := repo.AccountByEmail(ctx, "1-neterr@test")
	if err != nil || acct.Status != "正常" {
		t.Fatalf("transient refresh error during poll 401 must preserve account: err=%v status=%q", err, acct.Status)
	}
}

func TestImagesBatchFailFastCancelsSlowSiblings(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_, _, ai, _, _ := setupPostConvAI(t, false, 10, nil, map[string]string{
		"1-policy@test": "policy",
		"2-slow@test":   "slow_poll",
	})
	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
	start := time.Now()
	_, err := ai.Images(ctx, ImageRequest{Count: 2, Model: "gpt-image-2.6", Prompt: "bad"}, call)
	elapsed := time.Since(start)
	var ie *ImageError
	if !errors.As(err, &ie) || ie.Status != 400 || ie.Code != "content_policy_violation" {
		t.Fatalf("expected first real error 400 content_policy_violation, got %v", err)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("batch fail-fast took %v, expected < 2s instead of waiting for 10s poll timeout", elapsed)
	}
}

func TestRefreshScheduledProbesAndRemovesRevokedUnverifiedAccount(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "probe.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	var mu sync.Mutex
	meCalls := map[string]int{}
	tokRevoked := makeJWT("revoked@test", "free", "client-web", time.Now().Add(48*time.Hour))
	tokHealthy := makeJWT("healthy@test", "free", "client-web", time.Now().Add(48*time.Hour))
	tokNetErr := makeJWT("neterr@test", "free", "client-web", time.Now().Add(48*time.Hour))

	backendSrv := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if r.URL.Path == "/backend-api/accounts/check/v4-2023-04-27" {
			w.WriteHeader(stdhttp.StatusOK)
			_, _ = w.Write([]byte(`{"accounts":{"default":{"account":{"account_id":"a1","plan_type":"free"}}}}`))
			return
		}
		if r.URL.Path == "/backend-api/me" {
			mu.Lock()
			meCalls[tok]++
			mu.Unlock()
			switch tok {
			case tokHealthy:
				w.WriteHeader(stdhttp.StatusOK)
				_, _ = w.Write([]byte(`{"email":"healthy@test"}`))
			default:
				w.WriteHeader(stdhttp.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":"token_revoked"}}`))
			}
			return
		}
		w.WriteHeader(stdhttp.StatusNotFound)
	}))
	defer backendSrv.Close()

	oauthSrv := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "rt-neterr") {
			w.WriteHeader(stdhttp.StatusBadGateway)
			_, _ = w.Write([]byte("bad gateway"))
			return
		}
		w.WriteHeader(stdhttp.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer oauthSrv.Close()

	cfg := &config.Config{
		Account: config.AccountSettings{AutoRemoveInvalid: true},
	}
	proxy := NewProxyService(cfg)
	accounts := NewAccountService(repo, proxy).WithUpstreamBaseURLs(backendSrv.URL, oauthSrv.URL)

	oldCreated := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
	recentRefresh := time.Now().UTC().Format(time.RFC3339)
	emRevoked, emHealthy, emNetErr := "revoked@test", "healthy@test", "neterr@test"
	if _, _, err := repo.SaveAccounts(ctx, []repository.Account{
		{AccessToken: tokRevoked, RefreshToken: "rt-revoked", Email: &emRevoked, Type: "free", Status: "正常", Fail: 1, CreatedAt: oldCreated, LastRefreshAt: &recentRefresh},
		{AccessToken: tokNetErr, RefreshToken: "rt-neterr", Email: &emNetErr, Type: "free", Status: "正常", Fail: 1, CreatedAt: oldCreated, LastRefreshAt: &recentRefresh},
		{AccessToken: tokHealthy, RefreshToken: "rt-healthy", Email: &emHealthy, Type: "free", Status: "正常", Fail: 0, CreatedAt: oldCreated, LastRefreshAt: &recentRefresh},
	}); err != nil {
		t.Fatal(err)
	}

	if err := accounts.RefreshScheduled(ctx); err != nil {
		t.Fatalf("RefreshScheduled failed: %v", err)
	}
	// 1. 确认 token_revoked + invalid_grant 的号已被删除
	if _, err := repo.AccountByEmail(ctx, emRevoked); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("revoked account must be removed by scheduled probe, got err=%v", err)
	}
	// 2. OAuth 502（瞬时故障）的号绝不被误删
	if a, err := repo.AccountByEmail(ctx, emNetErr); err != nil || a.Status != "正常" {
		t.Fatalf("transient oauth error account must stay normal: err=%v status=%q", err, a.Status)
	}
	// 3. 健康的未用号通过检查且 30 分钟冷却期内不重复探测
	if a, err := repo.AccountByEmail(ctx, emHealthy); err != nil || a.Status != "正常" {
		t.Fatalf("healthy account must stay normal: err=%v status=%q", err, a.Status)
	}
	if err := accounts.RefreshScheduled(ctx); err != nil {
		t.Fatalf("second RefreshScheduled failed: %v", err)
	}
	mu.Lock()
	healthyProbes := meCalls[tokHealthy]
	mu.Unlock()
	if healthyProbes != 1 {
		t.Fatalf("healthy account /me calls = %d, want 1 (respect 30m probe cooldown)", healthyProbes)
	}
}

func TestWebPoll401PrimaryNotMaskedByFallbackAndLogsTokenSwitch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	oauth400 := oauthTransportFunc(func(r *stdhttp.Request) (*stdhttp.Response, error) {
		return &stdhttp.Response{
			StatusCode: stdhttp.StatusBadRequest,
			Header:     stdhttp.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)),
		}, nil
	})
	repo, _, ai, _, _ := setupPostConvAI(t, true, 2, oauth400, map[string]string{
		"1-revoked404@test": "poll_401_fallback_404",
		"2-healthy@test":    "ok",
	})
	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
	res, err := ai.Images(ctx, ImageRequest{Count: 1, Model: "gpt-image-2.6", Prompt: "draw"}, call)
	if err != nil || len(res) != 1 {
		t.Fatalf("expected failover when primary /conversations returns 401 and fallback would return 404, got res=%d err=%v", len(res), err)
	}
	if _, err := repo.AccountByEmail(ctx, "1-revoked404@test"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("revoked account must be deleted, got err=%v", err)
	}
	logged, _, err := repo.Logs(ctx, "", "", 1, 10)
	if err != nil || len(logged) == 0 {
		t.Fatalf("expected call log to be saved, err=%v", err)
	}
	if !strings.Contains(fmt.Sprint(logged[0].Detail["events"]), "账号令牌失效切换其他账号重试") {
		t.Fatalf("expected token-switch log message, got events=%v", logged[0].Detail["events"])
	}
}

func TestImagesBatchFailFastInterruptsInitialWaitAndPreservesSiblingFailCount(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	repo, _, ai, stub, _ := setupPostConvAI(t, false, 10, nil, map[string]string{
		"1-policy@test": "policy",
		"2-slow@test":   "slow_poll",
	})
	ai.config.Image.PollInitialWaitSeconds = 5
	stub.slowEnteredCh = make(chan struct{})
	stub.policyGateCh = make(chan struct{})
	go func() {
		select {
		case <-stub.slowEnteredCh:
			// 稍等让慢兄弟进入 PollImages 首次等待，再放行 policy 触发 fail-fast
			time.Sleep(50 * time.Millisecond)
			close(stub.policyGateCh)
		case <-ctx.Done():
		}
	}()

	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
	start := time.Now()
	_, err := ai.Images(ctx, ImageRequest{Count: 2, Model: "gpt-image-2.6", Prompt: "bad"}, call)
	elapsed := time.Since(start)
	var ie *ImageError
	if !errors.As(err, &ie) || ie.Status != 400 || ie.Code != "content_policy_violation" {
		t.Fatalf("expected 400 content_policy_violation, got %v", err)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("batch fail-fast did not interrupt 5s PollInitialWait: elapsed=%v", elapsed)
	}
	slowAcct, err := repo.AccountByEmail(ctx, "2-slow@test")
	if err != nil {
		t.Fatalf("load slow account: %v", err)
	}
	if slowAcct.Fail != 0 || slowAcct.ImageInflight != 0 || slowAcct.UploadInflight != 0 {
		t.Fatalf("canceled sibling must not increment fail or leak inflight: fail=%d img_inflight=%d up_inflight=%d", slowAcct.Fail, slowAcct.ImageInflight, slowAcct.UploadInflight)
	}
}

func TestMarkInvalidIfTokenMatchesAtomicDeleteProtectsRefreshedToken(t *testing.T) {
	ctx := context.Background()
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "atomic_delete.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	cfg := &config.Config{Account: config.AccountSettings{AutoRemoveInvalid: true}}
	accounts := NewAccountService(repo, NewProxyService(cfg))

	em := "race@test"
	oldTok := makeJWT(em, "free", "client-web", time.Now().Add(24*time.Hour))
	newTok := makeJWT(em, "free", "client-web", time.Now().Add(72*time.Hour))
	if _, _, err := repo.SaveAccounts(ctx, []repository.Account{{
		AccessToken: oldTok, RefreshToken: "rt-1", Email: &em, Type: "free", Status: "正常", CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}}); err != nil {
		t.Fatal(err)
	}
	acct, err := repo.AccountByEmail(ctx, em)
	if err != nil {
		t.Fatal(err)
	}
	updated := acct
	updated.AccessToken = newTok
	if _, replaced, err := repo.ReplaceAccountTokenIfMatches(ctx, acct.ID, oldTok, updated); err != nil || !replaced {
		t.Fatalf("replace token failed: replaced=%v err=%v", replaced, err)
	}
	// 用旧 token 调用 MarkInvalidIfTokenMatches，绝不能删除已经换上新 token 的账号
	accounts.MarkInvalidIfTokenMatches(ctx, acct.ID, oldTok, "token invalidated")
	stillThere, err := repo.AccountByEmail(ctx, em)
	if err != nil || stillThere.AccessToken != newTok {
		t.Fatalf("refreshed account was wrongly deleted or altered: err=%v tokMatch=%v", err, stillThere.AccessToken == newTok)
	}
	// 用匹配的当前 token 调用则原子删除
	accounts.MarkInvalidIfTokenMatches(ctx, acct.ID, newTok, "token invalidated")
	if _, err := repo.AccountByEmail(ctx, em); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("matching token must be atomically deleted, got err=%v", err)
	}
}

func TestRefreshScheduledProbeFairRotationNoStarvation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "rotation.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	tokRevoked4 := makeJWT("4-revoked@test", "free", "client-web", time.Now().Add(48*time.Hour))
	backendSrv := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if r.URL.Path == "/backend-api/accounts/check/v4-2023-04-27" {
			w.WriteHeader(stdhttp.StatusOK)
			_, _ = w.Write([]byte(`{"accounts":{"default":{"account":{"account_id":"a1","plan_type":"free"}}}}`))
			return
		}
		if r.URL.Path == "/backend-api/me" {
			if tok == tokRevoked4 {
				w.WriteHeader(stdhttp.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":"token_revoked"}}`))
				return
			}
			// 前 3 个号模拟持续 502 代理瞬时故障
			w.WriteHeader(stdhttp.StatusBadGateway)
			_, _ = w.Write([]byte("proxy 502"))
			return
		}
		w.WriteHeader(stdhttp.StatusNotFound)
	}))
	defer backendSrv.Close()

	oauthSrv := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		w.WriteHeader(stdhttp.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer oauthSrv.Close()

	cfg := &config.Config{Account: config.AccountSettings{AutoRemoveInvalid: true}}
	accounts := NewAccountService(repo, NewProxyService(cfg)).WithUpstreamBaseURLs(backendSrv.URL, oauthSrv.URL)

	oldCreated := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
	recentRefresh := time.Now().UTC().Format(time.RFC3339)
	accts := make([]repository.Account, 0, 4)
	for i := 1; i <= 3; i++ {
		em := fmt.Sprintf("%d-flaky@test", i)
		tok := makeJWT(em, "free", "client-web", time.Now().Add(48*time.Hour))
		accts = append(accts, repository.Account{
			AccessToken: tok, RefreshToken: "rt-flaky", Email: &em, Type: "free", Status: "正常", Fail: 2, CreatedAt: oldCreated, LastRefreshAt: &recentRefresh,
		})
	}
	em4 := "4-revoked@test"
	accts = append(accts, repository.Account{
		AccessToken: tokRevoked4, RefreshToken: "rt-revoked", Email: &em4, Type: "free", Status: "正常", Fail: 0, CreatedAt: oldCreated, LastRefreshAt: &recentRefresh,
	})
	if _, _, err := repo.SaveAccounts(ctx, accts); err != nil {
		t.Fatal(err)
	}

	// 第 1 轮抽检前 3 个瞬时 502 故障号（均进入 5 分钟短退避）
	if err := accounts.RefreshScheduled(ctx); err != nil {
		t.Fatalf("round 1 failed: %v", err)
	}
	// 第 2 轮必须轮转到第 4 个死号并将其清理，绝不被前 3 个永久饿死
	if err := accounts.RefreshScheduled(ctx); err != nil {
		t.Fatalf("round 2 failed: %v", err)
	}
	if _, err := repo.AccountByEmail(ctx, em4); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("4th revoked account must be probed and removed without starvation, got err=%v", err)
	}
	for i := 1; i <= 3; i++ {
		em := fmt.Sprintf("%d-flaky@test", i)
		if _, err := repo.AccountByEmail(ctx, em); err != nil {
			t.Fatalf("flaky 502 account %s must NOT be deleted: %v", em, err)
		}
	}
}

func TestWebPoll401OAuthHangBoundedByPollBudget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	oauthHang := oauthTransportFunc(func(r *stdhttp.Request) (*stdhttp.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	repo, _, ai, _, _ := setupPostConvAI(t, true, 1, oauthHang, map[string]string{
		"1-hang@test": "poll_401",
	})
	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
	start := time.Now()
	_, err := ai.Images(ctx, ImageRequest{Count: 1, Model: "gpt-image-2.6", Prompt: "draw"}, call)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "ChatGPT 生图超时") {
		t.Fatalf("expected poll timeout when OAuth refresh exceeds poll budget, got err=%v", err)
	}
	if elapsed >= 2500*time.Millisecond {
		t.Fatalf("poll 401 OAuth refresh exceeded poll budget: elapsed=%v", elapsed)
	}
	acct, err := repo.AccountByEmail(ctx, "1-hang@test")
	if err != nil || acct.Status != "正常" {
		t.Fatalf("timed-out OAuth refresh must preserve account: err=%v status=%q", err, acct.Status)
	}
}

func TestRefreshTokenForEmailLockRespectsContextCancel(t *testing.T) {
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "lock_cancel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	inOAuth := make(chan struct{})
	releaseOAuth := make(chan struct{})
	em := "lock@test"
	oldTok := makeJWT(em, "free", "client-web", time.Now().Add(24*time.Hour))
	newTok := makeJWT(em, "free", "client-web", time.Now().Add(72*time.Hour))

	oauthSrv := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		close(inOAuth)
		<-releaseOAuth
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(stdhttp.StatusOK)
		_, _ = w.Write([]byte(fmt.Sprintf(`{"access_token":%q,"refresh_token":"rt-new"}`, newTok)))
	}))
	defer oauthSrv.Close()

	cfg := &config.Config{}
	accounts := NewAccountService(repo, NewProxyService(cfg)).WithUpstreamBaseURLs("", oauthSrv.URL)
	if _, _, err := repo.SaveAccounts(context.Background(), []repository.Account{{
		AccessToken: oldTok, RefreshToken: "rt-1", Email: &em, Type: "free", Status: "正常", CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}}); err != nil {
		t.Fatal(err)
	}

	holderDone := make(chan error, 1)
	go func() {
		_, _, refreshErr := accounts.refreshTokenForEmail(context.Background(), em, oldTok, true, 0)
		holderDone <- refreshErr
	}()
	<-inOAuth

	waiterCtx, cancelWaiter := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelWaiter()
	start := time.Now()
	_, authFailed, waiterErr := accounts.refreshTokenForEmail(waiterCtx, em, oldTok, true, 0)
	elapsed := time.Since(start)
	if !errors.Is(waiterErr, context.DeadlineExceeded) || authFailed {
		t.Fatalf("expected waiter to exit with DeadlineExceeded and authFailed=false, got err=%v authFailed=%v", waiterErr, authFailed)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("waiter stayed blocked on email lock for %v", elapsed)
	}

	close(releaseOAuth)
	if err := <-holderDone; err != nil {
		t.Fatalf("holder refresh failed: %v", err)
	}
	acct, err := repo.AccountByEmail(context.Background(), em)
	if err != nil || acct.AccessToken != newTok {
		t.Fatalf("holder refresh must persist new token: err=%v matched=%v", err, acct.AccessToken == newTok)
	}
	accounts.locksMu.Lock()
	remainingLocks := len(accounts.locks)
	accounts.locksMu.Unlock()
	if remainingLocks != 0 {
		t.Fatalf("expected idle email locks to be cleaned up, got %d entries", remainingLocks)
	}
}

func TestWebPostConv401RedrawCappedByMaxPostConvRedraws(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	oauth400 := oauthTransportFunc(func(r *stdhttp.Request) (*stdhttp.Response, error) {
		return &stdhttp.Response{
			StatusCode: stdhttp.StatusBadRequest,
			Header:     stdhttp.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)),
		}, nil
	})
	_, _, ai, stub, _ := setupPostConvAI(t, true, 2, oauth400, map[string]string{
		"1-revoked@test": "poll_401",
		"2-revoked@test": "poll_401",
		"3-revoked@test": "poll_401",
		"4-revoked@test": "poll_401",
		"5-healthy@test": "ok",
	})
	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
	_, err := ai.Images(ctx, ImageRequest{Count: 1, Model: "gpt-image-2.6", Prompt: "draw"}, call)
	if err == nil {
		t.Fatal("expected post-conv redraw cap to stop before reaching 5th account")
	}
	totalConvCalls := 0
	for _, n := range stub.convCallsByTok {
		totalConvCalls += n
	}
	wantCalls := maxPostConvRedraws + 1
	if totalConvCalls != wantCalls {
		t.Fatalf("total conversation starts = %d, want %d (1 initial + %d redraws)", totalConvCalls, wantCalls, maxPostConvRedraws)
	}
}

func TestWebPollAsyncPolicyAndQuotaStopEarly(t *testing.T) {
	t.Run("async_policy_stops_immediately", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _, ai, _, _ := setupPostConvAI(t, false, 10, nil, map[string]string{
			"1-asyncpolicy@test": "async_policy",
			"2-healthy@test":     "ok",
		})
		ident := Identity{ID: "u1", Routes: []string{"web"}}
		call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
		start := time.Now()
		_, err := ai.Images(ctx, ImageRequest{Count: 1, Model: "gpt-image-2.6", Prompt: "bad"}, call)
		elapsed := time.Since(start)
		var ie *ImageError
		if !errors.As(err, &ie) || ie.Status != 400 || ie.Code != "content_policy_violation" {
			t.Fatalf("expected 400 content_policy_violation, got %v", err)
		}
		if elapsed >= 2*time.Second {
			t.Fatalf("async policy refusal should stop immediately instead of waiting 10s poll timeout: elapsed=%v", elapsed)
		}
	})

	t.Run("async_quota_cools_down_and_switches", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		repo, _, ai, _, _ := setupPostConvAI(t, false, 10, nil, map[string]string{
			"1-asyncquota@test": "async_quota",
			"2-healthy@test":    "ok",
		})
		ident := Identity{ID: "u1", Routes: []string{"web"}}
		call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
		start := time.Now()
		res, err := ai.Images(ctx, ImageRequest{Count: 1, Model: "gpt-image-2.6", Prompt: "draw"}, call)
		elapsed := time.Since(start)
		if err != nil || len(res) != 1 {
			t.Fatalf("expected async quota refusal to switch to healthy account, got res=%d err=%v", len(res), err)
		}
		if elapsed >= 2*time.Second {
			t.Fatalf("async quota switch took %v, expected < 2s", elapsed)
		}
		a1, err := repo.AccountByEmail(ctx, "1-asyncquota@test")
		if err != nil || a1.ImageCooldownUntil <= time.Now().Unix() {
			t.Fatalf("expected account 1 to enter image cooldown: err=%v acct=%+v", err, a1)
		}
	})
}

func TestWebUnknownAssistantTextDoesNotMaskNonTimeoutPollError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, ai, _, _ := setupPostConvAI(t, false, 2, nil, map[string]string{
		"1-badpoll@test": "unknown_text_bad_poll",
	})
	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
	_, err := ai.Images(ctx, ImageRequest{Count: 1, Model: "gpt-image-2.6", Prompt: "draw"}, call)
	if err == nil {
		t.Fatal("expected poll decode error")
	}
	if strings.Contains(err.Error(), "正在为您处理") {
		t.Fatalf("unknown assistant text must NOT mask real poll decode error, got: %v", err)
	}
}

func TestFinishImageLeaseIdempotentOnDeletedAccount(t *testing.T) {
	ctx := context.Background()
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "lease_deleted.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	em := "gone@test"
	tok := makeJWT(em, "free", "client-web", time.Now().Add(24*time.Hour))
	if _, _, err := repo.SaveAccounts(ctx, []repository.Account{{
		AccessToken: tok, Email: &em, Type: "free", Status: "正常", CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := repo.AcquireImageAccount(ctx, repository.ImageSelectFilter{Routes: []string{"web"}, NowUnix: time.Now().Unix()}, 1)
	if err != nil || !ok {
		t.Fatalf("acquire lease failed: ok=%v err=%v", ok, err)
	}
	deleted, err := repo.DeleteAccountIfTokenMatches(ctx, lease.AccountID, tok)
	if err != nil || !deleted {
		t.Fatalf("delete account failed: deleted=%v err=%v", deleted, err)
	}
	if _, err := repo.FinishImageLease(ctx, lease, repository.ImageOutcome{Kind: repository.ImageOutcomeFail}); err != nil {
		t.Fatalf("FinishImageLease on deleted account must be idempotent nil error, got: %v", err)
	}
}

func TestCleanupExpiredUsesCandidateQueryAndCleanupSkipsWhenDiskSufficient(t *testing.T) {
	ctx := context.Background()
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "files_cleanup.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	oldTime := time.Now().Add(-10 * 24 * time.Hour)
	newTime := time.Now().Add(-1 * time.Hour)
	if err := repo.SaveFile(ctx, repository.File{
		Path: "2026/12/15/old.png", Kind: "image", Name: "old.png",
		Date: oldTime.Format("2006-01-02"), CreatedAt: oldTime.Format("2006-01-02 15:04:05"),
		Storage: "local", Local: true, ContentType: "image/png",
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveFile(ctx, repository.File{
		Path: "2026/12/26/new.png", Kind: "image", Name: "new.png",
		Date: newTime.Format("2006-01-02"), CreatedAt: newTime.Format("2006-01-02 15:04:05"),
		Storage: "local", Local: true, ContentType: "image/png",
	}); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{Image: config.ImageSettings{RetentionDays: 7}}
	images := NewImageService(repo, cfg)
	images.root = t.TempDir()

	if err := images.CleanupExpired(ctx); err != nil {
		t.Fatalf("CleanupExpired failed: %v", err)
	}
	if _, err := repo.File(ctx, "2026/12/15/old.png"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("expired image record should be deleted, got err=%v", err)
	}
	if _, err := repo.File(ctx, "2026/12/26/new.png"); err != nil {
		t.Fatalf("recent image record must be preserved, got err=%v", err)
	}

	res, err := images.Cleanup(ctx, 1, false)
	if err != nil {
		t.Fatalf("Cleanup failed: %v", err)
	}
	if done, _ := res["done"].(bool); !done {
		t.Fatalf("expected Cleanup early exit with done=true when disk free >= 1MB, got %+v", res)
	}
}

func TestLastRetryAfterPreservedWhenFinalInsufficientQuotaHasZeroRetryAfter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, ai, _, _ := setupPostConvAI(t, false, 2, nil, map[string]string{
		"1-quota@test": "async_quota",
	})
	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
	_, err := ai.Images(ctx, ImageRequest{Count: 1, Model: "gpt-image-2.6", Prompt: "draw"}, call)
	var ie *ImageError
	if !errors.As(err, &ie) || ie.Status != 429 || ie.Code != "insufficient_quota" {
		t.Fatalf("expected 429 insufficient_quota, got %v", err)
	}
	if ie.RetryAfter <= 0 {
		t.Fatalf("expected preserved positive RetryAfter, got %d", ie.RetryAfter)
	}
}

func TestRefreshTokenPersistsNewCredentialsEvenIfBatchCanceledAfterOAuth(t *testing.T) {
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "oauth_persist_cancel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	em := "rotated@test"
	oldTok := makeJWT(em, "free", "client-web", time.Now().Add(24*time.Hour))
	newTok := makeJWT(em, "free", "client-web", time.Now().Add(72*time.Hour))
	if _, _, err := repo.SaveAccounts(context.Background(), []repository.Account{{
		AccessToken: oldTok, RefreshToken: "rt-old", Email: &em, Type: "free", Status: "正常", CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}}); err != nil {
		t.Fatal(err)
	}

	reqCtx, cancelReq := context.WithCancel(context.Background())
	oauthTransport := oauthTransportFunc(func(r *stdhttp.Request) (*stdhttp.Response, error) {
		// 模拟 OAuth 响应已经成功返回后、落库之前，调用方/批次 Context 被取消
		cancelReq()
		body := fmt.Sprintf(`{"access_token":%q,"refresh_token":"rt-rotated-new"}`, newTok)
		return &stdhttp.Response{
			StatusCode: stdhttp.StatusOK,
			Header:     stdhttp.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})
	cfg := &config.Config{}
	proxy := NewProxyService(cfg)
	proxy.clients[""] = &stdhttp.Client{Transport: oauthTransport}
	accounts := NewAccountService(repo, proxy)

	gotTok, authFailed, refreshErr := accounts.refreshTokenForEmail(reqCtx, em, oldTok, true, 0)
	if refreshErr != nil || authFailed || gotTok != newTok {
		t.Fatalf("expected rotated token to persist despite ctx cancel after OAuth response: tokMatch=%v authFailed=%v err=%v", gotTok == newTok, authFailed, refreshErr)
	}
	acct, err := repo.AccountByEmail(context.Background(), em)
	if err != nil {
		t.Fatalf("load account after refresh: %v", err)
	}
	if acct.AccessToken != newTok || acct.RefreshToken != "rt-rotated-new" {
		t.Fatalf("new AT/RT must be persisted in DB: atMatch=%v rt=%q", acct.AccessToken == newTok, acct.RefreshToken)
	}
}

func TestImageSaveWebDAVRespectsBatchCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	webdavEntered := make(chan struct{})
	var enteredOnce sync.Once
	hangWebDAV := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		enteredOnce.Do(func() { close(webdavEntered) })
		<-r.Context().Done()
	}))
	defer hangWebDAV.Close()

	repo, _, ai, stub, _ := setupPostConvAI(t, false, 5, nil, map[string]string{
		"1-policy@test": "policy",
		"2-ok@test":     "ok",
	})
	ai.config.Image.Storage.Enabled = true
	ai.config.Image.Storage.Mode = "both"
	ai.config.Image.Storage.WebDAVURL = hangWebDAV.URL
	ai.config.Image.Storage.WebDAVRootPath = "images"
	stub.policyGateCh = make(chan struct{})
	go func() {
		select {
		case <-webdavEntered:
			close(stub.policyGateCh)
		case <-ctx.Done():
		}
	}()

	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
	start := time.Now()
	_, err := ai.Images(ctx, ImageRequest{Count: 2, Model: "gpt-image-2.6", Prompt: "bad"}, call)
	elapsed := time.Since(start)
	var ie *ImageError
	if !errors.As(err, &ie) || ie.Status != 400 || ie.Code != "content_policy_violation" {
		t.Fatalf("expected 400 content_policy_violation, got %v", err)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("hanging WebDAV write blocked batch fail-fast: elapsed=%v", elapsed)
	}
	acct, err := repo.AccountByEmail(ctx, "2-ok@test")
	if err != nil {
		t.Fatalf("load ok account: %v", err)
	}
	if acct.ImageInflight != 0 || acct.UploadInflight != 0 {
		t.Fatalf("account lease must be released after WebDAV cancel: img=%d up=%d", acct.ImageInflight, acct.UploadInflight)
	}
}

func TestWebPollDoesNotMisclassifyInProgressCopyrightTextBeforeToolImage(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, ai, _, _ := setupPostConvAI(t, false, 5, nil, map[string]string{
		"1-gen@test": "in_progress_copyright_then_img",
	})
	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/generations", "gpt-image-2.6", "gen", "draw", time.Now())
	res, err := ai.Images(ctx, ImageRequest{Count: 1, Model: "gpt-image-2.6", Prompt: "draw"}, call)
	if err != nil || len(res) != 1 {
		t.Fatalf("in-progress tool generation with copyright disclaimer must NOT be misclassified as policy violation: res=%d err=%v", len(res), err)
	}
}

func TestImageSaveDuplicateBytesCancelRollbackPreservesFirst(t *testing.T) {
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "dup_save.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	var mu sync.Mutex
	webdavFiles := map[string][]byte{}
	putCount := 0
	var cancelSecond context.CancelFunc
	webdavSrv := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		switch r.Method {
		case "MKCOL":
			w.WriteHeader(stdhttp.StatusCreated)
		case stdhttp.MethodPut:
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			webdavFiles[r.URL.Path] = body
			putCount++
			currentPut := putCount
			mu.Unlock()
			w.WriteHeader(stdhttp.StatusCreated)
			if currentPut == 2 && cancelSecond != nil {
				// 第 2 次相同内容写完 WebDAV 后取消上下文，使后续 SaveFile 失败并触发回滚
				cancelSecond()
			}
		case stdhttp.MethodDelete:
			mu.Lock()
			delete(webdavFiles, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(stdhttp.StatusNoContent)
		default:
			w.WriteHeader(stdhttp.StatusOK)
		}
	}))
	defer webdavSrv.Close()

	cfg := &config.Config{}
	cfg.Image.Storage.Enabled = true
	cfg.Image.Storage.Mode = "both"
	cfg.Image.Storage.WebDAVURL = webdavSrv.URL
	cfg.Image.Storage.WebDAVRootPath = "images"

	images := NewImageService(repo, cfg)
	images.root = t.TempDir()
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")

	first, err := images.Save(context.Background(), pngBytes, "http://localhost:8007", "same")
	if err != nil {
		t.Fatalf("first Save failed: %v", err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancelSecond = cancel2
	defer cancel2()
	if _, err := images.Save(ctx2, pngBytes, "http://localhost:8007", "same"); err == nil {
		t.Fatal("expected second Save to fail when canceled before SaveFile")
	}

	// 验证第 1 次保存的本地文件、WebDAV 文件和 DB 记录完全未被回滚误删，且第 2 次残留已清理
	if got, err := images.Bytes(context.Background(), first.Rel); err != nil || len(got) == 0 {
		t.Fatalf("first saved local image was damaged or deleted: err=%v len=%d", err, len(got))
	}
	if _, err := repo.File(context.Background(), first.Rel); err != nil {
		t.Fatalf("first DB file record missing: %v", err)
	}
	mu.Lock()
	remainingRemote := len(webdavFiles)
	firstRemoteExists := len(webdavFiles["/images/"+first.Rel]) > 0
	mu.Unlock()
	if remainingRemote != 1 || !firstRemoteExists {
		t.Fatalf("expected exactly 1 remote file (first), got count=%d firstExists=%v", remainingRemote, firstRemoteExists)
	}
}
