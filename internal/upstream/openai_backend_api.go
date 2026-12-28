package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/google/uuid"
)

const chatGPTBaseURL = "https://chatgpt.com"
const (
	userSettingsPath         = "/backend-api/settings/user"
	accountUserSettingPath   = "/backend-api/settings/account_user_setting"
	conversationsPath        = "/backend-api/conversations"
	userSettingMemoryFeature = "m3m"
)
const upstreamUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/157.0.0.0 Safari/537.36"
const defaultDataBuild = "5750d92c02e7d1b6aa2ea1ffdb1c1fb376272952"
const defaultBuildNumber = ""
const upstreamRetryBudget = 15 * time.Second
const upstreamRetryBaseDelay = 700 * time.Millisecond

var scriptSources = []string{"https://chatgpt.com/backend-api/sentinel/sdk.js"}
var bootstrapCompleted bool
var bootstrapAt time.Time
var bootstrapBuild = defaultBuildNumber
var bootstrapVersion = defaultDataBuild
var bootstrapMu sync.Mutex

type OpenAIBackendOptions struct {
	DefaultUpstreamModelName string
	DefaultThinkingEffort    string
	ImagePollTimeoutSeconds  float64
	ImagePollIntervalSeconds float64
	ImagePollInitialWait     float64
}

type OpenAIBackendAPI struct {
	baseURL        string
	accessToken    string
	accountID      string
	sentinel       string
	proof          string
	turnstile      string
	accountProxy   string
	proxy          ClientProvider
	options        OpenAIBackendOptions
	image          config.ImageSettings
	apiRetry       retryPolicy
	deviceID       string
	sessionID      string
	build          string
	version        string
	clientMu       sync.Mutex
	apiClient      tls_client.HttpClient
	resourceClient tls_client.HttpClient
}

type ClientProvider interface {
	TLSClient(accountProxy string, resource bool, timeoutSeconds ...int) (tls_client.HttpClient, error)
	UpstreamClearance(ctx context.Context, targetURL string) (string, map[string]string)
}

func NewOpenAIBackendAPI(token string, accountProxy string, proxy ClientProvider, cfg *config.Config) *OpenAIBackendAPI {
	return NewBackendWithSettings(token, accountProxy, proxy, cfg.GenerationSnapshot())
}

func NewBackendWithSettings(token string, accountProxy string, proxy ClientProvider, settings config.GenerationSettings) *OpenAIBackendAPI {
	image := settings.Image
	options := OpenAIBackendOptions{DefaultUpstreamModelName: settings.DefaultModel, DefaultThinkingEffort: settings.ThinkingEffort, ImagePollTimeoutSeconds: float64(image.PollTimeoutSeconds), ImagePollIntervalSeconds: image.PollIntervalSeconds, ImagePollInitialWait: image.PollInitialWaitSeconds}
	return &OpenAIBackendAPI{
		baseURL: chatGPTBaseURL, accessToken: token, accountProxy: accountProxy, proxy: proxy,
		options: options, image: image, deviceID: uuid.NewString(), sessionID: uuid.NewString(),
		build: defaultBuildNumber, version: defaultDataBuild,
		apiRetry: retryPolicy{window: upstreamRetryBudget, baseDelay: upstreamRetryBaseDelay},
	}
}

// WithImageRetries applies the image-specific window only to this conversation.
func (u *OpenAIBackendAPI) WithImageRetries(log func(string)) *OpenAIBackendAPI {
	u.apiRetry = retryPolicy{
		window:    time.Duration(u.image.UpstreamRetrySeconds) * time.Second,
		baseDelay: time.Duration(u.image.RetryBaseDelayMS) * time.Millisecond,
		log:       log,
	}
	return u
}

func (u *OpenAIBackendAPI) transferPolicy(stage string, retries int) retryPolicy {
	return retryPolicy{stage: stage, maxRetries: retries, baseDelay: time.Duration(u.image.RetryBaseDelayMS) * time.Millisecond, log: u.apiRetry.log}
}

// WithAccountID 设置 ChatGPT-Account-ID；网页端在账号有 account id 时会带上该头。
func (u *OpenAIBackendAPI) WithAccountID(accountID string) *OpenAIBackendAPI {
	u.accountID = accountID
	return u
}

// WithBaseURL 允许覆盖上游基础地址（用于单元测试与隔离验证）。
func (u *OpenAIBackendAPI) WithBaseURL(baseURL string) *OpenAIBackendAPI {
	if trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/"); trimmed != "" {
		u.baseURL = trimmed
	}
	return u
}

// tlsClient 为当前会话实例懒加载独立的 TLS 客户端，确保单次调用链路（Prepare/对话/轮询）
// 保持同一出口隧道，同时不同并发请求与换号重试彼此隔离。
func (u *OpenAIBackendAPI) tlsClient(resource bool) (tls_client.HttpClient, error) {
	u.clientMu.Lock()
	defer u.clientMu.Unlock()
	if resource {
		if u.resourceClient != nil {
			return u.resourceClient, nil
		}
		client, err := u.proxy.TLSClient(u.accountProxy, true)
		if err != nil {
			return nil, err
		}
		u.resourceClient = client
		return client, nil
	}
	if u.apiClient != nil {
		return u.apiClient, nil
	}
	client, err := u.proxy.TLSClient(u.accountProxy, false)
	if err != nil {
		return nil, err
	}
	u.apiClient = client
	return client, nil
}

// Only evict the failed client. Another request may already have replaced it.
func (u *OpenAIBackendAPI) discardClient(client tls_client.HttpClient) {
	u.clientMu.Lock()
	if u.resourceClient == client {
		u.resourceClient = nil
	}
	if u.apiClient == client {
		u.apiClient = nil
	}
	u.clientMu.Unlock()
	client.CloseIdleConnections()
}

