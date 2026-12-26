package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	http "github.com/bogdanfinn/fhttp"
)

// ErrTokenInvalidated 表示上游返回 401，访问令牌已失效。
var ErrTokenInvalidated = errors.New("token invalidated")

// ErrImagePollTimeout 表示图片轮询达到超时上限。
var ErrImagePollTimeout = errors.New("ChatGPT 生图超时")

// tokenInvalidatedError 解析上游 401 响应体中的简短错误码（如 token_revoked），
// 并用 %w 包装 ErrTokenInvalidated，保证 errors.Is(err, ErrTokenInvalidated) 始终成立。
func tokenInvalidatedError(response *http.Response) error {
	if response == nil || response.Body == nil {
		return ErrTokenInvalidated
	}
	body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	response.Body.Close()
	if code := extractUnauthorizedCode(body); code != "" {
		return fmt.Errorf("%w (%s)", ErrTokenInvalidated, code)
	}
	return ErrTokenInvalidated
}

func extractUnauthorizedCode(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return ""
	}
	candidates := []any{payload["code"]}
	if errObj, ok := payload["error"].(map[string]any); ok {
		candidates = append([]any{errObj["code"]}, candidates...)
	}
	if detailObj, ok := payload["detail"].(map[string]any); ok {
		candidates = append([]any{detailObj["code"]}, candidates...)
	}
	for _, raw := range candidates {
		code, ok := raw.(string)
		if !ok {
			continue
		}
		code = strings.TrimSpace(code)
		if code == "" || len(code) > 64 {
			continue
		}
		valid := true
		for _, r := range code {
			if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.') {
				valid = false
				break
			}
		}
		if valid {
			return code
		}
	}
	return ""
}

type UpstreamHTTPError struct {
	Context    string
	StatusCode int
	Body       string
	RetryAfter string
}

func (e *UpstreamHTTPError) Error() string {
	return fmt.Sprintf("%s failed: HTTP %d: %s", e.Context, e.StatusCode, e.Body)
}

type CodexStreamError struct {
	Code            string
	Message         string
	ResetsAt        int64
	ResetsInSeconds int
}

func (e *CodexStreamError) Error() string {
	if e.Message != "" {
		return "Codex 图片生成失败: " + e.Message
	}
	if e.Code != "" {
		return "Codex 图片生成失败: " + e.Code
	}
	return "Codex 图片生成失败"
}

func responseError(context string, response *http.Response) error {
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	return &UpstreamHTTPError{
		Context:    context,
		StatusCode: response.StatusCode,
		Body:       string(body),
		RetryAfter: strings.TrimSpace(response.Header.Get("Retry-After")),
	}
}

func isPostGenerationRetrievalContext(ctx string) bool {
	return strings.HasPrefix(ctx, "/backend-api/conversations/") ||
		strings.HasPrefix(ctx, "/backend-api/conversation/") ||
		strings.HasPrefix(ctx, "/backend-api/files/download/") ||
		ctx == "image download"
}

// transientFragments match connection-level failures that are worth retrying.
// The upstream link (especially through a proxy egress) intermittently returns
// EOF / reset; a single retry nearly always succeeds, so these must not fail a
// task outright.
var transientFragments = []string{
	"eof",
	"connection reset",
	"connection refused",
	"connection aborted",
	"broken pipe",
	"i/o timeout",
	"tls handshake",
	"stream error",
	"unexpected eof",
	"no such host",
	"network is unreachable",
	"server closed idle connection",
	"http2: ",
}

// isTransientUpstreamError reports whether retrying the same request is
// likely to succeed.
func isTransientUpstreamError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var httpErr *UpstreamHTTPError
	if errors.As(err, &httpErr) {
		if httpErr.StatusCode == http.StatusTooManyRequests {
			return isPostGenerationRetrievalContext(httpErr.Context)
		}
		return httpErr.StatusCode >= 500
	}
	message := strings.ToLower(err.Error())
	// tls-client reports CONNECT failures as text, sometimes wrapped in a
	// net.Error. Check the status first so proxy authentication failures stop.
	if _, status, ok := strings.Cut(message, "proxy responded with non 200 code: "); ok {
		code, _, _ := strings.Cut(status, " ")
		return code == "429" || code == "502" || code == "503" || code == "504"
	}
	if strings.Contains(message, "proxyconnect") {
		return !strings.Contains(message, "proxy authentication required") && !strings.Contains(message, "407")
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	for _, fragment := range transientFragments {
		if strings.Contains(message, fragment) {
			return true
		}
	}
	return false
}
