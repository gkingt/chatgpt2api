package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/protocol"
	"github.com/basketikun/chatgpt2api/internal/repository"
	chatgpt "github.com/basketikun/chatgpt2api/internal/upstream"
	"github.com/disintegration/imaging"
)

type sharedProtocolCall struct {
	mu      sync.Mutex
	waiters int
	cancel  context.CancelFunc
	done    chan struct{}
	val     any
	err     error
}

type AIService struct {
	accounts   *AccountService
	catalog    *CatalogService
	images     *ImageService
	logs       *LogService
	proxy      *ProxyService
	config     *config.Config
	cacheMu    sync.Mutex
	cache      map[string]cachedProtocol
	inflightMu sync.Mutex
	inflight   map[string]*sharedProtocolCall
	baseCtx      context.Context
	baseCancel   context.CancelFunc
	inflightWg   sync.WaitGroup
	batchLeaseMu sync.Mutex
	batchLocks   map[string]*batchLeaseEntry
}
type batchLeaseEntry struct {
	sem  chan struct{}
	refs int
}

var noImageTextStableWindow = 10 * time.Second
type cachedProtocol struct {
	Value     json.RawMessage
	ExpiresAt time.Time
}

type ImageRequest struct {
	Prompt         string
	Model          string
	Count          int
	Size           string
	Quality        string
	ResponseFormat string
	BaseURL        string
	BatchID        string
	Stream         bool
	HistoryID      *int64
	TurnID         *int64
	Images         [][]byte
	ImageNames     []string
	ImageMIMEs     []string
	Masks          [][]byte
	MaskNames      []string
	MaskMIMEs      []string
}
type ImageResult struct {
	B64           string
	URL           string
	RevisedPrompt string
	Width         int
	Height        int
}
type ImageError struct {
	Err               error
	Status            int
	Type              string
	Code              string
	Param             any
	ConversationID    string
	AccountEmail      string
	RetryAfter        int
	invalidEliminated bool
}

func (e *ImageError) Error() string { return e.Err.Error() }

func (e *ImageError) Unwrap() error { return e.Err }

func NewAIService(accounts *AccountService, catalog *CatalogService, images *ImageService, logs *LogService, proxy *ProxyService, config *config.Config) *AIService {
	baseCtx, baseCancel := context.WithCancel(context.Background())
	return &AIService{
		accounts:   accounts,
		catalog:    catalog,
		images:     images,
		logs:       logs,
		proxy:      proxy,
		config:     config,
		cache:      map[string]cachedProtocol{},
		inflight:   map[string]*sharedProtocolCall{},
		baseCtx:    baseCtx,
		baseCancel: baseCancel,
	}
}

// Close 取消并等待所有仍在进行的共享协议计算收敛，配合优雅停机释放上游连接。
func (s *AIService) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if s.baseCancel != nil {
		s.baseCancel()
	}
	done := make(chan struct{})
	go func() {
		s.inflightWg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *AIService) Text(ctx context.Context, modelName string, messages []map[string]any, effort string, search bool, delta func(string) error, callLog *CallLog) (string, error) {
	if modelName == "" {
		modelName = s.config.DefaultModel
	}
	callLog.Update(map[string]any{"model": modelName})
	backendModel := modelName
	if search {
		backendModel = s.config.DefaultModel
	}
	output := strings.Builder{}
	var err error
	accountTypes := map[string]bool(nil)
	if backendModel != "auto" {
		accountTypes, err = s.catalog.AccountTypesForModel(ctx, backendModel)
		if err != nil {
			callLog.Save("调用失败", "failed", map[string]any{"error": err.Error()})
			return "", err
		}
	}
	if plans := callLog.identity.Plans; len(plans) > 0 {
		allowed := map[string]bool{}
		for _, plan := range plans {
			allowed[plan] = accountTypes == nil || accountTypes[plan]
		}
		accountTypes = allowed
	}
	attempted, conversationID, email := map[string]bool{}, "", ""
	for {
		token, tokenErr := s.accounts.TextTokenForModel(ctx, attempted, accountTypes, backendModel)
		if tokenErr != nil {
			err = tokenErr
			break
		}
		attempted[token] = true
		account, accountErr := s.accounts.Account(ctx, token)
		if accountErr != nil {
			err = accountErr
			break
		}
		email = ""
		if account.Email != nil {
			email = *account.Email
		}
		callLog.Update(map[string]any{"account_email": email})
		callLog.Add("已选择上游账号", map[string]any{"account_email": email})
		client := chatgpt.NewOpenAIBackendAPI(token, account.Proxy, s.proxy, s.config).WithAccountID(account.AccountID)
		emitted := false
		callLog.Add("开始准备上游请求", map[string]any{"model": backendModel, "thinking_effort": effort, "search": search})
		raw, clean := "", ""
		conversationID, err = client.StartConversation(ctx, messages, backendModel, effort, nil, search, func(value string) error {
			emitted = true
			if search {
				raw += value
				next := protocol.CleanSearchText(raw)
				if !strings.HasPrefix(next, clean) {
					return nil
				}
				value = strings.TrimPrefix(next, clean)
				clean = next
				if value == "" {
					return nil
				}
			}
			output.WriteString(value)
			if delta != nil {
				return delta(value)
			}
			return nil
		})
		if err == nil {
			s.accounts.MarkTextUsed(ctx, token)
			if s.config.Account.RemoveConversation && conversationID != "" {
				client.DeleteConversation(context.Background(), conversationID)
			}
			client.Close()
			break
		}
		client.Close()
		s.accounts.RecordTextError(ctx, token, err)
		callLog.Add("上游调用失败", map[string]any{"error": err.Error(), "response_started": emitted})
		if emitted || !invalidTokenError(err) {
			break
		}
		refreshed, refreshErr := s.accounts.RefreshToken(ctx, token, true)
		if refreshErr == nil && refreshed != "" && refreshed != token && !attempted[refreshed] {
			continue
		}
		s.accounts.RemoveInvalid(ctx, token)
	}
	if err == nil {
		callLog.Update(map[string]any{"conversation_id": conversationID})
		callLog.Add("上游 SSE 已完成", map[string]any{"conversation_id": conversationID, "output_chars": output.Len()})
	}
	if err != nil {
		callLog.Save("调用失败", "failed", map[string]any{"error": err.Error(), "account_email": email, "conversation_id": conversationID})
	} else {
		callLog.Save("调用完成", "success", map[string]any{"account_email": email, "conversation_id": conversationID})
	}
	return output.String(), err
}