// Close 主动释放当前会话持有的空闲代理隧道连接，避免后台 HTTP/2 读循环残留。
func (u *OpenAIBackendAPI) Close() {
	u.clientMu.Lock()
	apiClient := u.apiClient
	resourceClient := u.resourceClient
	u.apiClient = nil
	u.resourceClient = nil
	u.clientMu.Unlock()
	if apiClient != nil {
		apiClient.CloseIdleConnections()
	}
	if resourceClient != nil {
		resourceClient.CloseIdleConnections()
	}
}

// MemorySettings 表示 ChatGPT 官网 /backend-api/settings/user 返回的记忆开关状态。
// m3m 为记忆总开关；m3m_opted_out 为上游伴随返回的退出标记（按需保留）。
type MemorySettings struct {
	MemoryEnabled  bool  `json:"memory_enabled"`
	MemoryOptedOut *bool `json:"memory_opted_out,omitempty"`
}

// MemorySettings 查询账号在 ChatGPT 官网的记忆开关状态。
func (u *OpenAIBackendAPI) MemorySettings(ctx context.Context) (MemorySettings, error) {
	response, err := u.request(ctx, http.MethodGet, userSettingsPath, nil, nil)
	if err != nil {
		return MemorySettings{}, err
	}
	defer response.Body.Close()
	var payload struct {
		Settings struct {
			Memory         *bool `json:"m3m"`
			MemoryOptedOut *bool `json:"m3m_opted_out"`
		} `json:"settings"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return MemorySettings{}, err
	}
	if payload.Settings.Memory == nil {
		return MemorySettings{}, errors.New("上游 settings/user 响应缺少 settings.m3m 字段")
	}
	return MemorySettings{
		MemoryEnabled:  *payload.Settings.Memory,
		MemoryOptedOut: payload.Settings.MemoryOptedOut,
	}, nil
}

// SetMemoryEnabled 开启或关闭账号在 ChatGPT 官网的记忆功能（feature=m3m，参数在 query 中且不发送请求体）。
func (u *OpenAIBackendAPI) SetMemoryEnabled(ctx context.Context, enabled bool) error {
	path := accountUserSettingPath + "?feature=" + url.QueryEscape(userSettingMemoryFeature) + "&value=" + strconv.FormatBool(enabled)
	response, err := u.request(ctx, http.MethodPatch, path, nil, nil)
	if err != nil {
		return err
	}
	response.Body.Close()
	return nil
}

// ClearConversations 清空账号在 ChatGPT 官网的全部历史聊天记录。
func (u *OpenAIBackendAPI) ClearConversations(ctx context.Context) error {
	response, err := u.request(ctx, http.MethodPatch, conversationsPath, map[string]any{"is_visible": false}, nil)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	var result struct {
		Success *bool `json:"success"`
	}
	if err := json.Unmarshal(body, &result); err == nil && result.Success != nil && !*result.Success {
		return errors.New("上游未确认清空全部聊天记录")
	}
	return nil
}

func (u *OpenAIBackendAPI) ListModels(ctx context.Context) ([]map[string]any, error) {
	if err := u.bootstrap(ctx); err != nil {
		return nil, err
	}
	response, err := u.request(ctx, http.MethodGet, "/backend-api/models?history_and_training_disabled=false", nil, nil)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var payload struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.Models, nil
}

func (u *OpenAIBackendAPI) Me(ctx context.Context) (string, error) {
	response, err := u.request(ctx, http.MethodGet, "/backend-api/me", nil, nil)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	var result struct {
		Email string `json:"email"`
	}
	err = json.NewDecoder(response.Body).Decode(&result)
	return result.Email, err
}

// AccountPlan 查询 /backend-api/accounts/check/v4-2023-04-27 获取真实订阅类型与 account_id。
func (u *OpenAIBackendAPI) AccountPlan(ctx context.Context) (string, string, error) {
	response, err := u.request(ctx, http.MethodGet, "/backend-api/accounts/check/v4-2023-04-27", nil, nil)
	if err != nil {
		return "", "", err
	}
	defer response.Body.Close()
	var payload struct {
		Accounts map[string]struct {
			Account struct {
				AccountID string `json:"account_id"`
				PlanType  string `json:"plan_type"`
			} `json:"account"`
			Entitlement struct {
				HasActiveSubscription bool `json:"has_active_subscription"`
			} `json:"entitlement"`
		} `json:"accounts"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return "", "", err
	}
	pick := func(key string) (string, string, bool) {
		entry, ok := payload.Accounts[key]
		if !ok {
			return "", "", false
		}
		plan := strings.ToLower(strings.TrimSpace(entry.Account.PlanType))
		if plan == "" {
			return "", "", false
		}
		return plan, strings.TrimSpace(entry.Account.AccountID), true
	}
	if u.accountID != "" {
		if plan, id, ok := pick(u.accountID); ok {
			return plan, id, nil
		}
	}
	if plan, id, ok := pick("default"); ok {
		return plan, id, nil
	}
	keys := make([]string, 0, len(payload.Accounts))
	for k := range payload.Accounts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		entry := payload.Accounts[k]
		plan := strings.ToLower(strings.TrimSpace(entry.Account.PlanType))
		if plan != "" && plan != "free" && entry.Entitlement.HasActiveSubscription {
			return plan, strings.TrimSpace(entry.Account.AccountID), nil
		}
	}
	for _, k := range keys {
		if plan, id, ok := pick(k); ok {
			return plan, id, nil
		}
	}
	return "", "", errors.New("上游未返回有效账号套餐信息")
}

