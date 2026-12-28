package service

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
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

type phase2WebStub struct {
	tls_client.HttpClient
	mu             sync.Mutex
	behaviorByTok  map[string]string
	pollCountByCID map[string]int
	usedAccounts   []string
	slowDelay      time.Duration
}

func (stub *phase2WebStub) Do(req *http.Request) (*http.Response, error) {
	tok := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	stub.mu.Lock()
	mode := stub.behaviorByTok[tok]
	if req.URL.Path == "/backend-api/f/conversation" {
		stub.usedAccounts = append(stub.usedAccounts, tok)
	}
	slowDelay := stub.slowDelay
	stub.mu.Unlock()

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
		switch mode {
		case "plain_text":
			sse := fmt.Sprintf("data: {\"conversation_id\":%q,\"message\":{\"id\":\"m1\",\"author\":{\"role\":\"assistant\"},\"content\":{\"parts\":[\"Here is your polished English prompt: A cybernetic character in silver lighting.\"]}}}\n\ndata: [DONE]\n", cid)
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(sse))}, nil
		case "output_policy":
			sse := fmt.Sprintf("data: {\"conversation_id\":%q,\"message\":{\"id\":\"m1\",\"author\":{\"role\":\"assistant\"},\"content\":{\"parts\":[\"非常抱歉，生成的图片可能违反了我们的内容政策。如果你认为此判断有误，请重试或修改提示语。\"]}}}\n\ndata: [DONE]\n", cid)
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(sse))}, nil
		case "ok_slow":
			if slowDelay > 0 {
				select {
				case <-time.After(slowDelay):
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
			sse := fmt.Sprintf("data: {\"conversation_id\":%q}\n\ndata: [DONE]\n", cid)
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(sse))}, nil
		default:
			sse := fmt.Sprintf("data: {\"conversation_id\":%q}\n\ndata: [DONE]\n", cid)
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(sse))}, nil
		}
	case "/backend-api/conversations/cid-plain_text":
		stub.mu.Lock()
		if stub.pollCountByCID == nil {
			stub.pollCountByCID = map[string]int{}
		}
		stub.pollCountByCID["cid-plain_text"]++
		stub.mu.Unlock()
		body := `{"messages":[{"author":{"role":"user"},"status":"finished_successfully","content":{"parts":["请转成英文并润色"]}},{"author":{"role":"assistant"},"status":"finished_successfully","recipient":"all","content":{"parts":["Here is your polished English prompt: A cybernetic character in silver lighting."]}}]}`
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	case "/backend-api/conversations/cid-progress_then_img":
		stub.mu.Lock()
		if stub.pollCountByCID == nil {
			stub.pollCountByCID = map[string]int{}
		}
		stub.pollCountByCID["cid-progress_then_img"]++
		n := stub.pollCountByCID["cid-progress_then_img"]
		stub.mu.Unlock()
		if n <= 3 {
			body := `{"messages":[{"author":{"role":"user"},"status":"finished_successfully","content":{"parts":["draw"]}},{"author":{"role":"assistant"},"status":"finished_successfully","recipient":"all","content":{"parts":["好的，正在为您绘制商品图，请稍候。"]}}]}`
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"messages":[{"author":{"role":"tool"},"content":{"parts":[{"content_type":"image_asset_pointer","metadata":{"generation":true},"asset_pointer":"file-service://mock-file"}]}}]}`))}, nil
	case "/backend-api/conversations/cid-output_policy":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"messages":[]}`))}, nil
	case "/backend-api/conversations/cid-hang_poll":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"messages":[]}`))}, nil
	case "/backend-api/conversations/cid-ok", "/backend-api/conversations/cid-ok_slow":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"messages":[{"author":{"role":"tool"},"content":{"parts":[{"content_type":"image_asset_pointer","metadata":{"generation":true},"asset_pointer":"file-service://mock-file"}]}}]}`))}, nil
	case "/backend-api/files/download/mock-file":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"download_url":"https://unit.invalid/fixture"}`))}, nil
	case "/fixture":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(pngBytes)))}, nil
	default:
		return nil, fmt.Errorf("unexpected endpoint %s", req.URL.Path)
	}
}

func (*phase2WebStub) CloseIdleConnections() {}

func setupPhase2AI(t *testing.T, pollTimeout int, modes map[string]string, slowDelay time.Duration) (*AccountService, *AIService, *phase2WebStub, map[string]string) {
	t.Helper()
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "phase2.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	cfg := &config.Config{
		DefaultModel:   "gpt-6-2",
		ImageModelName: "gpt-image-2.6",
		Image: config.ImageSettings{
			AccountConcurrency:     3,
			AccountRetries:         0,
			PollTimeoutSeconds:     pollTimeout,
			PollIntervalSeconds:    0.02,
			PollInitialWaitSeconds: 0.01,
		},
	}
	proxy := NewProxyService(cfg)
	stub := &phase2WebStub{behaviorByTok: map[string]string{}, slowDelay: slowDelay}
	proxy.tlsClient["|300"] = stub
	accounts := NewAccountService(repo, proxy)

	emails := make([]string, 0, len(modes))
	for em := range modes {
		emails = append(emails, em)
	}
	for i := 0; i < len(emails); i++ {
		for j := i + 1; j < len(emails); j++ {
			if emails[j] < emails[i] {
				emails[i], emails[j] = emails[j], emails[i]
			}
		}
	}
	tokByEmail := map[string]string{}
	nowStr := time.Now().UTC().Format(time.RFC3339)
	for _, em := range emails {
		tok := makeJWT(em, "plus", "client-web", time.Now().Add(48*time.Hour))
		tokByEmail[em] = tok
		stub.behaviorByTok[tok] = modes[em]
		emailCopy := em
		if _, _, err := repo.SaveAccounts(context.Background(), []repository.Account{{
			AccessToken: tok, Email: &emailCopy, Type: "plus", Status: "正常", CreatedAt: nowStr,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	images := NewImageService(repo, cfg)
	images.root = t.TempDir()
	ai := NewAIService(accounts, nil, images, NewLogService(repo), proxy, cfg)
	return accounts, ai, stub, tokByEmail
}

func TestWebPlainTextNoImageEarlyStopReturns422Fast(t *testing.T) {
	oldWindow := noImageTextStableWindow
	noImageTextStableWindow = 10 * time.Millisecond
	t.Cleanup(func() { noImageTextStableWindow = oldWindow })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	accounts, ai, stub, toks := setupPhase2AI(t, 10, map[string]string{
		"1-text@test": "plain_text",
	}, 0)
	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "请转成英文并润色", time.Now())
	start := time.Now()
	_, err := ai.Images(ctx, ImageRequest{Count: 1, Model: "gpt-image-2.6", Prompt: "请转成英文并润色"}, call)
	elapsed := time.Since(start)
	var ie *ImageError
	if !errors.As(err, &ie) || ie.Status != 422 || ie.Code != "no_image_text" {
		t.Fatalf("expected 422 no_image_text, got %v", err)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("plain-text early stop took %v, expected < 2s instead of 10s poll", elapsed)
	}
	if stub.pollCountByCID["cid-plain_text"] != 3 {
		t.Fatalf("expected 3 consecutive polls before early stop, got %d", stub.pollCountByCID["cid-plain_text"])
	}
	acct, err := accounts.Account(ctx, toks["1-text@test"])
	if err != nil {
		t.Fatal(err)
	}
	if acct.Fail != 0 || acct.ImageCooldownUntil != 0 {
		t.Fatalf("healthy account must not be penalized for plain-text reply: fail=%d cooldown=%d", acct.Fail, acct.ImageCooldownUntil)
	}
}

func TestWebProgressTextDoesNotFalseTriggerEarlyStop(t *testing.T) {
	oldWindow := noImageTextStableWindow
	noImageTextStableWindow = 0
	t.Cleanup(func() { noImageTextStableWindow = oldWindow })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, ai, stub, _ := setupPhase2AI(t, 5, map[string]string{
		"1-prog@test": "progress_then_img",
	}, 0)
	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/generations", "gpt-image-2.6", "gen", "draw", time.Now())
	res, err := ai.Images(ctx, ImageRequest{Count: 1, Model: "gpt-image-2.6", Prompt: "draw"}, call)
	if err != nil || len(res) != 1 {
		t.Fatalf("progress text across 3 polls before image on 4th poll must succeed, got res=%d err=%v", len(res), err)
	}
	if stub.pollCountByCID["cid-progress_then_img"] != 4 {
		t.Fatalf("expected 4 polls before image appeared, got %d", stub.pollCountByCID["cid-progress_then_img"])
	}
}

func TestLockBatchLeaseHonorsContextCancelAndCleansUpRefs(t *testing.T) {
	ai := &AIService{}
	unlock1, err := ai.lockBatchLease(context.Background(), "u1:b_123")
	if err != nil {
		t.Fatalf("first lock failed: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = ai.lockBatchLease(waitCtx, "u1:b_123")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded while waiting on held batch lock, got %v", err)
	}
	if time.Since(start) >= time.Second {
		t.Fatalf("batch lock did not abort promptly on context cancel")
	}
	unlock1()
	ai.batchLeaseMu.Lock()
	remaining := len(ai.batchLocks)
	ai.batchLeaseMu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 leaked batchLocks entries after release, got %d", remaining)
	}
}

func TestImagesBatchPartialSuccessPreservesSucceededOnOutputPolicyRefusal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, ai, _, _ := setupPhase2AI(t, 5, map[string]string{
		"1-refused@test": "output_policy",
		"2-ok@test":      "ok_slow",
	}, 150*time.Millisecond)
	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
	res, err := ai.Images(ctx, ImageRequest{Count: 2, Model: "gpt-image-2.6", Prompt: "draw"}, call)
	if err != nil {
		t.Fatalf("expected partial success instead of failing whole batch, got err=%v", err)
	}
	if len(res) != 1 || res[0].URL == "" {
		t.Fatalf("expected 1 preserved image, got %#v", res)
	}
}

func TestImagesBatchPartialSuccessPreservesSucceededOnSiblingPollTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, ai, _, _ := setupPhase2AI(t, 1, map[string]string{
		"1-hang@test": "hang_poll",
		"2-ok@test":   "ok",
	}, 0)
	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
	res, err := ai.Images(ctx, ImageRequest{Count: 2, Model: "gpt-image-2.6", Prompt: "draw"}, call)
	if err != nil {
		t.Fatalf("expected partial success when 1 sibling times out, got err=%v", err)
	}
	if len(res) != 1 || res[0].URL == "" {
		t.Fatalf("expected 1 preserved image, got %#v", res)
	}
}

func TestImagesBatchSpreadsAccountsAcrossPositionsAndSharedBatchID(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, ai, stub, _ := setupPhase2AI(t, 2, map[string]string{
		"1-a@test": "ok",
		"2-b@test": "ok",
		"3-c@test": "ok",
		"4-d@test": "ok",
	}, 0)
	ident := Identity{ID: "u1", Routes: []string{"web"}}
	var wg sync.WaitGroup
	for chunk := 0; chunk < 2; chunk++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
			res, err := ai.Images(ctx, ImageRequest{Count: 2, Model: "gpt-image-2.6", Prompt: "draw", BatchID: "b_420351"}, call)
			if err != nil || len(res) != 2 {
				t.Errorf("chunk failed: res=%d err=%v", len(res), err)
			}
		}()
	}
	wg.Wait()

	stub.mu.Lock()
	unique := map[string]bool{}
	for _, tok := range stub.usedAccounts {
		unique[tok] = true
	}
	total := len(stub.usedAccounts)
	stub.mu.Unlock()
	if total != 4 {
		t.Fatalf("expected 4 upstream conversations, got %d", total)
	}
	if len(unique) < 4 {
		t.Fatalf("expected 4 distinct accounts for 2+2 batch chunks, got %d unique accounts", len(unique))
	}
}

func TestExpandedPolicyRefusalClassification(t *testing.T) {
	cases := []struct {
		text       string
		wantKind   AssistantTextKind
		wantPrompt bool
	}{
		{"抱歉，我不能直接去除图片中的版权或来源水印。", AssistantTextContentPolicy, true},
		{"很抱歉，我无法为你生成这类图像。", AssistantTextContentPolicy, false},
		{"I'm sorry, but I can't generate that image.", AssistantTextContentPolicy, false},
		{"非常抱歉，生成的图片可能违反了我们的内容政策。", AssistantTextContentPolicy, false},
		{"生成的图像可能违反我们的内容政策。", AssistantTextContentPolicy, false},
		{"非常抱歉，该提示可能违反了我们的内容政策。", AssistantTextContentPolicy, true},
		{"抱歉，我无法生成图片，因为你已达到图片生成上限。", AssistantTextImageQuota, false},
		{"I'm sorry, but I can't generate images right now due to a technical issue.", AssistantTextTechnicalError, false},
		{"I'm sorry, I can't access the uploaded file.", AssistantTextUnknown, false},
		{"抱歉，我暂时无法生成图片，请稍后重试。", AssistantTextUnknown, false},
		{"好的，正在为您绘制商品图，请稍候。", AssistantTextUnknown, false},
	}
	for _, tc := range cases {
		dec := ClassifyAssistantNoImageText(tc.text, time.Now().UTC())
		if dec.Kind != tc.wantKind {
			t.Fatalf("ClassifyAssistantNoImageText(%q) kind=%v want %v", tc.text, dec.Kind, tc.wantKind)
		}
		if dec.Kind == AssistantTextContentPolicy && IsPromptLevelPolicyRefusal(tc.text) != tc.wantPrompt {
			t.Fatalf("IsPromptLevelPolicyRefusal(%q) = %v want %v", tc.text, !tc.wantPrompt, tc.wantPrompt)
		}
	}
}

func TestImageBatchTimeoutRespectsExplicitAndDefaultCaps(t *testing.T) {
	prod := config.GenerationSettings{
		Image: config.ImageSettings{
			PollTimeoutSeconds:     230,
			PollInitialWaitSeconds: 5,
			BatchTimeoutSeconds:    285,
		},
	}
	if got := imageBatchTimeout(prod); got != 285*time.Second {
		t.Fatalf("prod imageBatchTimeout = %v, want 285s", got)
	}
	explicitShort := config.GenerationSettings{
		Image: config.ImageSettings{
			PollTimeoutSeconds:     10,
			PollInitialWaitSeconds: 5,
			BatchTimeoutSeconds:    20,
		},
	}
	if got := imageBatchTimeout(explicitShort); got != 20*time.Second {
		t.Fatalf("explicit short imageBatchTimeout = %v, want 20s", got)
	}
}

func TestTimeoutErrorsMapTo504InsteadOf502(t *testing.T) {
	convErr := newTimeoutAwareImageError(context.DeadlineExceeded, context.Background())
	if convErr.Status != 504 || convErr.Code != "conversation_timeout" {
		t.Fatalf("expected 504 conversation_timeout, got status=%d code=%q", convErr.Status, convErr.Code)
	}
	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	batchErr := newTimeoutAwareImageError(context.DeadlineExceeded, expiredCtx)
	if batchErr.Status != 504 || batchErr.Code != "batch_timeout" {
		t.Fatalf("expected 504 batch_timeout, got status=%d code=%q", batchErr.Status, batchErr.Code)
	}
	clientErr := newTimeoutAwareImageError(errors.New("net/http: request canceled (Client.Timeout exceeded while awaiting headers)"), context.Background())
	if clientErr.Status != 504 || clientErr.Code != "conversation_timeout" {
		t.Fatalf("expected Client.Timeout -> 504 conversation_timeout, got status=%d code=%q", clientErr.Status, clientErr.Code)
	}
	cancelErr := newTimeoutAwareImageError(context.Canceled, context.Background())
	if cancelErr.Status == 504 || isTimeoutLikeError(context.Canceled) {
		t.Fatalf("context.Canceled must NOT be classified as 504 timeout: status=%d code=%q", cancelErr.Status, cancelErr.Code)
	}
}

type sseTimeoutThenPollStub struct {
	tls_client.HttpClient
}

func (s *sseTimeoutThenPollStub) Do(req *http.Request) (*http.Response, error) {
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	switch req.URL.Path {
	case "/":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("<html></html>"))}, nil
	case "/backend-api/sentinel/chat-requirements/prepare", "/backend-api/f/conversation/prepare":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	case "/backend-api/sentinel/chat-requirements/finalize":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"token":"test-only"}`))}, nil
	case "/backend-api/f/conversation":
		pr, pw := io.Pipe()
		go func() {
			_, _ = pw.Write([]byte("data: {\"conversation_id\":\"cid-sse-timeout\"}\n\n"))
			_ = pw.CloseWithError(context.DeadlineExceeded)
		}()
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: pr}, nil
	case "/backend-api/conversations/cid-sse-timeout":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"messages":[{"author":{"role":"tool","name":"image_gen"},"content":{"parts":[{"content_type":"image_asset_pointer","metadata":{"generation":true},"asset_pointer":"file-service://mock-file"}]}}]}`))}, nil
	case "/backend-api/files/download/mock-file":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"download_url":"https://unit.invalid/fixture"}`))}, nil
	case "/fixture":
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(pngBytes)))}, nil
	default:
		return nil, fmt.Errorf("unexpected endpoint %s", req.URL.Path)
	}
}

