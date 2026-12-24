package main

import (
	"context"
	"encoding/base64"
	"path/filepath"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/repository"
)

func TestParseAndImportV1Accounts(t *testing.T) {
	claims := base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/profile":{"email":"JWTUser@Example.com"}}`))
	jwtToken := "hdr." + claims + ".sig"

	raw := []byte(`[
		{"access_token":"tok-1","refresh_token":"rt-1","email":"Alice@Example.com","type":"Plus","export_type":"codex","status":"限流","quota":50,"remaining":0},
		{"access_token":"` + jwtToken + `","type":"Free","status":"正常","quota":20},
		{"access_token":"","email":"empty@example.com"},
		{"access_token":"tok-no-email"}
	]`)

	accounts, skipped, err := parseV1Accounts(raw, time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("parseV1Accounts error: %v", err)
	}
	if skipped != 2 {
		t.Fatalf("skipped = %d, want 2", skipped)
	}
	if len(accounts) != 2 {
		t.Fatalf("len(accounts) = %d, want 2", len(accounts))
	}
	if *accounts[0].Email != "alice@example.com" || accounts[0].Type != "plus" || !accounts[0].IsCodex || accounts[0].Status != "正常" || accounts[0].Remaining != 0 {
		t.Fatalf("unexpected first account: %+v", accounts[0])
	}
	if *accounts[1].Email != "jwtuser@example.com" || accounts[1].Type != "free" || accounts[1].Remaining != 20 {
		t.Fatalf("unexpected second account: %+v", accounts[1])
	}

	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "v2.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	added, updated, existingSkipped, err := importV1Accounts(context.Background(), repo, accounts, false)
	if err != nil {
		t.Fatal(err)
	}
	if added != 2 || updated != 0 || existingSkipped != 0 {
		t.Fatalf("first import = (%d,%d,%d), want (2,0,0)", added, updated, existingSkipped)
	}

	// 模拟 Go v2 运行后刷新了 alice 的 token 和代理，再次默认迁移必须跳过而不覆盖
	aliceFresh, err := repo.AccountByEmail(context.Background(), "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	aliceFresh.AccessToken = "tok-fresh-v2"
	aliceFresh.RefreshToken = "rt-fresh-v2"
	aliceFresh.Proxy = "http://fresh-proxy:8080"
	if _, _, err := repo.SaveAccounts(context.Background(), []repository.Account{aliceFresh}); err != nil {
		t.Fatal(err)
	}

	added, updated, existingSkipped, err = importV1Accounts(context.Background(), repo, accounts, false)
	if err != nil {
		t.Fatal(err)
	}
	if added != 0 || updated != 0 || existingSkipped != 2 {
		t.Fatalf("second default import = (%d,%d,%d), want (0,0,2)", added, updated, existingSkipped)
	}
	afterDefault, err := repo.AccountByEmail(context.Background(), "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if afterDefault.AccessToken != "tok-fresh-v2" || afterDefault.RefreshToken != "rt-fresh-v2" || afterDefault.Proxy != "http://fresh-proxy:8080" {
		t.Fatalf("default re-import overwrote Go refreshed credentials: %+v", afterDefault)
	}

	// 显式开启 -overwrite 时更新 token，但保留旧记录中未提供（为空）的 Proxy 字段
	added, updated, existingSkipped, err = importV1Accounts(context.Background(), repo, accounts, true)
	if err != nil {
		t.Fatal(err)
	}
	if added != 0 || updated != 2 || existingSkipped != 0 {
		t.Fatalf("overwrite import = (%d,%d,%d), want (0,2,0)", added, updated, existingSkipped)
	}
	afterOverwrite, err := repo.AccountByEmail(context.Background(), "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if afterOverwrite.AccessToken != "tok-1" || afterOverwrite.Proxy != "http://fresh-proxy:8080" {
		t.Fatalf("overwrite should update token and preserve non-empty existing proxy, got %+v", afterOverwrite)
	}
}