func (u *OpenAIBackendAPI) QuotaInfo(ctx context.Context) (int, string, error) {
	payload := map[string]any{"gizmo_id": nil, "requested_default_model": nil, "conversation_id": nil, "conversation_origin": nil, "system_hints": nil, "timezone": "Asia/Shanghai", "timezone_offset_min": -480}
	response, err := u.request(ctx, http.MethodPost, "/backend-api/conversation/init", payload, nil)
	if err != nil {
		return 0, "", err
	}
	defer response.Body.Close()
	var result struct {
		Limits []struct {
			Feature    string `json:"feature_name"`
			Remaining  *int   `json:"remaining"`
			ResetAfter string `json:"reset_after"`
		} `json:"limits_progress"`
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return 0, "", err
	}
	for _, limit := range result.Limits {
		if limit.Feature == "image_gen" && limit.Remaining != nil && *limit.Remaining >= 0 {
			return *limit.Remaining, limit.ResetAfter, nil
		}
	}
	return 0, "", errors.New("上游未返回有效图片额度")
}

func (u *OpenAIBackendAPI) StartConversation(ctx context.Context, messages []map[string]any, model string, effort string, hints []string, search bool, delta func(string) error, createdCallbacks ...func(string) error) (string, error) {
	var created func(string) error
	if len(createdCallbacks) > 0 {
		created = createdCallbacks[0]
	}
	requireText := true
	for _, hint := range hints {
		if hint == "picture_v2" {
			requireText = false
		}
	}
	return u.startConversation(ctx, messages, model, effort, hints, search, requireText, delta, created)
}

// startConversation posts a new turn. Pass requireText=false for flows that only
// need the conversation id — the model may complete the turn without streaming
// plain assistant text, for example when it reports file paths instead.
func (u *OpenAIBackendAPI) startConversation(ctx context.Context, messages []map[string]any, model string, effort string, hints []string, search bool, requireText bool, delta func(string) error, created func(string) error) (string, error) {
	conversationID, _, err := u.startConversationWithMessage(ctx, messages, model, effort, hints, search, requireText, delta, created)
	return conversationID, err
}

// startConversationWithMessage also returns the assistant message id, letting
// callers address that message without fetching the conversation again.
func (u *OpenAIBackendAPI) startConversationWithMessage(ctx context.Context, messages []map[string]any, model string, effort string, hints []string, search bool, requireText bool, delta func(string) error, created func(string) error) (string, string, error) {
	if err := u.bootstrap(ctx); err != nil {
		return "", "", err
	}
	if err := u.chatRequirements(ctx); err != nil {
		return "", "", err
	}
	converted := make([]map[string]any, 0, len(messages))
	for _, message := range messages {
		item, err := u.convertMessage(ctx, message)
		if err != nil {
			return "", "", err
		}
		converted = append(converted, item)
	}
	traceID := uuid.NewString()
	if search && !containsString(hints, "search") {
		hints = append(hints, "search")
	}
	payload := u.conversationPayload(converted, model, effort, hints, search)
	applySystemHints(converted, hints)
	mimeTypes, uploadIDs := conversationAttachments(converted)
	conduit, err := u.prepareConversation(ctx, model, hints, mimeTypes, uploadIDs, traceID)
	if err != nil {
		return "", "", err
	}
	headers := map[string]string{"Accept": "text/event-stream", "X-OAI-Turn-Trace-Id": traceID, "X-OAI-MCP-Form-Version": "2"}
	if conduit != "" {
		headers["X-Conduit-Token"] = conduit
	}
	response, err := u.request(ctx, http.MethodPost, "/backend-api/f/conversation", payload, headers)
	if err != nil {
		return "", "", err
	}
	defer response.Body.Close()
	return readConversationSSEWithMessage(response.Body, delta, requireText, created)
}

// prepareConversation 在发起对话前换取 conduit token。
// 真实网页端的 prepare 是精简载荷：不带 messages / partial_query，只带本轮
// 模型、父消息、system_hints、附件元数据与准备状态；生图模型返回空值时不带该头。
func (u *OpenAIBackendAPI) prepareConversation(ctx context.Context, model string, hints []string, mimeTypes []string, uploadIDs []string, traceID string) (string, error) {
	body := preparePayload(model, hints, mimeTypes, uploadIDs)
	response, err := u.requestRetry(ctx, http.MethodPost, "/backend-api/f/conversation/prepare", body, map[string]string{"X-OAI-Turn-Trace-Id": traceID, "X-OAI-MCP-Form-Version": "2"})
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	var result struct {
		ConduitToken *string `json:"conduit_token"`
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return "", err
	}
	if result.ConduitToken == nil {
		return "", nil
	}
	return *result.ConduitToken, nil
}

// prepareMaxUploadIDs 是 prepare 接口能接受的 upload ID 上限。3 个及以上会返回
// 422 Invalid conversation body（#426）；该字段只是预检提示，正式会话消息里
// 仍然携带全部附件，因此超过上限时整体省略。
const prepareMaxUploadIDs = 2

func preparePayload(model string, hints []string, mimeTypes []string, uploadIDs []string) map[string]any {
	body := map[string]any{"client_prepare_state": "sent", "action": "next", "model": model, "parent_message_id": "client-created-root", "timezone": "Asia/Shanghai", "timezone_offset_min": -480, "is_do_not_remember": false, "local_function_names": []string{"local.continue_in_work"}, "client_prepare_dispatch": "debounced", "client_prepare_source": "composer_editor_state"}
	if len(hints) > 0 {
		body["system_hints"] = hints
	}
	if len(mimeTypes) > 0 {
		body["attachment_mime_types"] = mimeTypes
	}
	if len(uploadIDs) > 0 && len(uploadIDs) <= prepareMaxUploadIDs {
		body["prepare_image_upload_ids"] = uploadIDs
	}
	return body
}

