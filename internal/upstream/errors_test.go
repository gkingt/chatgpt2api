package upstream

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

func TestTokenInvalidatedErrorExtractsCode(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "openai error.code token_revoked",
			body: `{"error":{"message":"Encountered invalidated oauth token for user, failing request","code":"token_revoked"},"status":401}`,
			want: "token invalidated (token_revoked)",
		},
		{
			name: "detail.code account_deactivated",
			body: `{"detail":{"code":"account_deactivated"}}`,
			want: "token invalidated (account_deactivated)",
		},
		{
			name: "top level code",
			body: `{"code":"session_expired"}`,
			want: "token invalidated (session_expired)",
		},
		{
			name: "plain text fallback",
			body: `Unauthorized`,
			want: "token invalidated",
		},
		{
			name: "unsafe code ignored",
			body: `{"error":{"code":"bad code with spaces"}}`,
			want: "token invalidated",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{
				StatusCode: http.StatusUnauthorized,
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}
			err := tokenInvalidatedError(resp)
			if !errors.Is(err, ErrTokenInvalidated) {
				t.Fatalf("errors.Is(%v, ErrTokenInvalidated) = false, want true", err)
			}
			if err.Error() != tc.want {
				t.Fatalf("err = %q, want %q", err.Error(), tc.want)
			}
		})
	}
}

func TestInspectConversationDetailExtractsAssistantTextAndIgnoresToolPrompt(t *testing.T) {
	detail := map[string]any{
		"messages": []any{
			map[string]any{
				"author":    map[string]any{"role": "assistant"},
				"recipient": "dalle.text2im",
				"status":    "finished_successfully",
				"content":   map[string]any{"parts": []any{`{"prompt":"内容政策测试"}`}},
			},
			map[string]any{
				"author":    map[string]any{"role": "assistant"},
				"recipient": "all",
				"status":    "finished_successfully",
				"content":   map[string]any{"parts": []any{"抱歉，我暂时无法创建图像，因为该请求违反了我们的内容政策。"}},
			},
		},
	}
	state := inspectConversationDetail(detail)
	if state.MessageCount != 2 || state.LastRole != "assistant" || state.LastStatus != "finished_successfully" {
		t.Fatalf("unexpected state summary: %+v", state)
	}
	if strings.Contains(state.AssistantText, "内容政策测试") {
		t.Fatalf("tool prompt must not be collected into AssistantText: %q", state.AssistantText)
	}
	if !strings.Contains(state.AssistantText, "违反了我们的内容政策") {
		t.Fatalf("expected assistant refusal text, got %q", state.AssistantText)
	}
}

func TestConversationDoesNotFallbackOnDeadlineExceeded(t *testing.T) {
	var paths []string
	provider := &transferProvider{
		do: func(req *http.Request) (*http.Response, error) {
			paths = append(paths, req.URL.Path)
			<-req.Context().Done()
			return nil, req.Context().Err()
		},
	}
	api := NewOpenAIBackendAPI("tok", "", provider, transferConfig())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := api.Conversation(ctx, "cid-timeout")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	for _, p := range paths {
		if strings.HasPrefix(p, "/backend-api/conversation/") {
			t.Fatalf("must NOT call fallback singular /conversation/ after DeadlineExceeded: paths=%v", paths)
		}
	}
}
