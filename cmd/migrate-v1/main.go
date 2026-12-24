package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/basketikun/chatgpt2api/internal/repository"
)

type v1Account struct {
	AccessToken   string `json:"access_token"`
	AccessTokenCC string `json:"accessToken"`
	RefreshToken  string `json:"refresh_token"`
	IDToken       string `json:"id_token"`
	Email         string `json:"email"`
	UserID        string `json:"user_id"`
	AccountID     string `json:"account_id"`
	Type          string `json:"type"`
	SourceType    string `json:"source_type"`
	ExportType    string `json:"export_type"`
	IsCodex       bool   `json:"is_codex"`
	Status        string `json:"status"`
	Quota         int    `json:"quota"`
	Remaining     *int   `json:"remaining"`
	Proxy         string `json:"proxy"`
	CreatedAt     string `json:"created_at"`
}

func main() {
	defaultDB := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if defaultDB == "" {
		defaultDB = "sqlite:///" + filepath.Join("data", "chatgpt2api.db")
	}
	source := flag.String("source", filepath.Join("data", "accounts.json"), "旧版 v1.5.0 accounts.json 路径")
	dbURL := flag.String("db", defaultDB, "目标 Go v2 DATABASE_URL（支持 sqlite:///、postgres://、mysql://）")
	dryRun := flag.Bool("dry-run", false, "仅解析并预览统计，不写入目标数据库")
	overwrite := flag.Bool("overwrite", false, "已存在同邮箱账号时是否用旧版数据覆盖更新（默认跳过以防覆盖 Go 已刷新的新凭据）")
	flag.Parse()

	raw, err := os.ReadFile(*source)
	if err != nil {
		log.Fatalf("读取旧版账号文件失败 (%s): %v", *source, err)
	}
	accounts, skipped, err := parseV1Accounts(raw, time.Now().UTC())
	if err != nil {
		log.Fatalf("解析旧版账号文件失败: %v", err)
	}
	fmt.Printf("解析完成: 有效账号=%d, 跳过=%d\n", len(accounts), skipped)
	if *dryRun || len(accounts) == 0 {
		return
	}
	repo, err := repository.Open(*dbURL)
	if err != nil {
		log.Fatalf("连接目标数据库失败: %v", err)
	}
	defer repo.Close()

	added, updated, existingSkipped, err := importV1Accounts(context.Background(), repo, accounts, *overwrite)
	if err != nil {
		log.Fatalf("导入账号失败: %v", err)
	}
	fmt.Printf("迁移完成: 新增=%d, 更新=%d, 已存在跳过=%d, 无效跳过=%d\n", added, updated, existingSkipped, skipped)
}

func importV1Accounts(ctx context.Context, repo *repository.Repository, accounts []repository.Account, overwrite bool) (int, int, int, error) {
	toSave := make([]repository.Account, 0, len(accounts))
	existingSkipped := 0
	for _, item := range accounts {
		if item.Email == nil || strings.TrimSpace(*item.Email) == "" {
			continue
		}
		current, err := repo.AccountByEmail(ctx, *item.Email)
		if err == nil {
			if !overwrite {
				existingSkipped++
				continue
			}
			item = mergeOverwriteAccount(current, item)
		} else if !errors.Is(err, repository.ErrNotFound) {
			return 0, 0, existingSkipped, err
		}
		toSave = append(toSave, item)
	}
	if len(toSave) == 0 {
		return 0, 0, existingSkipped, nil
	}
	added, updated, err := repo.SaveAccounts(ctx, toSave)
	return added, updated, existingSkipped, err
}

func mergeOverwriteAccount(current repository.Account, incoming repository.Account) repository.Account {
	merged := incoming
	if merged.RefreshToken == "" {
		merged.RefreshToken = current.RefreshToken
	}
	if merged.IDToken == "" {
		merged.IDToken = current.IDToken
	}
	if merged.UserID == nil {
		merged.UserID = current.UserID
	}
	if merged.AccountID == "" {
		merged.AccountID = current.AccountID
	}
	if merged.Proxy == "" {
		merged.Proxy = current.Proxy
	}
	if merged.LastRefreshAt == nil {
		merged.LastRefreshAt = current.LastRefreshAt
	}
	if merged.LastError == nil {
		merged.LastError = current.LastError
	}
	if merged.LastUsedAt == nil {
		merged.LastUsedAt = current.LastUsedAt
	}
	return merged
}

func parseV1Accounts(raw []byte, now time.Time) ([]repository.Account, int, error) {
	var items []v1Account
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, 0, err
	}
	nowStr := now.UTC().Format(time.RFC3339)
	dedup := make(map[string]repository.Account, len(items))
	order := make([]string, 0, len(items))
	skipped := 0

	for _, item := range items {
		token := strings.TrimSpace(item.AccessToken)
		if token == "" {
			token = strings.TrimSpace(item.AccessTokenCC)
		}
		if token == "" {
			skipped++
			continue
		}
		email := strings.ToLower(strings.TrimSpace(item.Email))
		if email == "" {
			email = extractEmailFromJWT(token)
		}
		if email == "" {
			skipped++
			continue
		}
		accountType := strings.ToLower(strings.TrimSpace(item.Type))
		if accountType == "" {
			accountType = "free"
		}
		status := strings.TrimSpace(item.Status)
		if status == "" || status == "限流" {
			status = "正常"
		}
		createdAt := strings.TrimSpace(item.CreatedAt)
		if createdAt == "" {
			createdAt = nowStr
		}
		emailCopy := email
		var userID *string
		if uid := strings.TrimSpace(item.UserID); uid != "" {
			userID = &uid
		}
		remaining := item.Quota
		if item.Remaining != nil {
			remaining = *item.Remaining
		}
		isCodex := item.IsCodex ||
			strings.EqualFold(strings.TrimSpace(item.SourceType), "codex") ||
			strings.EqualFold(strings.TrimSpace(item.ExportType), "codex")
		converted := repository.Account{
			AccessToken:  token,
			RefreshToken: strings.TrimSpace(item.RefreshToken),
			IDToken:      strings.TrimSpace(item.IDToken),
			Email:        &emailCopy,
			UserID:       userID,
			AccountID:    strings.TrimSpace(item.AccountID),
			Type:         accountType,
			IsCodex:      isCodex,
			Status:       status,
			Quota:        item.Quota,
			Remaining:    remaining,
			Proxy:        strings.TrimSpace(item.Proxy),
			CreatedAt:    createdAt,
		}
		if _, exists := dedup[email]; !exists {
			order = append(order, email)
		}
		dedup[email] = converted
	}

	result := make([]repository.Account, 0, len(order))
	for _, email := range order {
		result = append(result, dedup[email])
	}
	return result, skipped, nil
}

func extractEmailFromJWT(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	if profile, ok := claims["https://api.openai.com/profile"].(map[string]any); ok {
		if email, ok := profile["email"].(string); ok && strings.TrimSpace(email) != "" {
			return strings.ToLower(strings.TrimSpace(email))
		}
	}
	if email, ok := claims["email"].(string); ok {
		return strings.ToLower(strings.TrimSpace(email))
	}
	return ""
}