// conversationAttachments 汇总本轮消息里的附件 MIME 与上传 ID，供 prepare 使用。
func conversationAttachments(messages []map[string]any) ([]string, []string) {
	mimeSet, idSet := map[string]bool{}, map[string]bool{}
	mimeTypes, uploadIDs := []string{}, []string{}
	add := func(list any) {
		items := []map[string]any{}
		switch value := list.(type) {
		case []map[string]any:
			items = value
		case []any:
			for _, raw := range value {
				if item, ok := raw.(map[string]any); ok {
					items = append(items, item)
				}
			}
		}
		for _, item := range items {
			if value, ok := item["mime_type"].(string); ok && value != "" && !mimeSet[value] {
				mimeSet[value] = true
				mimeTypes = append(mimeTypes, value)
			}
			if value, ok := item["id"].(string); ok && value != "" && !idSet[value] {
				idSet[value] = true
				uploadIDs = append(uploadIDs, value)
			}
		}
	}
	for _, message := range messages {
		metadata, _ := message["metadata"].(map[string]any)
		add(metadata["attachments"])
	}
	sort.Strings(mimeTypes)
	return mimeTypes, uploadIDs
}

// Conversation 读取会话详情。网页端主路径是复数接口并返回 messages；
// 若该接口不可用再回退到 bundle 里的单数接口（返回 mapping 节点树）。
// 主接口已明确返回令牌失效或请求已取消/超时时直接返回，避免被备用接口的其他错误覆盖。
func (u *OpenAIBackendAPI) Conversation(ctx context.Context, id string) (map[string]any, error) {
	response, err := u.requestRetry(ctx, http.MethodGet, "/backend-api/conversations/"+id+"?num_turns=10&include_has_versions=true", nil, nil)
	if err != nil && ctx.Err() == nil && !errors.Is(err, ErrTokenInvalidated) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		response, err = u.requestRetry(ctx, http.MethodGet, "/backend-api/conversation/"+id+"?include_model_switcher_metadata=false", nil, nil)
	}
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var result map[string]any
	err = json.NewDecoder(response.Body).Decode(&result)
	return result, err
}

// DeleteConversation 调用网页端删除会话接口。
func (u *OpenAIBackendAPI) DeleteConversation(ctx context.Context, id string) error {
	response, err := u.request(ctx, http.MethodDelete, "/backend-api/conversation/id/"+id, nil, nil)
	if err == nil {
		response.Body.Close()
	}
	return err
}

// PollConversationState 保存单次轮询解析出的图片 ID、异步助手文本和脱敏结构摘要。
type PollConversationState struct {
	ImageIDs       []string
	AssistantText  string
	ToolInProgress bool
	LastRole       string
	LastStatus     string
	LastToolName   string
	LastRecipient  string
	MessageCount   int
	HasImagePtr    bool
}

func (u *OpenAIBackendAPI) PollImages(ctx context.Context, conversationID string) ([]string, error) {
	ids, _, _, err := u.PollImagesWithInspect(
		ctx,
		conversationID,
		time.Duration(u.options.ImagePollInitialWait*float64(time.Second)),
		time.Duration(u.options.ImagePollTimeoutSeconds)*time.Second,
		nil,
	)
	return ids, err
}

func (u *OpenAIBackendAPI) PollImagesFor(ctx context.Context, conversationID string, timeout time.Duration) ([]string, error) {
	ids, _, _, err := u.PollImagesWithInspect(ctx, conversationID, 0, timeout, nil)
	return ids, err
}

// PollImagesWithInspect 按给定首次等待和超时预算轮询图片；
// 若提供 inspect 回调且其返回非 nil 错误（如异步出现明确拒图/限流文案），立即中止轮询。
func (u *OpenAIBackendAPI) PollImagesWithInspect(
	ctx context.Context,
	conversationID string,
	initialWait time.Duration,
	timeout time.Duration,
	inspect func(PollConversationState) error,
) ([]string, PollConversationState, int, error) {
	var lastState PollConversationState
	pollCount := 0
	if initialWait > 0 {
		timer := time.NewTimer(initialWait)
		select {
		case <-ctx.Done():
			timer.Stop()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, lastState, pollCount, ErrImagePollTimeout
			}
			return nil, lastState, pollCount, ctx.Err()
		case <-timer.C:
		}
	}
	if timeout <= 0 {
		return nil, lastState, pollCount, ErrImagePollTimeout
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pollCount++
		state, err := u.InspectConversation(ctx, conversationID)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == context.DeadlineExceeded {
				return nil, lastState, pollCount, ErrImagePollTimeout
			}
			return nil, lastState, pollCount, err
		}
		lastState = state
		if len(state.ImageIDs) > 0 {
			return state.ImageIDs, state, pollCount, nil
		}
		if inspect != nil {
			if stopErr := inspect(state); stopErr != nil {
				return nil, state, pollCount, stopErr
			}
		}
		interval := time.Duration(u.options.ImagePollIntervalSeconds * float64(time.Second))
		if remaining := time.Until(deadline); remaining <= 0 {
			break
		} else if interval > remaining {
			interval = remaining
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, lastState, pollCount, ErrImagePollTimeout
			}
			return nil, lastState, pollCount, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, lastState, pollCount, ErrImagePollTimeout
}

// ImageIDs 读取会话一次，返回其中已生成的图片 ID。
func (u *OpenAIBackendAPI) ImageIDs(ctx context.Context, conversationID string) ([]string, error) {
	detail, err := u.Conversation(ctx, conversationID)
	return generatedImageIDs(detail), err
}