func (s *AIService) PrepareMessages(messages []map[string]any) []map[string]any {
	if s.config.SystemPrompt != "" {
		messages = append([]map[string]any{{"role": "system", "content": s.config.SystemPrompt}}, messages...)
	}
	if !s.config.Cache.NormalizeMessages {
		return messages
	}
	result := make([]map[string]any, 0, len(messages))
	previous := ""
	for _, message := range messages {
		if s.config.Cache.DropAssistantHistory && message["role"] == "assistant" {
			continue
		}
		data, _ := json.Marshal(message)
		signature := string(data)
		if s.config.Cache.DropAdjacentDuplicates && signature == previous {
			continue
		}
		result = append(result, message)
		previous = signature
	}
	return result
}

// ProtocolCacheKey 按接口协议分区缓存：/v1/chat/completions 与 /v1/responses
// 归一化后的 messages 可能完全相同，key 里必须带协议，否则会互相命中对方的响应格式。
func (s *AIService) ProtocolCacheKey(protocol string, body map[string]any, messages []map[string]any, stream bool) string {
	keys := []string{"frequency_penalty", "max_completion_tokens", "max_tokens", "metadata", "model", "presence_penalty", "reasoning_effort", "response_format", "seed", "stop", "stream_options", "temperature", "thinking_effort", "tool_choice", "tools", "top_p", "user", "reasoning"}
	payload := map[string]any{"protocol": protocol, "messages": messages, "stream": stream}
	for _, key := range keys {
		if value, ok := body[key]; ok {
			payload[key] = value
		}
	}
	data, _ := json.Marshal(payload)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (s *AIService) CachedProtocol(key string, stream bool, target any) bool {
	cacheCfg := s.config.CacheSnapshot()
	if !cacheCfg.Enabled || cacheCfg.TTLSeconds <= 0 || stream && !cacheCfg.StreamCache {
		return false
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	item, ok := s.cache[key]
	if !ok || time.Now().After(item.ExpiresAt) {
		delete(s.cache, key)
		return false
	}
	return json.Unmarshal(item.Value, target) == nil
}

// DoProtocol 对相同缓存键的非流式协议计算做引用计数 singleflight 合并：
// - 缓存关闭时直接使用调用方原始 ctx 同步执行，保持精确取消传播；
// - 缓存开启时仅在所有等待者全部退出后才取消共享上游计算，避免单个 leader 断连误杀 follower，同时杜绝无人等待的 5 分钟僵尸计算；
// - 返回值 joined=true 仅对复用已有在途计算的 follower 置位。
func (s *AIService) DoProtocol(ctx context.Context, key string, fn func(context.Context) (any, error)) (any, bool, error) {
	cacheCfg := s.config.CacheSnapshot()
	if !cacheCfg.Enabled || cacheCfg.TTLSeconds <= 0 || key == "" {
		val, err := fn(ctx)
		return val, false, err
	}

	s.inflightMu.Lock()
	if s.inflight == nil {
		s.inflight = map[string]*sharedProtocolCall{}
	}
	call, exists := s.inflight[key]
	joined := false
	if exists {
		call.mu.Lock()
		call.waiters++
		call.mu.Unlock()
		joined = true
		s.inflightMu.Unlock()
	} else {
		parentCtx := s.baseCtx
		if parentCtx == nil {
			parentCtx = context.Background()
		}
		callCtx, cancel := context.WithTimeout(parentCtx, 5*time.Minute)
		call = &sharedProtocolCall{
			waiters: 1,
			cancel:  cancel,
			done:    make(chan struct{}),
		}
		s.inflight[key] = call
		s.inflightWg.Add(1)
		s.inflightMu.Unlock()

		go func() {
			defer s.inflightWg.Done()
			defer cancel()
			val, err := fn(callCtx)
			s.inflightMu.Lock()
			if s.inflight[key] == call {
				delete(s.inflight, key)
			}
			s.inflightMu.Unlock()
			call.val, call.err = val, err
			close(call.done)
		}()
	}

	select {
	case <-call.done:
		return call.val, joined, call.err
	case <-ctx.Done():
		call.mu.Lock()
		call.waiters--
		shouldCancel := call.waiters == 0
		call.mu.Unlock()
		if shouldCancel {
			s.inflightMu.Lock()
			if s.inflight[key] == call {
				delete(s.inflight, key)
			}
			s.inflightMu.Unlock()
			call.cancel()
		}
		return nil, false, ctx.Err()
	}
}

func (s *AIService) StoreProtocol(key string, stream bool, value any) {
	cacheCfg := s.config.CacheSnapshot()
	if !cacheCfg.Enabled || cacheCfg.TTLSeconds <= 0 || stream && !cacheCfg.StreamCache {
		return
	}
	data, err := json.Marshal(value)
	if err != nil {
		return
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	now := time.Now()
	for current, item := range s.cache {
		if now.After(item.ExpiresAt) {
			delete(s.cache, current)
		}
	}
	for len(s.cache) >= max(1, cacheCfg.MaxEntries) {
		oldest := ""
		for current, item := range s.cache {
			if oldest == "" || item.ExpiresAt.Before(s.cache[oldest].ExpiresAt) {
				oldest = current
			}
		}
		delete(s.cache, oldest)
	}
	s.cache[key] = cachedProtocol{Value: data, ExpiresAt: now.Add(time.Duration(cacheCfg.TTLSeconds) * time.Second)}
}

// generateImage 选一个账号生成一张图；accountSwitched 表示因账号限流/上传429/401需切换其他账号，retryable 表示换号重试可能成功。
func (s *AIService) generateImage(ctx context.Context, request ImageRequest, callLog *CallLog, index int, excludedIDs []int64) (ImageResult, int64, bool, bool, error) {
	return s.generateImageWithSettings(ctx, request, callLog, index, excludedIDs, s.config.GenerationSnapshot())
}

func (s *AIService) lockBatchLease(ctx context.Context, batchKey string) (func(), error) {
	if batchKey == "" {
		return func() {}, nil
	}
	s.batchLeaseMu.Lock()
	if s.batchLocks == nil {
		s.batchLocks = map[string]*batchLeaseEntry{}
	}
	entry, ok := s.batchLocks[batchKey]
	if !ok {
		entry = &batchLeaseEntry{sem: make(chan struct{}, 1)}
		s.batchLocks[batchKey] = entry
	}
	entry.refs++
	s.batchLeaseMu.Unlock()

	releaseRef := func() {
		s.batchLeaseMu.Lock()
		entry.refs--
		if entry.refs == 0 && s.batchLocks[batchKey] == entry {
			delete(s.batchLocks, batchKey)
		}
		s.batchLeaseMu.Unlock()
	}

	select {
	case entry.sem <- struct{}{}:
		if ctx.Err() != nil {
			<-entry.sem
			releaseRef()
			return nil, ctx.Err()
		}
		var once sync.Once
		return func() {
			once.Do(func() {
				<-entry.sem
				releaseRef()
			})
		}, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

func (s *AIService) generateImageWithSettings(ctx context.Context, request ImageRequest, callLog *CallLog, index int, excludedIDs []int64, settings config.GenerationSettings) (ImageResult, int64, bool, bool, error) {
	needUpload := len(request.Images) > 0
	batchKey := ""
	if request.BatchID != "" {
		batchKey = callLog.identity.ID + ":" + request.BatchID
	}
	unlockBatch, lockErr := s.lockBatchLease(ctx, batchKey)
	if lockErr != nil {
		return ImageResult{}, 0, false, false, newImageError(lockErr)
	}
	lease, err := s.accounts.AcquireImageLease(ctx, callLog.identity.Routes, callLog.identity.Plans, needUpload, excludedIDs)
	unlockBatch()
	if err != nil {
		imageErr := newImageError(err)
		if imageErr.Code == "no_authorized_image_account" {
			callLog.Add("无符合该密钥授权套餐/线路的可用账号", map[string]any{
				"position": index,
				"plans":    callLog.identity.Plans,
				"routes":   callLog.identity.Routes,
				"error":    imageErr.Error(),
			})
		}
		return ImageResult{}, 0, false, false, imageErr
	}
	outcome := repository.ImageOutcome{Kind: repository.ImageOutcomeFail}
	defer func() {
		if outcome.Kind == repository.ImageOutcomeFail && ctx.Err() != nil {
			outcome = repository.ImageOutcome{Kind: repository.ImageOutcomeReleaseOnly}
		}
		outcome.Now = time.Now().UTC()
		s.accounts.FinishImageLease(context.Background(), lease, outcome)
	}()

	codex := lease.IsCodex && slices.Contains(callLog.identity.Routes, "codex")
	email := lease.Email
	activeToken := lease.AccessToken
	callLog.Update(map[string]any{"account_email": email})
	callLog.Add("已选择上游账号", map[string]any{"account_email": email, "position": index})

	var data []byte
	conversationID := ""

	if codex {
		encoded := make([]string, 0, len(request.Images))
		for _, image := range request.Images {
			encoded = append(encoded, base64.StdEncoding.EncodeToString(image))
		}
		callLog.Add("请求 Codex 图片生成", map[string]any{"position": index})
		data, err = chatgpt.NewCodexAPI(activeToken, chatgpt.CodexBaseURL, lease.Proxy, s.proxy).WithAccountID(lease.AccountIDHeader).StartImageGen(ctx, request.Prompt, settings.Image.CodexModel, settings.Image.CodexImageModel, encoded, defaultString(request.Size, "2048x2048"), defaultString(request.Quality, "auto"))
		if err != nil && invalidTokenError(err) {
			refreshed, authFailed, refreshErr := s.accounts.RefreshTokenAfter401(ctx, lease)
			if refreshErr == nil && refreshed != "" && refreshed != activeToken {
				activeToken = refreshed
				lease.AccessToken = activeToken
				data, err = chatgpt.NewCodexAPI(activeToken, chatgpt.CodexBaseURL, lease.Proxy, s.proxy).WithAccountID(lease.AccountIDHeader).StartImageGen(ctx, request.Prompt, settings.Image.CodexModel, settings.Image.CodexImageModel, encoded, defaultString(request.Size, "2048x2048"), defaultString(request.Quality, "auto"))
			} else if authFailed {
				eliminated := s.accounts.MarkInvalidIfTokenMatches(ctx, lease.AccountID, activeToken, err.Error())
				if eliminated {
					s.accounts.TriggerHealthProbe()
				}
				imageErr := newImageError(err)
				imageErr.AccountEmail = email
				imageErr.invalidEliminated = eliminated
				return ImageResult{}, lease.AccountID, true, true, imageErr
			} else {
				// 刷新遇瞬时网络/代理错误或未确认令牌失效，绝不标异常或删号，保留可换号重试。
				imageErr := newImageError(err)
				imageErr.AccountEmail = email
				return ImageResult{}, lease.AccountID, false, true, imageErr
			}
		}
		if err != nil {
			if invalidTokenError(err) {
				eliminated := s.accounts.MarkInvalidIfTokenMatches(ctx, lease.AccountID, activeToken, err.Error())
				if eliminated {
					s.accounts.TriggerHealthProbe()
				}
				imageErr := newImageError(err)
				imageErr.AccountEmail = email
				imageErr.invalidEliminated = eliminated
				return ImageResult{}, lease.AccountID, true, true, imageErr
			}
			if decision := ClassifyUpstreamLimitError(err, time.Now().UTC()); decision.Matched {
				if decision.OutcomeKind != 0 {
					outcome = repository.ImageOutcome{
						Kind:            decision.OutcomeKind,
						CooldownUntil:   decision.CooldownUntil,
						DefaultBackoffs: decision.DefaultBackoffs,
						Reason:          decision.Reason,
					}
				}
				imageErr := &ImageError{
					Err:          err,
					Status:       decision.HTTPStatus,
					Type:         decision.ErrorType,
					Code:         decision.ErrorCode,
					AccountEmail: email,
					RetryAfter:   decision.RetryAfterSecs,
				}
				return ImageResult{}, lease.AccountID, decision.OutcomeKind != 0, decision.Retryable, imageErr
			}
			imageErr := newImageError(err)
			imageErr.AccountEmail = email
			// Codex 仅对明确的 HTTP 建连前/非2xx 错误换号重试，避免流中途断开导致重复生图。
			var httpErr *chatgpt.UpstreamHTTPError
			codexRetryable := errors.As(err, &httpErr) && imageRetryable(imageErr)
			return ImageResult{}, lease.AccountID, false, codexRetryable, imageErr
		}
		callLog.Add("Codex 图片生成完成", map[string]any{"position": index})
	} else {
		buildMessage := func() map[string]any {
			content := []any{map[string]any{"type": "text", "text": imagePrompt(request.Prompt, request.Size, request.Quality)}}
			for imageIndex, image := range request.Images {
				content = append(content, map[string]any{"type": "image", "data": image, "name": imageValue(request.ImageNames, imageIndex, "image.png"), "mime": imageValue(request.ImageMIMEs, imageIndex, "image/png")})
			}
			msg := map[string]any{"role": "user", "content": content}
			if settings := imageGenerationSettings(request.Size); settings != nil {
				msg["image_generation_settings"] = settings
			}
			return msg
		}
		newClient := func(token string) *chatgpt.OpenAIBackendAPI {
			return chatgpt.NewBackendWithSettings(token, lease.Proxy, s.proxy, settings).
				WithAccountID(lease.AccountIDHeader).
				WithImageRetries(func(message string) {
					callLog.Add(message, map[string]any{"position": index})
				})
		}
		client := newClient(activeToken)
		defer func() {
			if client != nil {
				client.Close()
			}
		}()
		callLog.Add("请求上游对话", map[string]any{"position": index, "model": settings.DefaultModel})
		policyText := strings.Builder{}
		onConvCreated := func(cid string) error {
			if cid != "" {
				callLog.Update(map[string]any{"conversation_id": cid})
				callLog.Add("已建立上游会话", map[string]any{"position": index, "conversation_id": cid})
			}
			return nil
		}
		conversationID, err = client.StartConversation(ctx, []map[string]any{buildMessage()}, settings.DefaultModel, "", []string{"picture_v2"}, false, func(value string) error {
			policyText.WriteString(value)
			return nil
		}, onConvCreated)
		if err != nil && conversationID == "" && invalidTokenError(err) {
			refreshed, authFailed, refreshErr := s.accounts.RefreshTokenAfter401(ctx, lease)
			if refreshErr == nil && refreshed != "" && refreshed != activeToken {
				activeToken = refreshed
				lease.AccessToken = activeToken
				client.Close()
				client = newClient(activeToken)
				policyText.Reset()
				conversationID, err = client.StartConversation(ctx, []map[string]any{buildMessage()}, settings.DefaultModel, "", []string{"picture_v2"}, false, func(value string) error {
					policyText.WriteString(value)
					return nil
				}, onConvCreated)
			} else if authFailed {
				eliminated := s.accounts.MarkInvalidIfTokenMatches(ctx, lease.AccountID, activeToken, err.Error())
				if eliminated {
					s.accounts.TriggerHealthProbe()
				}
				imageErr := newImageError(err)
				imageErr.AccountEmail = email
				imageErr.invalidEliminated = eliminated
				return ImageResult{}, lease.AccountID, true, true, imageErr
			} else {
				// 刷新遇瞬时网络/代理错误或未确认令牌失效，绝不标异常或删号，保留可换号重试。
				imageErr := newImageError(err)
				imageErr.AccountEmail = email
				return ImageResult{}, lease.AccountID, false, conversationID == "", imageErr
			}
		}
		// 若 SSE 读流超时前已经拿到 conversationID 且父级预算仍充足，直接转入同会话轮询恢复，避免丢弃已启动的生图任务。
		recoveredFromSSETimeout := false
		if err != nil && conversationID != "" && ctx.Err() == nil && isTimeoutLikeError(err) {
			canRecoverPoll := true
			if parentDeadline, hasDeadline := ctx.Deadline(); hasDeadline && time.Until(parentDeadline) <= 20*time.Second {
				canRecoverPoll = false
			}
			if canRecoverPoll {
				recoveredFromSSETimeout = true
				callLog.Add("上游流式对话超时，转为轮询同一会话恢复", map[string]any{"position": index, "conversation_id": conversationID, "error": err.Error()})
				err = nil
			}
		}
		if err != nil {
			if invalidTokenError(err) {
				eliminated := s.accounts.MarkInvalidIfTokenMatches(ctx, lease.AccountID, activeToken, err.Error())
				if eliminated {
					s.accounts.TriggerHealthProbe()
				}
				imageErr := newImageError(err)
				imageErr.ConversationID, imageErr.AccountEmail = conversationID, email
				imageErr.invalidEliminated = eliminated
				return ImageResult{}, lease.AccountID, true, true, imageErr
			}
			if decision := ClassifyUpstreamLimitError(err, time.Now().UTC()); decision.Matched {
				if decision.OutcomeKind != 0 {
					outcome = repository.ImageOutcome{
						Kind:            decision.OutcomeKind,
						CooldownUntil:   decision.CooldownUntil,
						DefaultBackoffs: decision.DefaultBackoffs,
						Reason:          decision.Reason,
					}
				}
				imageErr := &ImageError{
					Err:          err,
					Status:       decision.HTTPStatus,
					Type:         decision.ErrorType,
					Code:         decision.ErrorCode,
					AccountEmail: email,
					RetryAfter:   decision.RetryAfterSecs,
				}
				return ImageResult{}, lease.AccountID, decision.OutcomeKind != 0, decision.Retryable, imageErr
			}
			imageErr := newTimeoutAwareImageError(err, ctx)
			imageErr.ConversationID, imageErr.AccountEmail = conversationID, email
			return ImageResult{}, lease.AccountID, false, conversationID == "" && imageRetryable(imageErr), imageErr
		}

		postConvRefreshUsed := false
		recoverPostConv401 := func(opCtx context.Context, stage string, retryFn func() error) (bool, bool, error) {
			if err == nil || !invalidTokenError(err) {
				return false, false, err
			}
			if !postConvRefreshUsed {
				postConvRefreshUsed = true
				leaseForRefresh := lease
				leaseForRefresh.AccessToken = activeToken
				refreshed, authFailed, refreshErr := s.accounts.RefreshTokenAfter401(opCtx, leaseForRefresh)
				if refreshErr == nil && refreshed != "" && refreshed != activeToken {
					activeToken = refreshed
					lease.AccessToken = activeToken
					client.Close()
					client = newClient(activeToken)
					callLog.Add(stage+"遇到令牌失效，已刷新令牌继续", map[string]any{"position": index, "conversation_id": conversationID})
					err = retryFn()
					if err == nil || !invalidTokenError(err) {
						return false, false, err
					}
				} else if !authFailed {
					if ctx.Err() != nil {
						err = ctx.Err()
						return false, false, err
					}
					if errors.Is(opCtx.Err(), context.DeadlineExceeded) {
						err = chatgpt.ErrImagePollTimeout
						return false, false, err
					}
					// 刷新遇瞬时网络/代理错误，绝不删号或标异常，保留换号重试机会。
					return false, true, err
				}
			}
			if s.accounts.MarkInvalidIfTokenMatches(ctx, lease.AccountID, activeToken, err.Error()) {
				s.accounts.TriggerHealthProbe()
			}
			return true, true, err
		}

		var ids []string
		if policyText.Len() > 0 {
			textDecision := ClassifyAssistantNoImageText(policyText.String(), time.Now().UTC())
			if textDecision.Kind != AssistantTextUnknown {
				// 明确识别到拒图/限流/故障文案后，先核实一次会话中确实没有图片，再做精准分类与冷却
				ids, err = client.ImageIDs(ctx, conversationID)
				if switched, retryable, recErr := recoverPostConv401(ctx, "核实会话图片", func() error {
					ids, err = client.ImageIDs(ctx, conversationID)
					return err
				}); recErr != nil && (switched || retryable) {
					imageErr := newImageError(recErr)
					imageErr.ConversationID, imageErr.AccountEmail = conversationID, email
					return ImageResult{}, lease.AccountID, switched, retryable, imageErr
				}
				if err == nil && len(ids) == 0 {
					switched, retryable, imageErr := applyAssistantNoImageDecision(policyText.String(), textDecision, conversationID, email, &outcome)
					return ImageResult{}, lease.AccountID, switched, retryable, imageErr
				}
			}
		}

		if err == nil {
			callLog.Update(map[string]any{"conversation_id": conversationID})
			callLog.Add("上游对话已结束", map[string]any{"conversation_id": conversationID, "position": index})
			if len(ids) == 0 {
				callLog.Add("开始轮询上游图片", map[string]any{"conversation_id": conversationID, "position": index})
				pollTimeout := time.Duration(settings.Image.PollTimeoutSeconds) * time.Second
				if pollTimeout <= 0 {
					pollTimeout = 230 * time.Second
				}
				initialWait := time.Duration(settings.Image.PollInitialWaitSeconds * float64(time.Second))
				if initialWait < 0 {
					initialWait = 0
				}
				pollDeadline := time.Now().Add(initialWait + pollTimeout)
				// 全链路预算收口：直接对齐 parentDeadline - downloadReserve，避免轮询侵占下载预留或突破上游 300s 读超时。
				budgetExhausted := false
				if parentDeadline, hasDeadline := ctx.Deadline(); hasDeadline {
					downloadReserve := 15 * time.Second
					if pollTimeout <= 30*time.Second {
						downloadReserve = 0
					}
					effectiveDeadline := parentDeadline.Add(-downloadReserve)
					remaining := time.Until(effectiveDeadline)
					if remaining <= 0 {
						budgetExhausted = true
					} else if effectiveDeadline.Before(pollDeadline) {
						pollDeadline = effectiveDeadline
						if initialWait >= remaining {
							initialWait = 0
							pollTimeout = remaining
						} else {
							pollTimeout = remaining - initialWait
						}
					}
				}
				var lastPollState chatgpt.PollConversationState
				var pollCount int
				earlyStopBlockedBy := ""
				stableTextPolls := 0
				if budgetExhausted {
					err = chatgpt.ErrImagePollTimeout
				} else {
					pollCtx, cancelPoll := context.WithDeadline(ctx, pollDeadline)
					earlyStopEnabled := settings.Image.EarlyStopNoImageText == nil || *settings.Image.EarlyStopNoImageText
					stableWindow := noImageTextStableWindow
					lastObservedText := ""
					lastObservedMsgCount := 0
					var firstObservedAt time.Time
					inspectAsync := func(state chatgpt.PollConversationState) error {
						if state.ToolInProgress {
							earlyStopBlockedBy = "tool_in_progress"
							stableTextPolls = 0
							lastObservedText = ""
							lastObservedMsgCount = 0
							return nil
						}
						if state.AssistantText == "" {
							earlyStopBlockedBy = "empty_text"
							stableTextPolls = 0
							lastObservedText = ""
							lastObservedMsgCount = 0
							return nil
						}
						decision := ClassifyAssistantNoImageText(state.AssistantText, time.Now().UTC())
						if decision.Kind != AssistantTextUnknown {
							return &pollAssistantStopError{text: state.AssistantText, decision: decision}
						}
						// 排除“正在为您绘制/请稍候”类进度提示，且要求会话存在明确的 finished 终态，防止误杀异步生图。
						if !earlyStopEnabled {
							earlyStopBlockedBy = "disabled"
							return nil
						}
						if len(state.ImageIDs) > 0 {
							return nil
						}
						if IsGeneratingProgressText(state.AssistantText) {
							earlyStopBlockedBy = "progress_text"
							stableTextPolls = 0
							lastObservedText = ""
							lastObservedMsgCount = 0
							return nil
						}
						if !strings.HasPrefix(state.LastStatus, "finished") {
							earlyStopBlockedBy = "non_finished_status"
							stableTextPolls = 0
							lastObservedText = ""
							lastObservedMsgCount = 0
							return nil
						}
						if state.AssistantText == lastObservedText && state.MessageCount == lastObservedMsgCount {
							stableTextPolls++
						} else {
							stableTextPolls = 1
							lastObservedText = state.AssistantText
							lastObservedMsgCount = state.MessageCount
							firstObservedAt = time.Now()
						}
						if stableTextPolls >= 3 && (stableWindow <= 0 || time.Since(firstObservedAt) >= stableWindow) {
							earlyStopBlockedBy = ""
							return &pollNoImageTextError{text: state.AssistantText}
						}
						earlyStopBlockedBy = "waiting_stability"
						return nil
					}
					ids, lastPollState, pollCount, err = client.PollImagesWithInspect(pollCtx, conversationID, initialWait, pollTimeout, inspectAsync)
					if switched, retryable, recErr := recoverPostConv401(pollCtx, "轮询上游图片", func() error {
						effectiveDeadline, ok := pollCtx.Deadline()
						if !ok {
							effectiveDeadline = pollDeadline
						}
						remainingBudget := time.Until(effectiveDeadline)
						if remainingBudget <= 0 {
							ids, err = nil, chatgpt.ErrImagePollTimeout
							return err
						}
						var retryState chatgpt.PollConversationState
						var retryCount int
						ids, retryState, retryCount, err = client.PollImagesWithInspect(pollCtx, conversationID, 0, remainingBudget, inspectAsync)
						pollCount += retryCount
						if retryState.MessageCount > 0 || retryState.LastRole != "" {
							lastPollState = retryState
						}
						return err
					}); recErr != nil && (switched || retryable) {
						cancelPoll()
						if pollCount > 0 {
							callLog.Add("轮询中断诊断摘要", map[string]any{
								"position":              index,
								"conversation_id":       conversationID,
								"poll_count":            pollCount,
								"message_count":         lastPollState.MessageCount,
								"last_role":             lastPollState.LastRole,
								"last_status":           lastPollState.LastStatus,
								"last_tool_name":        lastPollState.LastToolName,
								"last_recipient":        lastPollState.LastRecipient,
								"tool_in_progress":      lastPollState.ToolInProgress,
								"has_image_pointer":     lastPollState.HasImagePtr,
								"early_stop_blocked_by": earlyStopBlockedBy,
								"stable_polls":          stableTextPolls,
								"interrupt_error":       recErr.Error(),
							})
						}
						imageErr := newTimeoutAwareImageError(recErr, ctx)
						imageErr.ConversationID, imageErr.AccountEmail = conversationID, email
						return ImageResult{}, lease.AccountID, switched, retryable, imageErr
					}
					cancelPoll()
				}
				var stopErr *pollAssistantStopError
				if errors.As(err, &stopErr) {
					callLog.Add("轮询识别到上游异步终止文案", map[string]any{"position": index, "conversation_id": conversationID, "poll_count": pollCount})
					switched, retryable, imageErr := applyAssistantNoImageDecision(stopErr.text, stopErr.decision, conversationID, email, &outcome)
					return ImageResult{}, lease.AccountID, switched, retryable, imageErr
				}
				var noImageErr *pollNoImageTextError
				if errors.As(err, &noImageErr) {
					outcome = repository.ImageOutcome{Kind: repository.ImageOutcomeReleaseOnly}
					callLog.Add("轮询确认上游仅返回纯文本，提前结束轮询", map[string]any{"position": index, "conversation_id": conversationID, "poll_count": pollCount})
					imageErr := &ImageError{
						Err:            errors.New(noImageErr.text),
						Status:         http.StatusUnprocessableEntity,
						Type:           "invalid_request_error",
						Code:           "no_image_text",
						ConversationID: conversationID,
						AccountEmail:   email,
					}
					return ImageResult{}, lease.AccountID, false, false, imageErr
				}
				if errors.Is(err, chatgpt.ErrImagePollTimeout) {
					timeoutSource := "poll_budget"
					if errors.Is(ctx.Err(), context.DeadlineExceeded) {
						timeoutSource = "request_deadline"
					}
					callLog.Add("轮询超时诊断摘要", map[string]any{
						"position":              index,
						"conversation_id":       conversationID,
						"poll_count":            pollCount,
						"message_count":         lastPollState.MessageCount,
						"last_role":             lastPollState.LastRole,
						"last_status":           lastPollState.LastStatus,
						"last_tool_name":        lastPollState.LastToolName,
						"last_recipient":        lastPollState.LastRecipient,
						"tool_in_progress":      lastPollState.ToolInProgress,
						"has_image_pointer":     lastPollState.HasImagePtr,
						"early_stop_blocked_by": earlyStopBlockedBy,
						"stable_polls":          stableTextPolls,
						"timeout_source":        timeoutSource,
					})
				}
			}
			if err == nil {
				callLog.Add("已获取图片 ID，开始下载图片", map[string]any{"conversation_id": conversationID, "image_ids": ids, "position": index})
				data, err = client.Download(ctx, conversationID, ids[0])
				if switched, retryable, recErr := recoverPostConv401(ctx, "下载图片", func() error {
					data, err = client.Download(ctx, conversationID, ids[0])
					return err
				}); recErr != nil && (switched || retryable) {
					imageErr := newImageError(recErr)
					imageErr.ConversationID, imageErr.AccountEmail = conversationID, email
					return ImageResult{}, lease.AccountID, switched, retryable, imageErr
				}
				if err == nil {
					callLog.Add("图片下载成功", map[string]any{"position": index, "bytes": len(data)})
				}
			} else if !recoveredFromSSETimeout && policyText.Len() > 0 && errors.Is(err, chatgpt.ErrImagePollTimeout) && ctx.Err() == nil {
				// 仅在确认完整轮询超时且仍无图片（且非 SSE 超时恢复路径）时回退未知助手文案，避免覆盖真实 504 超时。
				imageErr := &ImageError{Err: errors.New(policyText.String()), Status: http.StatusBadGateway, Type: "server_error", Code: "upstream_error", ConversationID: conversationID, AccountEmail: email}
				return ImageResult{}, lease.AccountID, false, false, imageErr
			}
		}
	}

	if err != nil {
		imageErr := newImageError(err)
		imageErr.ConversationID, imageErr.AccountEmail = conversationID, email
		return ImageResult{}, lease.AccountID, false, conversationID == "" && imageRetryable(imageErr), imageErr
	}
	// 上游生成与下载均已成功，本地落盘或 WebDAV 故障不应记为上游账号失败。
	outcome = repository.ImageOutcome{Kind: repository.ImageOutcomeSuccess}
	stored, err := s.images.Save(ctx, data, request.BaseURL, request.Prompt)
	if err != nil {
		imageErr := newImageError(fmt.Errorf("保存图片: %w", err))
		imageErr.ConversationID, imageErr.AccountEmail = conversationID, email
		return ImageResult{}, lease.AccountID, false, false, imageErr
	}
	width, height, _ := imageDimensions(data)
	b64 := ""
	if !strings.EqualFold(strings.TrimSpace(request.ResponseFormat), "url") {
		b64 = base64.StdEncoding.EncodeToString(data)
	}
	result := ImageResult{B64: b64, URL: stored.URL, RevisedPrompt: request.Prompt, Width: width, Height: height}
	callLog.Add("图片已保存", map[string]any{"position": index, "url": stored.URL})
	return result, lease.AccountID, false, false, nil
}

const (
	maxPostConvRedraws     = 2
	maxPreConvInvalidSkips = 25
)

type pollAssistantStopError struct {
	text     string
	decision AssistantTextDecision
}

func (e *pollAssistantStopError) Error() string { return e.text }

type pollNoImageTextError struct {
	text string
}

func (e *pollNoImageTextError) Error() string { return e.text }

func applyAssistantNoImageDecision(text string, decision AssistantTextDecision, conversationID string, email string, outcome *repository.ImageOutcome) (bool, bool, *ImageError) {
	switch decision.Kind {
	case AssistantTextContentPolicy:
		return false, false, &ImageError{Err: errors.New(text), Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "content_policy_violation", ConversationID: conversationID, AccountEmail: email}
	case AssistantTextImageQuota:
		*outcome = repository.ImageOutcome{
			Kind:            repository.ImageOutcomeImageCooldown,
			CooldownUntil:   decision.CooldownUntil,
			DefaultBackoffs: decision.DefaultBackoffs,
			Reason:          decision.Reason,
		}
		return true, true, &ImageError{Err: errors.New(text), Status: http.StatusTooManyRequests, Type: "insufficient_quota", Code: "insufficient_quota", ConversationID: conversationID, AccountEmail: email, RetryAfter: decision.RetryAfterSecs}
	case AssistantTextImageRateLimit:
		*outcome = repository.ImageOutcome{
			Kind:            repository.ImageOutcomeImageCooldown,
			CooldownUntil:   decision.CooldownUntil,
			DefaultBackoffs: decision.DefaultBackoffs,
			Reason:          decision.Reason,
		}
		return true, true, &ImageError{Err: errors.New(text), Status: http.StatusTooManyRequests, Type: "rate_limit_error", Code: "rate_limit_exceeded", ConversationID: conversationID, AccountEmail: email, RetryAfter: decision.RetryAfterSecs}
	default:
		return false, true, &ImageError{Err: errors.New(text), Status: http.StatusBadGateway, Type: "server_error", Code: "upstream_error", ConversationID: conversationID, AccountEmail: email}
	}
}

func imageBatchTimeout(settings config.GenerationSettings) time.Duration {
	if settings.Image.BatchTimeoutSeconds > 0 {
		return min(time.Duration(settings.Image.BatchTimeoutSeconds)*time.Second, 10*time.Minute)
	}
	pollTimeout := time.Duration(settings.Image.PollTimeoutSeconds) * time.Second
	if pollTimeout <= 0 {
		pollTimeout = 230 * time.Second
	}
	initialWait := time.Duration(settings.Image.PollInitialWaitSeconds * float64(time.Second))
	if initialWait < 0 {
		initialWait = 0
	}
	single := initialWait + pollTimeout + 60*time.Second
	if pollTimeout <= 30*time.Second {
		return max(single*2, 15*time.Second)
	}
	return 285 * time.Second
}

func shouldCancelBatchOnError(err error) bool {
	var ie *ImageError
	if !errors.As(err, &ie) {
		return false
	}
	if ie.Code == "content_policy_violation" {
		return IsPromptLevelPolicyRefusal(ie.Error())
	}
	return ie.Code == "upstream_prepare_rejected" || ie.Code == "no_authorized_image_account"
}

func (s *AIService) Images(ctx context.Context, request ImageRequest, callLog *CallLog) ([]ImageResult, error) {
	settings := s.config.GenerationSnapshot()
	if request.Model == "" || request.Model == "auto" {
		request.Model = settings.ImageModelName
	}
	if request.Model != settings.ImageModelName {
		err := newImageError(fmt.Errorf("unsupported image model, supported models: %s", settings.ImageModelName))
		callLog.Save("调用失败", "failed", map[string]any{"error": err.Error()})
		return nil, err
	}
	if request.Count < 1 || request.Count > 4 {
		err := errors.New("n must be between 1 and 4")
		callLog.Save("调用失败", "failed", map[string]any{"error": err.Error()})
		return nil, err
	}
	if settings.BaseURL != "" {
		request.BaseURL = settings.BaseURL
	}
	if request.BatchID == "" && request.Count > 1 {
		request.BatchID = NewID("imgb_")
	}
	request.Images = applyMasks(request.Images, request.Masks)
	image := settings.Image
	maxAccountAttempts := image.MaxAccountAttempts
	if maxAccountAttempts < 1 {
		maxAccountAttempts = 10
	}
	results := make([]ImageResult, request.Count)
	succeeded := make([]bool, request.Count)
	batchCtx, cancelBatch := context.WithTimeout(ctx, imageBatchTimeout(settings))
	defer cancelBatch()
	var batchMu sync.Mutex
	var firstErr error
	succeededCount := 0
	batchCanceled := false
	recordSuccess := func(index int, result ImageResult) {
		batchMu.Lock()
		results[index] = result
		if !succeeded[index] {
			succeeded[index] = true
			succeededCount++
		}
		batchMu.Unlock()
	}
	recordFailure := func(err error) {
		batchMu.Lock()
		if firstErr == nil {
			firstErr = err
		} else if errors.Is(firstErr, context.Canceled) && !errors.Is(err, context.Canceled) {
			firstErr = err
		}
		// 仅在 0 成功且命中提示词级必拒/公共参数拒绝时快速中止慢兄弟；已有成功图或随机出图拒图/超时绝不连坐作废。
		if succeededCount == 0 && !batchCanceled && shouldCancelBatchOnError(err) {
			batchCanceled = true
			cancelBatch()
		}
		batchMu.Unlock()
	}
	var wait sync.WaitGroup
	for index := range request.Count {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			excludedIDs := []int64{}
			excludedSet := map[int64]bool{}
			limitedAttempts := 0
			preConvInvalidSkips := 0
			transientAttempts := 0
			postConvRedraws := 0
			lastRetryAfter := 0
			for {
				result, accountID, accountSwitched, retryable, err := s.generateImageWithSettings(batchCtx, request, callLog, index, excludedIDs, settings)
				if err == nil {
					recordSuccess(index, result)
					return
				}
				if accountID > 0 && !excludedSet[accountID] {
					excludedSet[accountID] = true
					excludedIDs = append(excludedIDs, accountID)
				}
				var ie *ImageError
				if errors.As(err, &ie) && ie.Status == http.StatusTooManyRequests && ie.RetryAfter > 0 {
					lastRetryAfter = ie.RetryAfter
				}
				if !retryable || batchCtx.Err() != nil {
					if ie != nil && ie.Code == "insufficient_quota" && ie.RetryAfter == 0 && lastRetryAfter > 0 {
						ie.RetryAfter = lastRetryAfter
					}
					recordFailure(err)
					return
				}
				// 建会话前确认失效且已原子清理的死号走独立快速剔除预算，不消耗正常限流换号配额。
				if accountSwitched && ie != nil && ie.ConversationID == "" && ie.invalidEliminated {
					preConvInvalidSkips++
					if preConvInvalidSkips > maxPreConvInvalidSkips {
						recordFailure(err)
						return
					}
					callLog.Add("账号令牌失效切换其他账号重试", map[string]any{"position": index, "switch": preConvInvalidSkips, "max_attempts": maxPreConvInvalidSkips, "error": err.Error()})
					continue
				}
				if ie != nil && ie.ConversationID != "" && ie.Status != http.StatusTooManyRequests {
					if postConvRedraws >= maxPostConvRedraws {
						recordFailure(err)
						return
					}
					postConvRedraws++
				}
				if accountSwitched {
					limitedAttempts++
					if limitedAttempts >= maxAccountAttempts {
						recordFailure(err)
						return
					}
					switchMsg := "账号限流切换其他账号重试"
					if invalidTokenError(err) {
						switchMsg = "账号令牌失效切换其他账号重试"
					}
					callLog.Add(switchMsg, map[string]any{"position": index, "switch": limitedAttempts, "max_attempts": maxAccountAttempts, "error": err.Error()})
					continue
				}
				if transientAttempts >= image.AccountRetries {
					recordFailure(err)
					return
				}
				transientAttempts++
				callLog.Add("更换账号重试", map[string]any{"position": index, "attempt": transientAttempts, "error": err.Error()})
			}
		}(index)
	}
	wait.Wait()
	completed := make([]ImageResult, 0, len(results))
	urls := make([]string, 0, len(results))
	for i, result := range results {
		if succeeded[i] {
			completed = append(completed, result)
			urls = append(urls, result.URL)
		}
	}
	if len(completed) == 0 {
		errToReturn := firstErr
		if errToReturn == nil {
			errToReturn = newImageError(errors.New("image generation returned no results"))
		}
		detail := map[string]any{"error": errToReturn.Error()}
		var imageErr *ImageError
		if errors.As(errToReturn, &imageErr) {
			detail["account_email"], detail["conversation_id"] = imageErr.AccountEmail, imageErr.ConversationID
		}
		callLog.Save("调用失败", "failed", detail)
		return nil, errToReturn
	}
	summaryStage := "调用完成"
	saveDetail := map[string]any{"urls": urls, "requested_count": request.Count, "returned_count": len(completed)}
	if len(completed) < request.Count {
		summaryStage = "调用部分完成"
		if firstErr != nil {
			saveDetail["partial_error"] = firstErr.Error()
		}
	}
	callLog.Save(summaryStage, "success", saveDetail)
	return completed, nil
}

func (s *AIService) IsImageModel(model string) bool {
	return model == s.config.GenerationSnapshot().ImageModelName
}

func isTimeoutLikeError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "context deadline exceeded") || strings.Contains(lower, "client.timeout")
}

func newTimeoutAwareImageError(err error, ctx context.Context) *ImageError {
	var imageErr *ImageError
	if errors.As(err, &imageErr) {
		return imageErr
	}
	if errors.Is(err, chatgpt.ErrImagePollTimeout) {
		return &ImageError{Err: err, Status: http.StatusGatewayTimeout, Type: "server_error", Code: "image_poll_timeout"}
	}
	if isTimeoutLikeError(err) {
		code := "conversation_timeout"
		if ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			code = "batch_timeout"
		}
		return &ImageError{Err: err, Status: http.StatusGatewayTimeout, Type: "server_error", Code: code}
	}
	return newImageError(err)
}

func newImageError(err error) *ImageError {
	var imageErr *ImageError
	if errors.As(err, &imageErr) {
		return imageErr
	}
	// 上游 prepare 接口对会话准备参数返回 400/422 时与账号无关，换号重试没有意义。
	var upstreamErr *chatgpt.UpstreamHTTPError
	if errors.As(err, &upstreamErr) && upstreamErr.Context == "/backend-api/f/conversation/prepare" && (upstreamErr.StatusCode == http.StatusBadRequest || upstreamErr.StatusCode == http.StatusUnprocessableEntity) {
		return &ImageError{Err: err, Status: http.StatusUnprocessableEntity, Type: "invalid_request_error", Code: "upstream_prepare_rejected"}
	}
	if errors.Is(err, chatgpt.ErrImagePollTimeout) {
		return &ImageError{Err: err, Status: http.StatusGatewayTimeout, Type: "server_error", Code: "image_poll_timeout"}
	}
	if isTimeoutLikeError(err) {
		return &ImageError{Err: err, Status: http.StatusGatewayTimeout, Type: "server_error", Code: "conversation_timeout"}
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "图片额度") || strings.Contains(message, "no available") && strings.Contains(message, "image quota") {
		return &ImageError{Err: errors.New("no available image quota"), Status: 429, Type: "insufficient_quota", Code: "insufficient_quota"}
	}
	if strings.Contains(message, "content policy") || strings.Contains(message, "content_policy") || strings.Contains(message, "safety policy") {
		return &ImageError{Err: err, Status: 400, Type: "invalid_request_error", Code: "content_policy_violation"}
	}
	return &ImageError{Err: err, Status: 502, Type: "server_error", Code: "upstream_error"}
}

// imageRetryable 判断换账号重试是否有意义：内容违规和上游准备参数被拒绝都与账号无关。
func imageRetryable(err *ImageError) bool {
	return err.Code != "content_policy_violation" && err.Code != "upstream_prepare_rejected" && err.Code != "no_image_text"
}

func imageValue(values []string, index int, fallback string) string {
	if index < len(values) && values[index] != "" {
		return values[index]
	}
	return fallback
}

func applyMasks(images [][]byte, masks [][]byte) [][]byte {
	if len(masks) == 0 {
		return images
	}
	result := make([][]byte, 0, len(images))
	for index, data := range images {
		source, err := imaging.Decode(bytes.NewReader(data))
		if err != nil {
			result = append(result, data)
			continue
		}
		maskData := masks[min(index, len(masks)-1)]
		mask, err := imaging.Decode(bytes.NewReader(maskData))
		if err != nil {
			result = append(result, data)
			continue
		}
		bounds := source.Bounds()
		resized := imaging.Resize(mask, bounds.Dx(), bounds.Dy(), imaging.Lanczos)
		alpha := image.NewAlpha(bounds)
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			for x := bounds.Min.X; x < bounds.Max.X; x++ {
				alpha.SetAlpha(x, y, color.Alpha{A: color.GrayModel.Convert(resized.At(x, y)).(color.Gray).Y})
			}
		}
		output := image.NewNRGBA(bounds)
		draw.DrawMask(output, bounds, source, bounds.Min, alpha, bounds.Min, draw.Src)
		buffer := bytes.NewBuffer(nil)
		if png.Encode(buffer, output) == nil {
			result = append(result, buffer.Bytes())
		} else {
			result = append(result, data)
		}
	}
	return result
}

