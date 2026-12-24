package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestImageRetrySettings(t *testing.T) {
	t.Setenv("CHATGPT2API_AUTH_KEY", "test-key")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("image:\n  retention_days: 7\n"), 0600); err != nil {
		t.Fatal(err)
	}
	load := func() *Config {
		t.Helper()
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	cfg := load()
	settings := []struct {
		key                    string
		defaultValue, min, max int
	}{
		{"image_download_retries", 3, 0, 10},
		{"image_upload_retries", 3, 0, 10},
		{"image_download_url_retries", 3, 0, 10},
		{"image_signed_url_refreshes", 1, 0, 5},
		{"image_upstream_retry_seconds", 15, 0, 120},
		{"image_retry_base_delay_ms", 700, 1, 10000},
		{"image_max_account_attempts", 10, 1, 100},
	}
	defaults := cfg.ImageSnapshot()
	public := cfg.Public()
	for _, setting := range settings {
		if got := public[setting.key]; got != setting.defaultValue {
			t.Fatalf("%s = %v, want %d", setting.key, got, setting.defaultValue)
		}
	}
	if _, err := cfg.Update(map[string]any{"base_url": "https://example.org"}); err != nil {
		t.Fatal(err)
	}
	if got := cfg.ImageSnapshot(); got != defaults || got.AccountRetries != 2 || got.RetentionDays != 7 {
		t.Fatalf("unexpected image settings: %+v", got)
	}
	for _, upper := range []bool{false, true} {
		values := map[string]any{"image_account_retries": 0}
		for _, setting := range settings {
			value := setting.min
			if upper {
				value = setting.max
			}
			values[setting.key] = float64(value)
		}
		updated, err := cfg.Update(values)
		if err != nil {
			t.Fatal(err)
		}
		cfg = load()
		reloaded := cfg.Public()
		for _, setting := range settings {
			want := int(values[setting.key].(float64))
			if updated[setting.key] != want || reloaded[setting.key] != want {
				t.Fatalf("%s: update=%v reload=%v want=%d", setting.key, updated[setting.key], reloaded[setting.key], want)
			}
		}
		if cfg.ImageSnapshot().AccountRetries != 0 {
			t.Fatal("lost explicit account_retries: 0")
		}
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := cfg.Public()
	for _, setting := range settings {
		for _, invalid := range []any{setting.min - 1, setting.max + 1, 1.5, nil, "bad"} {
			if _, err := cfg.Update(map[string]any{setting.key: invalid, "base_url": "invalid", "image_retention_days": 88}); err == nil {
				t.Fatalf("accepted %s=%v", setting.key, invalid)
			}
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || string(before) != string(after) || !reflect.DeepEqual(want, cfg.Public()) {
		t.Fatalf("failed update changed configuration: %v", err)
	}
	if _, err := cfg.Update(map[string]any{"global_system_prompt": "ok"}); err != nil {
		t.Fatal(err)
	}
	if load().ImageSnapshot().RetentionDays != 7 {
		t.Fatal("rejected update leaked into next save")
	}
}

func TestValidateBind(t *testing.T) {
	for _, value := range []string{"127.0.0.1", "0.0.0.0", "::1", "::", "fe80::1%eth0", "localhost"} {
		if err := validateBind(value); err != nil {
			t.Errorf("validateBind(%q) = %v", value, err)
		}
	}
	for _, value := range []string{"127.0.0.1:8080", "localhost:3000", "[::1]", "1.2.3.4/24", "127.0.0.1 192.168.1.1"} {
		if err := validateBind(value); err == nil {
			t.Errorf("validateBind(%q) = nil, want error", value)
		}
	}
}

func TestLoadBind(t *testing.T) {
	t.Setenv("CHATGPT2API_AUTH_KEY", "test-key")
	t.Setenv("PORT", "3999")
	path := filepath.Join(t.TempDir(), "config.yaml")

	t.Setenv("BIND_ADDR", " 127.0.0.1 ")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Bind != "127.0.0.1" || cfg.Port != "3999" {
		t.Fatalf("Bind = %q, Port = %q", cfg.Bind, cfg.Port)
	}

	t.Setenv("BIND_ADDR", "127.0.0.1:8080")
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "PORT") {
		t.Fatalf("Load error = %v, want hint about PORT", err)
	}
}
