package upstream

import (
	"context"
	"errors"
	"io"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
)

type transferProvider struct {
	prepareProvider
	do        func(*http.Request) (*http.Response, error)
	resources int
}

func (p *transferProvider) TLSClient(_ string, resource bool, _ ...int) (tls_client.HttpClient, error) {
	if resource {
		p.resources++
	}
	return &transferClient{provider: p}, nil
}

type transferClient struct {
	tls_client.HttpClient
	provider *transferProvider
}

func (c *transferClient) Do(req *http.Request) (*http.Response, error) { return c.provider.do(req) }
func (c *transferClient) CloseIdleConnections()                        {}

func transferResponse(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}
}

func transferConfig() *config.Config {
	return &config.Config{Image: config.ImageSettings{
		DownloadURLRetries: 3, DownloadRetries: 3, UploadRetries: 3,
		RetryBaseDelayMS: 700, SignedURLRefreshes: 1, UpstreamRetrySeconds: 15,
	}}
}

func TestDownloadRetriesInterruptedTransfer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var metadata, downloads int
		provider := &transferProvider{do: func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/backend-api/files/download/file1":
				metadata++
				if metadata == 1 {
					return transferResponse(200, `{"download_url":`), nil
				}
				// A brief outage can last longer than the first two retry delays.
				if metadata <= 3 {
					return transferResponse(503, "unavailable"), nil
				}
				return transferResponse(200, `{"download_url":"https://chatgpt.com/content?sig=private"}`), nil
			case "/content":
				downloads++
				switch downloads {
				case 1:
					time.Sleep(65 * time.Second)
					body := io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(io.ErrUnexpectedEOF))
					return &http.Response{StatusCode: 200, Body: io.NopCloser(body)}, nil
				case 2:
					return nil, errors.New("Proxy responded with non 200 code: 502 Bad Gateway")
				}
				return transferResponse(200, "complete"), nil
			default:
				t.Fatalf("unexpected request %s", req.URL.Path)
				return nil, nil
			}
		}}
		var events []string
		client := NewOpenAIBackendAPI("token", "", provider, transferConfig()).WithImageRetries(func(message string) {
			events = append(events, message)
		})
		data, err := client.Download(t.Context(), "conversation", "file1")
		if len(events) != 5 || !strings.Contains(events[3], "unexpected EOF") || !strings.Contains(events[4], "2/3") || strings.Contains(strings.Join(events, ""), "private") {
			t.Fatalf("unexpected retry log: %v", events)
		}
		if err != nil || string(data) != "complete" || metadata != 4 || downloads != 3 || provider.resources != 3 {
			t.Fatalf("data=%q err=%v metadata=%d downloads=%d clients=%d", data, err, metadata, downloads, provider.resources)
		}
	})
}

func TestDownloadRefreshesSignedURLOnce(t *testing.T) {
	var metadata, downloads int
	provider := &transferProvider{do: func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "chatgpt.com" {
			metadata++
			return transferResponse(200, `{"download_url":"https://cdn.example/image"}`), nil
		}
		if req.Header.Get("Authorization") != "" {
			t.Fatal("sent token to external host")
		}
		downloads++
		return transferResponse(403, "expired"), nil
	}}
	client := NewOpenAIBackendAPI("token", "", provider, transferConfig())
	_, err := client.Download(t.Context(), "", "file1")
	var httpErr *UpstreamHTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != 403 || metadata != 2 || downloads != 2 {
		t.Fatalf("err=%v metadata=%d downloads=%d", err, metadata, downloads)
	}
}

func TestUploadRetriesOnlyBlob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var creates, puts, finalizes int
		provider := &transferProvider{do: func(req *http.Request) (*http.Response, error) {
			switch req.Method + " " + req.URL.Path {
			case "POST /backend-api/files":
				creates++
				return transferResponse(200, `{"file_id":"file1","upload_url":"https://cdn.example/blob"}`), nil
			case "PUT /blob":
				puts++
				data, err := io.ReadAll(req.Body)
				if err != nil || string(data) != "image" {
					t.Fatalf("body=%q err=%v", data, err)
				}
				if puts == 1 {
					return transferResponse(502, "gateway"), nil
				}
			case "POST /backend-api/files/file1/uploaded":
				finalizes++
			default:
				t.Fatalf("unexpected request %s", req.URL.Path)
			}
			return transferResponse(200, ""), nil
		}}
		client := NewOpenAIBackendAPI("token", "", provider, transferConfig())
		_, err := client.Upload(t.Context(), []byte("image"), 1, 1, "image/png")
		if err != nil || creates != 1 || puts != 2 || finalizes != 1 {
			t.Fatalf("err=%v creates=%d puts=%d finalizes=%d", err, creates, puts, finalizes)
		}
	})
}

func TestImageTransferStopsOnCancelAndProxyAuthFailure(t *testing.T) {
	for _, code := range []string{"429", "502", "503", "504", "407"} {
		err := errors.New("Proxy responded with non 200 code: " + code)
		for _, input := range []error{err, &url.Error{Op: "Get", Err: err}} {
			if isTransientUpstreamError(input) != (code != "407") {
				t.Fatalf("unexpected retry classification for %v", input)
			}
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls int
	_, err := retryImageTransfer(ctx, retryPolicy{maxRetries: 3, baseDelay: time.Second}, func() (string, error) {
		calls++
		cancel()
		return "", io.ErrUnexpectedEOF
	})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestTransferLimitsAndDelays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, limit := range []int{0, 2, 5} {
			var downloads int
			provider := &transferProvider{do: func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/content" {
					return transferResponse(200, `{"download_url":"https://chatgpt.com/content"}`), nil
				}
				downloads++
				return transferResponse(502, "gateway"), nil
			}}
			cfg := transferConfig()
			cfg.Image.DownloadRetries = limit
			cfg.Image.RetryBaseDelayMS = 125
			client := NewOpenAIBackendAPI("token", "", provider, cfg)
			start := time.Now()
			data, err := client.Download(t.Context(), "", "file")
			wantDelay := time.Duration(limit*(limit+1)/2) * 125 * time.Millisecond
			if data != nil || err == nil || downloads != limit+1 || time.Since(start) != wantDelay {
				t.Fatalf("limit=%d downloads=%d elapsed=%s error=%v", limit, downloads, time.Since(start), err)
			}
		}
	})
}

func TestImageAPIWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, seconds := range []int{0, 1} {
			calls := 0
			provider := &transferProvider{do: func(req *http.Request) (*http.Response, error) {
				calls++
				return transferResponse(503, "unavailable"), nil
			}}
			cfg := transferConfig()
			cfg.Image.UpstreamRetrySeconds = seconds
			client := NewOpenAIBackendAPI("token", "", provider, cfg).WithImageRetries(nil)
			_, err := client.requestRetry(t.Context(), http.MethodGet, "/backend-api/conversations/id", nil, nil)
			if err == nil || calls != 1+seconds {
				t.Fatalf("window=%ds calls=%d err=%v", seconds, calls, err)
			}
		}
	})
}