// imagePrompt 现在只把质量提示写进正文；尺寸改由 message.metadata.image_generation_settings
// 的 aspect_ratio 表达，避免把 "2048x2048" 这类客户端参数直接塞给模型。
func imagePrompt(prompt string, size string, quality string) string {
	hints := []string{}
	if quality != "" && quality != "auto" {
		hints = append(hints, "输出图片质量为 "+quality+"。")
	}
	if len(hints) == 0 {
		return prompt
	}
	return prompt + "\n\n" + strings.Join(hints, "")
}

// imageGenerationSettings 把尺寸换算成网页端支持的宽高比枚举。
func imageGenerationSettings(size string) map[string]any {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(size)), "x")
	if len(parts) != 2 {
		return nil
	}
	width, widthErr := strconv.Atoi(strings.TrimSpace(parts[0]))
	height, heightErr := strconv.Atoi(strings.TrimSpace(parts[1]))
	if widthErr != nil || heightErr != nil || width <= 0 || height <= 0 {
		return nil
	}
	ratio := float64(width) / float64(height)
	options := []struct {
		label string
		value float64
	}{{"1:1", 1}, {"4:3", 4.0 / 3}, {"3:4", 3.0 / 4}, {"16:9", 16.0 / 9}, {"9:16", 9.0 / 16}}
	best, bestDiff := "", math.MaxFloat64
	for _, option := range options {
		diff := math.Abs(math.Log(ratio / option.value))
		if diff < bestDiff {
			best, bestDiff = option.label, diff
		}
	}
	return map[string]any{"aspect_ratio": best, "image_count": 1}
}
func defaultString(value string, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
func NewID(prefix string) string {
	return prefix + strings.ReplaceAll(fmt.Sprint(time.Now().UnixNano()), "-", "")
}