// InspectConversation 读取会话一次，返回生成图片 ID、异步助手回复文本与脱敏状态摘要。
func (u *OpenAIBackendAPI) InspectConversation(ctx context.Context, conversationID string) (PollConversationState, error) {
	detail, err := u.Conversation(ctx, conversationID)
	if err != nil {
		return PollConversationState{}, err
	}
	return inspectConversationDetail(detail), nil
}

func (u *OpenAIBackendAPI) Upload(ctx context.Context, data []byte, width int, height int, contentType string, filenames ...string) (map[string]any, error) {
	filename := "image.png"
	if len(filenames) > 0 {
		filename = filenames[0]
	}
	payload := map[string]any{"file_name": filename, "file_size": len(data), "use_case": "multimodal", "width": width, "height": height}
	response, err := u.request(ctx, http.MethodPost, "/backend-api/files", payload, nil)
	if err != nil {
		return nil, err
	}
	var metadata map[string]any
	if err := json.NewDecoder(response.Body).Decode(&metadata); err != nil {
		response.Body.Close()
		return nil, err
	}
	response.Body.Close()
	uploadURL, _ := metadata["upload_url"].(string)
	fileID, _ := metadata["file_id"].(string)
	if uploadURL == "" || fileID == "" {
		return nil, errors.New("upstream file upload metadata is incomplete")
	}
	// Only replay the PUT to this blob. Creating and finalizing the file are POSTs.
	_, err = retryImageTransfer(ctx, u.transferPolicy("上传参考图", u.image.UploadRetries), func() ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("x-ms-blob-type", "BlockBlob")
		req.Header.Set("x-ms-version", "2020-04-08")
		req.Header.Set("Origin", u.baseURL)
		req.Header.Set("Referer", u.baseURL+"/")
		req.Header.Set("User-Agent", upstreamUserAgent)
		return u.imageResource(req, "image upload")
	})
	if err != nil {
		return nil, fmt.Errorf("上传参考图: %w", err)
	}
	response, err = u.request(ctx, http.MethodPost, "/backend-api/files/"+fileID+"/uploaded", map[string]any{}, nil)
	if err != nil {
		return nil, err
	}
	response.Body.Close()
	metadata["file_size"], metadata["mime_type"], metadata["width"], metadata["height"] = len(data), contentType, width, height
	return metadata, nil
}

func (u *OpenAIBackendAPI) Download(ctx context.Context, conversationID string, fileID string) ([]byte, error) {
	path := "/backend-api/files/download/" + fileID + "?download_intent=false&inline=true"
	if conversationID != "" {
		path += "&conversation_id=" + conversationID
	}
	address := u.transferPolicy("获取图片下载地址", u.image.DownloadURLRetries)
	content := u.transferPolicy("下载图片内容", u.image.DownloadRetries)
	for refreshed := 0; ; refreshed++ {
		downloadURL, err := retryImageTransfer(ctx, address, func() (string, error) {
			return u.imageDownloadURL(ctx, path)
		})
		if err != nil {
			return nil, fmt.Errorf("获取图片下载地址: %w", err)
		}
		data, err := retryImageTransfer(ctx, content, func() ([]byte, error) {
			return u.downloadImage(ctx, downloadURL)
		})
		if err == nil {
			return data, nil
		}
		// Refresh only the signed URL, using the same file and conversation.
		var httpErr *UpstreamHTTPError
		if refreshed < u.image.SignedURLRefreshes && errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusUnauthorized || httpErr.StatusCode == http.StatusForbidden) {
			if content.log != nil {
				content.log(fmt.Sprintf("下载图片返回 HTTP %d，第 %d/%d 次刷新下载地址", httpErr.StatusCode, refreshed+1, u.image.SignedURLRefreshes))
			}
			continue
		}
		return nil, fmt.Errorf("下载图片内容: %w", err)
	}
}

func (u *OpenAIBackendAPI) imageDownloadURL(ctx context.Context, path string) (string, error) {
	response, err := u.request(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	var metadata struct {
		URL string `json:"download_url"`
	}
	if err := json.NewDecoder(response.Body).Decode(&metadata); err != nil {
		return "", err
	}
	if metadata.URL == "" {
		return "", errors.New("upstream file download URL is missing")
	}
	return metadata.URL, nil
}

func (u *OpenAIBackendAPI) downloadImage(ctx context.Context, downloadURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, err
	}
	if req.URL.Scheme+"://"+req.URL.Host == u.baseURL {
		req.Header.Set("Authorization", "Bearer "+u.accessToken)
	}
	req.Header.Set("Referer", u.baseURL+"/library")
	return u.imageResource(req, "image download")
}

func (u *OpenAIBackendAPI) imageResource(req *http.Request, stage string) ([]byte, error) {
	client, err := u.tlsClient(true)
	if err != nil {
		return nil, err
	}
	response, err := client.Do(req)
	if err == nil {
		var data []byte
		data, err = readImageResponse(response, stage, req.Method)
		if err == nil {
			return data, nil
		}
	}
	if isTransientUpstreamError(err) {
		u.discardClient(client)
	}
	// Avoid writing signed resource URLs to logs on transport errors.
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return nil, &url.Error{Op: urlErr.Op, URL: req.URL.Scheme + "://" + req.URL.Host + req.URL.Path, Err: urlErr.Err}
	}
	return nil, err
}

func readImageResponse(response *http.Response, stage, method string) ([]byte, error) {
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, responseError(stage, response)
	}
	defer response.Body.Close()
	if method == http.MethodPut {
		return nil, nil
	}
	data, err := io.ReadAll(response.Body)
	if err == nil && len(data) == 0 {
		err = io.ErrUnexpectedEOF
	}
	return data, err
}