func (*sseTimeoutThenPollStub) CloseIdleConnections() {}

func TestStartConversationTimeoutWithIDRecoversViaPolling(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "sse_recover.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	cfg := &config.Config{
		DefaultModel:   "gpt-6-2",
		ImageModelName: "gpt-image-2.6",
		Image: config.ImageSettings{
			AccountConcurrency:     3,
			AccountRetries:         0,
			PollTimeoutSeconds:     5,
			PollIntervalSeconds:    0.02,
			PollInitialWaitSeconds: 0.01,
		},
	}
	proxy := NewProxyService(cfg)
	proxy.tlsClient["|300"] = &sseTimeoutThenPollStub{}
	accounts := NewAccountService(repo, proxy)
	email := "1-recover@test"
	tok := makeJWT(email, "plus", "client-web", time.Now().Add(48*time.Hour))
	if _, _, err := repo.SaveAccounts(ctx, []repository.Account{{
		AccessToken: tok, Email: &email, Type: "plus", Status: "正常", CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}}); err != nil {
		t.Fatal(err)
	}
	images := NewImageService(repo, cfg)
	images.root = t.TempDir()
	ai := NewAIService(accounts, nil, images, NewLogService(repo), proxy, cfg)

	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "draw", time.Now())
	res, err := ai.Images(ctx, ImageRequest{Count: 1, Model: "gpt-image-2.6", Prompt: "draw"}, call)
	if err != nil || len(res) != 1 || res[0].URL == "" {
		t.Fatalf("expected SSE timeout with conversationID to recover via polling, got res=%d err=%v", len(res), err)
	}
}