func (u *OpenAIBackendAPI) GenerateImage(ctx context.Context, prompt string, model string, images [][]byte) ([]byte, string, error) {
	content := []any{map[string]any{"type": "text", "text": prompt}}
	for _, data := range images {
		content = append(content, map[string]any{"type": "image", "data": data, "mime": "image/png"})
	}
	conversationID, err := u.StartConversation(ctx, []map[string]any{{"role": "user", "content": content}}, model, "", []string{"picture_v2"}, false, func(string) error { return nil })
	if err != nil {
		return nil, "", err
	}
	ids, err := u.PollImages(ctx, conversationID)
	if err != nil {
		return nil, conversationID, err
	}
	data, err := u.Download(ctx, conversationID, ids[0])
	return data, conversationID, err
}

func (u *OpenAIBackendAPI) chatRequirements(ctx context.Context) error {
	pow := POW{}
	pToken := pow.BuildPToken(upstreamUserAgent, scriptSources, u.version)
	response, err := u.requestRetry(ctx, http.MethodPost, "/backend-api/sentinel/chat-requirements/prepare", map[string]string{"p": pToken}, nil)
	if err != nil {
		return err
	}
	var prepare map[string]any
	if err := json.NewDecoder(response.Body).Decode(&prepare); err != nil {
		response.Body.Close()
		return err
	}
	response.Body.Close()
	proof, turnstile := "", ""
	if value, ok := prepare["proofofwork"].(map[string]any); ok && value["required"] == true {
		proof, err = pow.BuildProofToken(fmt.Sprint(value["seed"]), fmt.Sprint(value["difficulty"]), upstreamUserAgent, scriptSources, u.version)
		if err != nil {
			return err
		}
	}
	if value, ok := prepare["turnstile"].(map[string]any); ok && value["required"] == true {
		turnstile = (Turnstile{}).Solve(fmt.Sprint(value["dx"]), pToken)
	}
	response, err = u.requestRetry(ctx, http.MethodPost, "/backend-api/sentinel/chat-requirements/finalize", map[string]any{"prepare_token": prepare["prepare_token"], "proof_token": proof, "turnstile_token": turnstile}, nil)
	if err != nil {
		return err
	}
	var result map[string]any
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		response.Body.Close()
		return err
	}
	response.Body.Close()
	token, _ := result["token"].(string)
	if token == "" {
		return fmt.Errorf("missing chat requirements token: %v", result)
	}
	u.sentinel, u.proof, u.turnstile = token, proof, turnstile
	return nil
}

func (u *OpenAIBackendAPI) bootstrap(ctx context.Context) error {
	bootstrapMu.Lock()
	defer bootstrapMu.Unlock()
	if bootstrapCompleted && time.Since(bootstrapAt) < 6*time.Hour {
		u.build, u.version = bootstrapBuild, bootstrapVersion
		return nil
	}
	response, err := u.requestRetry(ctx, http.MethodGet, "/", nil, map[string]string{"Accept": "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8", "Accept-Language": "zh-CN,zh;q=0.9,en;q=0.8", "Sec-Fetch-Dest": "document", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Site": "none", "Sec-Fetch-User": "?1", "Upgrade-Insecure-Requests": "1"})
	if err != nil {
		return err
	}
	defer response.Body.Close()
	parser := ScriptSrcParser{}
	if err := parser.Parse(response.Body); err != nil {
		return err
	}
	if parser.DataBuild != "" {
		bootstrapVersion = parser.DataBuild
	}
	if parser.BuildNumber != "" {
		bootstrapBuild = parser.BuildNumber
	}
	u.build, u.version = bootstrapBuild, bootstrapVersion
	bootstrapAt = time.Now()
	bootstrapCompleted = true
	return nil
}

// conversationPayload 构造真实网页端 /backend-api/f/conversation 的提交载荷。
// 以 2026-11 浏览器抓包为准：保留 turn_attribution / genui_state_snapshots /
// client_prepare_state，正常对话不带 conversation_mode 与空 system_hints。
func (u *OpenAIBackendAPI) conversationPayload(messages []map[string]any, model string, effort string, hints []string, search bool) map[string]any {
	if search && !containsString(hints, "search") {
		hints = append(hints, "search")
	}
	payload := map[string]any{"turn_attribution": map[string]string{"turn_trigger": "composer"}, "action": "next", "messages": messages, "model": model, "parent_message_id": "client-created-root", "timezone": "Asia/Shanghai", "timezone_offset_min": -480, "is_do_not_remember": false, "client_contextual_info": map[string]any{"app_name": "chatgpt.com", "app_surface": "codex_browser", "has_web_push_capabilities": true, "web_push_notification_permission": "default"}, "local_function_names": []string{"local.continue_in_work"}, "supported_encodings": []string{"v1"}, "genui_state_snapshots": []any{}, "client_prepare_state": "success"}
	if len(hints) > 0 {
		payload["system_hints"] = hints
	}
	value := ConvertThinkingEffort(effort)
	if value == "" {
		value = ConvertThinkingEffort(u.options.DefaultThinkingEffort)
	}
	if value != "" {
		payload["thinking_effort"] = value
	}
	if search {
		payload["force_use_search"] = true
		payload["client_reported_search_source"] = "conversation_composer_web_icon"
	}
	return payload
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

// applySystemHints 把本轮 system hints 同时写到用户消息 metadata，
// 与网页端生图请求保持一致。
func applySystemHints(messages []map[string]any, hints []string) {
	if len(hints) == 0 || len(messages) == 0 {
		return
	}
	metadata, _ := messages[len(messages)-1]["metadata"].(map[string]any)
	if metadata == nil {
		return
	}
	metadata["system_hints"] = hints
}

func (u *OpenAIBackendAPI) request(ctx context.Context, method string, path string, payload any, extra map[string]string) (*http.Response, error) {
	var body io.Reader
	contentType := ""
	if payload != nil {
		data, _ := json.Marshal(payload)
		body = bytes.NewReader(data)
		contentType = "application/json"
	}
	return u.requestBody(ctx, method, path, body, contentType, extra)
}

// requestBody sends a request with a raw body, which is what multipart uploads
// (speech transcription) need.
func (u *OpenAIBackendAPI) requestBody(ctx context.Context, method string, path string, body io.Reader, contentType string, extra map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	u.applyHeaders(req, path, true)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for key, value := range extra {
		req.Header.Set(key, value)
	}
	if userAgent, cookies := u.proxy.UpstreamClearance(ctx, u.baseURL); len(cookies) > 0 {
		if userAgent != "" {
			req.Header.Set("User-Agent", userAgent)
		}
		for name, value := range cookies {
			req.AddCookie(&http.Cookie{Name: name, Value: value})
		}
	}
	client, err := u.tlsClient(false)
	if err != nil {
		return nil, err
	}
	response, err := client.Do(req)
	if err != nil {
		if isTransientUpstreamError(err) {
			u.discardClient(client)
		}
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if response.StatusCode == http.StatusUnauthorized {
			return nil, tokenInvalidatedError(response)
		}
		return nil, responseError(path, response)
	}
	return response, nil
}

// applyHeaders sets the browser-shaped headers the ChatGPT backend expects.
// Targets outside /backend-api (for example signed content URLs) still need the
// bearer token, so the caller only tunes the target path headers.
func (u *OpenAIBackendAPI) applyHeaders(req *http.Request, path string, targetPath bool) {
	req.Header.Set("Authorization", "Bearer "+u.accessToken)
	req.Header.Set("User-Agent", upstreamUserAgent)
	req.Header.Set("Origin", u.baseURL)
	req.Header.Set("Referer", u.baseURL+"/")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8,en-US;q=0.7")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Pragma", "no-cache")
	req.Header.Set("Priority", "u=1, i")
	req.Header.Set("Sec-Ch-Ua", `"Not-A.Brand";v="99", "Google Chrome";v="157", "Chromium";v="157"`)
	req.Header.Set("Sec-Ch-Ua-Arch", `"x86"`)
	req.Header.Set("Sec-Ch-Ua-Bitness", `"64"`)
	req.Header.Set("Sec-Ch-Ua-Full-Version", `"157.0.8103.51"`)
	req.Header.Set("Sec-Ch-Ua-Full-Version-List", `"Not-A.Brand";v="99.0.0.0", "Google Chrome";v="157.0.8103.51", "Chromium";v="157.0.8103.51"`)
	req.Header.Set("Sec-Ch-Ua-Mobile", "?0")
	req.Header.Set("Sec-Ch-Ua-Model", `""`)
	req.Header.Set("Sec-Ch-Ua-Platform", `"Windows"`)
	req.Header.Set("Sec-Ch-Ua-Platform-Version", `"19.0.0"`)
	req.Header.Set("OAI-Device-Id", u.deviceID)
	req.Header.Set("OAI-DID", u.deviceID)
	req.Header.Set("OAI-Session-Id", u.sessionID)
	req.Header.Set("OAI-Language", "zh-CN")
	req.Header.Set("Originator", "Codex Browser")
	req.Header.Set("X-OpenAI-Web-Frontend", "codex_webview")
	req.Header.Set("X-OpenAI-Codex-Window-Type", "browser")
	req.Header.Set("X-OpenAI-Rate-Limit-Join-Workspace", "1")
	req.Header.Set("X-OpenAI-Rejoin-Pro-CTA", "1")
	if u.accountID != "" {
		req.Header.Set("ChatGPT-Account-ID", u.accountID)
	}
	if u.build != "" {
		req.Header.Set("OAI-Client-Build-Number", u.build)
	}
	if u.version != "" {
		req.Header.Set("OAI-Client-Version", u.version)
	}
	req.Header.Set("X-OAI-MCP-Form-Version", "2")
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if targetPath {
		req.Header.Set("X-OpenAI-Target-Path", strings.Split(path, "?")[0])
		req.Header.Set("X-OpenAI-Target-Route", strings.Split(path, "?")[0])
	}
	if u.sentinel != "" {
		req.Header.Set("OpenAI-Sentinel-Chat-Requirements-Token", u.sentinel)
	}
	if u.proof != "" {
		req.Header.Set("OpenAI-Sentinel-Proof-Token", u.proof)
	}
	if u.turnstile != "" {
		req.Header.Set("OpenAI-Sentinel-Turnstile-Token", u.turnstile)
	}
}

// requestRetry wraps request with retries for transient connection failures.
// Only safe for idempotent calls (GET/PATCH and read-only POSTs) — never use it
// for /backend-api/f/conversation, where a retry could duplicate a turn.
func (u *OpenAIBackendAPI) requestRetry(ctx context.Context, method string, path string, payload any, extra map[string]string) (*http.Response, error) {
	return u.requestRetryBudget(ctx, method, path, payload, extra, u.apiRetry.window)
}

// requestRetryBudget retries transient connection failures until the wall clock
// budget runs out. The upstream link drops in bursts that can outlast a fixed
// attempt count, so long running jobs budget by time instead.
func (u *OpenAIBackendAPI) requestRetryBudget(ctx context.Context, method string, path string, payload any, extra map[string]string, budget time.Duration) (*http.Response, error) {
	var response *http.Response
	policy := u.apiRetry
	policy.window = budget
	policy.stage = "上游请求 " + strings.SplitN(path, "?", 2)[0]
	err := policy.run(ctx, func() error {
		current, err := u.request(ctx, method, path, payload, extra)
		if err != nil {
			return err
		}
		response = current
		return nil
	})
	if err != nil {
		return nil, err
	}
	return response, nil
}

// conversationMessages 返回会话详情中按时间排序的消息。
// 新会话详情可能只返回 mapping（节点树），messages 为空；优先沿 current_node
// 回溯出当前分支，回溯失败时再退回按 create_time 排序的全量节点。
func conversationMessages(detail map[string]any) []map[string]any {
	items, _ := detail["messages"].([]any)
	result := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if message, ok := item.(map[string]any); ok {
			result = append(result, message)
		}
	}
	if len(result) > 0 {
		return result
	}
	mapping, _ := detail["mapping"].(map[string]any)
	current, _ := detail["current_node"].(string)
	branch := make([]map[string]any, 0, len(mapping))
	seen := map[string]bool{}
	for nodeID := current; nodeID != "" && !seen[nodeID]; {
		seen[nodeID] = true
		node, _ := mapping[nodeID].(map[string]any)
		if node == nil {
			break
		}
		if message, ok := node["message"].(map[string]any); ok {
			branch = append(branch, message)
		}
		nodeID, _ = node["parent"].(string)
	}
	for index, total := 0, len(branch); index < total/2; index++ {
		branch[index], branch[total-1-index] = branch[total-1-index], branch[index]
	}
	if len(branch) > 0 {
		return branch
	}
	for _, raw := range mapping {
		node, _ := raw.(map[string]any)
		if message, ok := node["message"].(map[string]any); ok {
			result = append(result, message)
		}
	}
	sort.SliceStable(result, func(i, j int) bool {
		return messageCreateTime(result[i]) < messageCreateTime(result[j])
	})
	return result
}

func messageCreateTime(message map[string]any) float64 {
	switch value := message["create_time"].(type) {
	case float64:
		return value
	case int64:
		return float64(value)
	case json.Number:
		parsed, _ := value.Float64()
		return parsed
	default:
		return 0
	}
}

func inspectConversationDetail(detail map[string]any) PollConversationState {
	messages := conversationMessages(detail)
	state := PollConversationState{
		ImageIDs:     generatedImageIDs(detail),
		MessageCount: len(messages),
	}
	// 仅考察最后一个 user 轮次之后的消息，避免历史轮次文案误触发当前轮次的终止判定。
	turnStart := 0
	for i, message := range messages {
		author, _ := message["author"].(map[string]any)
		if role, _ := author["role"].(string); role == "user" {
			turnStart = i + 1
		}
	}
	var assistantParts []string
	lastAssistantIdx := -1
	lastToolIdx := -1
	for i, message := range messages {
		author, _ := message["author"].(map[string]any)
		role, _ := author["role"].(string)
		status, _ := message["status"].(string)
		if role != "" {
			state.LastRole = role
		}
		if status != "" {
			state.LastStatus = status
		}
		content, _ := message["content"].(map[string]any)
		parts, _ := content["parts"].([]any)
		for _, raw := range parts {
			if part, ok := raw.(map[string]any); ok && part["content_type"] == "image_asset_pointer" {
				state.HasImagePtr = true
			}
		}
		if i < turnStart {
			continue
		}
		recipient, _ := message["recipient"].(string)
		if recipient != "" {
			state.LastRecipient = recipient
		}
		if role == "tool" || (role == "assistant" && recipient != "" && recipient != "all") {
			lastToolIdx = i
			if name, _ := author["name"].(string); name != "" {
				state.LastToolName = name
			} else if recipient != "" && recipient != "all" {
				state.LastToolName = recipient
			}
			if status == "in_progress" {
				state.ToolInProgress = true
			}
			continue
		}
		if role == "assistant" && (recipient == "" || recipient == "all") {
			if status == "in_progress" {
				state.ToolInProgress = true
				continue
			}
			// 仅在消息已完成（或兼容缺少 status 字段的历史格式）时提取终止候选文案。
			if status != "" && !strings.HasPrefix(status, "finished") {
				continue
			}
			for _, raw := range parts {
				if text, ok := raw.(string); ok {
					if trimmed := strings.TrimSpace(text); trimmed != "" {
						assistantParts = append(assistantParts, trimmed)
						lastAssistantIdx = i
					}
				}
			}
		}
	}
	if lastToolIdx > lastAssistantIdx {
		state.ToolInProgress = true
	}
	if !state.ToolInProgress && len(assistantParts) > 0 {
		state.AssistantText = strings.Join(assistantParts, "\n")
	}
	return state
}

func generatedImageIDs(detail map[string]any) []string {
	result := []string{}
	seen := map[string]bool{}
	for _, message := range conversationMessages(detail) {
		author, _ := message["author"].(map[string]any)
		metadata, _ := message["metadata"].(map[string]any)
		name, _ := author["name"].(string)
		if author["role"] != "tool" && metadata["image_gen_async"] != true && !strings.HasPrefix(name, "t2uay3k") && name != "image_gen" {
			continue
		}
		content, _ := message["content"].(map[string]any)
		parts, _ := content["parts"].([]any)
		for _, rawPart := range parts {
			part, _ := rawPart.(map[string]any)
			partMetadata, _ := part["metadata"].(map[string]any)
			if part["content_type"] != "image_asset_pointer" {
				continue
			}
			if partMetadata["generation"] == nil || partMetadata["generation"] == false {
				continue
			}
			pointer, _ := part["asset_pointer"].(string)
			fileID := strings.TrimPrefix(strings.TrimPrefix(pointer, "sediment://"), "file-service://")
			if fileID == "" || seen[fileID] {
				continue
			}
			seen[fileID] = true
			result = append(result, fileID)
		}
	}
	return result
}
