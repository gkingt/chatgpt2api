package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/basketikun/chatgpt2api/internal/repository"
	chatgpt "github.com/basketikun/chatgpt2api/internal/upstream"
)

const (
	codexClientID               = "app_EMoamEEZ73f0CkXaXp7hrann"
	scheduledProbeLimit         = 3
	scheduledProbeCooldown      = 30 * time.Minute
	scheduledProbeRetryCooldown = 5 * time.Minute
	scheduledProbeMinAge        = 2 * time.Minute
)

type emailLockEntry struct {
	sem  chan struct{}
	refs int
}

type AccountService struct {
	repo           *repository.Repository
	proxy          *ProxyService
	backendBaseURL string
	oauthBaseURL   string
	locksMu        sync.Mutex
	locks          map[string]*emailLockEntry
	probeMu        sync.Mutex
	probeNextAt    map[int64]time.Time
	probeLastAt    map[int64]time.Time
}

func NewAccountService(repo *repository.Repository, proxy *ProxyService) *AccountService {
	return &AccountService{
		repo:        repo,
		proxy:       proxy,
		locks:       map[string]*emailLockEntry{},
		probeNextAt: map[int64]time.Time{},
		probeLastAt: map[int64]time.Time{},
	}
}

// WithUpstreamBaseURLs 允许在测试中覆盖 ChatGPT 后端与 OAuth 刷新服务地址。
func (s *AccountService) WithUpstreamBaseURLs(backendBaseURL string, oauthBaseURL string) *AccountService {
	s.backendBaseURL = strings.TrimRight(strings.TrimSpace(backendBaseURL), "/")
	s.oauthBaseURL = strings.TrimRight(strings.TrimSpace(oauthBaseURL), "/")
	return s
}

func (s *AccountService) acquireEmailLock(ctx context.Context, email string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := strings.ToLower(strings.TrimSpace(email))
	s.locksMu.Lock()
	if s.locks == nil {
		s.locks = map[string]*emailLockEntry{}
	}
	entry, ok := s.locks[key]
	if !ok {
		entry = &emailLockEntry{sem: make(chan struct{}, 1)}
		s.locks[key] = entry
	}
	entry.refs++
	s.locksMu.Unlock()

	releaseRef := func() {
		s.locksMu.Lock()
		entry.refs--
		if entry.refs == 0 && s.locks[key] == entry {
			delete(s.locks, key)
		}
		s.locksMu.Unlock()
	}

	select {
	case entry.sem <- struct{}{}:
		return func() {
			<-entry.sem
			releaseRef()
		}, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

func (s *AccountService) DailyLimit() int {
	if s.proxy == nil || s.proxy.config == nil || s.proxy.config.Image.AccountDailyLimit <= 0 {
		return 0
	}
	return s.proxy.config.Image.AccountDailyLimit
}

func (s *AccountService) List(ctx context.Context, page int, pageSize int, query string, accountType string, status string) ([]repository.Account, int64, []string, error) {
	return s.repo.AccountPageWithLimit(ctx, page, pageSize, query, accountType, status, s.DailyLimit(), time.Now().UTC())
}

func (s *AccountService) Add(ctx context.Context, items []repository.Account) (int, int, int, []map[string]string, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	deduped := make(map[string]repository.Account, len(items))
	for _, item := range items {
		if err := applyTokenClaims(&item); err != nil {
			return 0, 0, 0, nil, err
		}
		current, err := s.repo.AccountByEmail(ctx, *item.Email)
		if err == nil {
			item = mergeImportedAccount(current, item)
		} else if !errors.Is(err, repository.ErrNotFound) {
			return 0, 0, 0, nil, err
		}
		if item.CreatedAt == "" {
			item.CreatedAt = now
		}
		if item.Status == "" || item.Status == "限流" {
			item.Status = "正常"
		}
		deduped[*item.Email] = item
	}
	batch := make([]repository.Account, 0, len(deduped))
	for _, item := range deduped {
		batch = append(batch, item)
	}
	added, updated, err := s.repo.SaveAccounts(ctx, batch)
	if err != nil {
		return 0, 0, 0, nil, err
	}
	refreshed, refreshErrors := s.Refresh(ctx, itemTokens(batch))
	return added, updated, refreshed, refreshErrors, nil
}

func (s *AccountService) Delete(ctx context.Context, tokens []string) (int64, error) {
	emails := make([]string, 0, len(tokens))
	for _, token := range tokens {
		emails = append(emails, tokenEmail(token))
	}
	return s.repo.DeleteAccounts(ctx, emails)
}

func (s *AccountService) Update(ctx context.Context, token string, values map[string]any) (repository.Account, error) {
	if status, ok := values["status"].(string); ok && status == "限流" {
		return repository.Account{}, errors.New("限流由上游反馈自动管理，手动状态仅支持 正常 / 异常 / 禁用")
	}
	if value, ok := values["quota"].(int); ok {
		if value < 0 {
			return repository.Account{}, errors.New("额度不能为负数")
		}
		values["remaining"] = value
	}
	return s.repo.UpdateAccount(ctx, tokenEmail(token), values)
}

func (s *AccountService) ClearCooldown(ctx context.Context, token string) (repository.Account, error) {
	return s.repo.ClearAccountCooldown(ctx, tokenEmail(token))
}

func (s *AccountService) Summary(ctx context.Context) (map[string]int64, error) {
	result, err := s.repo.AccountSummaryWithLimit(ctx, s.DailyLimit(), time.Now().UTC())
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *AccountService) Account(ctx context.Context, token string) (repository.Account, error) {
	return s.repo.AccountByEmail(ctx, tokenEmail(token))
}

func (s *AccountService) MarkTextUsed(ctx context.Context, token string) error {
	err := s.repo.TouchAccount(ctx, tokenEmail(token), time.Now().UTC().Format(time.RFC3339))
	if errors.Is(err, repository.ErrNotFound) {
		return nil
	}
	return err
}

func (s *AccountService) TextTokenForModel(ctx context.Context, excluded map[string]bool, accountTypes map[string]bool, model string) (string, error) {
	var types []string
	if accountTypes != nil {
		types = make([]string, 0, len(accountTypes))
		for accountType, allowed := range accountTypes {
			if allowed {
				types = append(types, accountType)
			}
		}
		if len(types) == 0 {
			return "", fmt.Errorf("模型 %s 没有可用的账号类型", model)
		}
	}
	excludedEmails := make([]string, 0, len(excluded))
	for token := range excluded {
		excludedEmails = append(excludedEmails, tokenEmail(token))
	}
	item, err := s.repo.NextTextAccount(ctx, types, excludedEmails)
	if errors.Is(err, repository.ErrNotFound) {
		return "", fmt.Errorf("model %q is not available to any active account", model)
	}
	if err != nil {
		return "", err
	}
	token, _, _ := s.refreshTokenForEmail(ctx, *item.Email, "", false, 24*time.Hour)
	if token != "" {
		return token, nil
	}
	return item.AccessToken, nil
}

func (s *AccountService) RefreshToken(ctx context.Context, token string, force bool) (string, error) {
	email := tokenEmail(token)
	if email == "" {
		return "", repository.ErrNotFound
	}
	failedToken := ""
	if force {
		failedToken = token
	}
	next, _, err := s.refreshTokenForEmail(ctx, email, failedToken, force, 24*time.Hour)
	if next != "" {
		return next, nil
	}
	return token, err
}

func (s *AccountService) RefreshTokenAfter401(ctx context.Context, lease repository.ImageLease) (string, bool, error) {
	if lease.Email == "" {
		return "", true, errors.New("账号缺少邮箱信息")
	}
	return s.refreshTokenForEmail(ctx, lease.Email, lease.AccessToken, true, 0)
}

func (s *AccountService) RefreshQuota(ctx context.Context, token string) (repository.Account, error) {
	return s.remoteInfo(ctx, token)
}

// QueryMemory 查询指定账号在 ChatGPT 官网的记忆开关状态。
func (s *AccountService) QueryMemory(ctx context.Context, token string) (chatgpt.MemorySettings, repository.Account, error) {
	var settings chatgpt.MemorySettings
	item, err := s.withAccountBackend(ctx, token, func(client *chatgpt.OpenAIBackendAPI) error {
		var callErr error
		settings, callErr = client.MemorySettings(ctx)
		return callErr
	})
	return settings, item, err
}

// SetMemoryEnabled 开启或关闭指定账号在 ChatGPT 官网的记忆开关，并回读确认真实状态。
func (s *AccountService) SetMemoryEnabled(ctx context.Context, token string, enabled bool) (chatgpt.MemorySettings, repository.Account, error) {
	var settings chatgpt.MemorySettings
	item, err := s.withAccountBackend(ctx, token, func(client *chatgpt.OpenAIBackendAPI) error {
		if err := client.SetMemoryEnabled(ctx, enabled); err != nil {
			return err
		}
		var readErr error
		settings, readErr = client.MemorySettings(ctx)
		if readErr != nil {
			return fmt.Errorf("回读记忆状态失败: %w", readErr)
		}
		return nil
	})
	return settings, item, err
}

// ClearConversations 清空指定账号在 ChatGPT 官网的全部历史聊天记录。
func (s *AccountService) ClearConversations(ctx context.Context, token string) (repository.Account, error) {
	return s.withAccountBackend(ctx, token, func(client *chatgpt.OpenAIBackendAPI) error {
		return client.ClearConversations(ctx)
	})
}

func (s *AccountService) RecordTextError(ctx context.Context, token string, err error) {
	s.recordRefreshError(ctx, token, err.Error())
}

func (s *AccountService) ImageCapacity(ctx context.Context, routes []string, plans []string, needUpload bool) (int, error) {
	now := time.Now().UTC()
	filter := repository.ImageSelectFilter{
		Routes:     routes,
		Plans:      plans,
		NeedUpload: needUpload,
		DailyLimit: s.DailyLimit(),
		NowUnix:    now.Unix(),
		Today:      repository.ShanghaiDay(now),
	}
	return s.repo.ImageCapacity(ctx, filter, max(1, s.proxy.config.Image.AccountConcurrency))
}

func (s *AccountService) EarliestImageRecovery(ctx context.Context, routes []string, plans []string, needUpload bool) (int64, error) {
	now := time.Now().UTC()
	filter := repository.ImageSelectFilter{
		Routes:     routes,
		Plans:      plans,
		NeedUpload: needUpload,
		DailyLimit: s.DailyLimit(),
		NowUnix:    now.Unix(),
		Today:      repository.ShanghaiDay(now),
	}
	return s.repo.EarliestImageRecovery(ctx, filter)
}

// AcquireImageLease 按动态冷却、上传限流与单并发探活规则原子抢占一个生图账号租约；
// 正常路径零网络 preflight，仅在本地 JWT exp <= 5 分钟临期时按需串行续期。
func (s *AccountService) AcquireImageLease(ctx context.Context, routes []string, plans []string, needUpload bool, excludedIDs []int64) (repository.ImageLease, error) {
	const maxWaitTicks = 15
	concurrency := max(1, s.proxy.config.Image.AccountConcurrency)
	dailyLimit := s.DailyLimit()

	for waits := 0; ; {
		now := time.Now().UTC()
		filter := repository.ImageSelectFilter{
			Routes:      routes,
			Plans:       plans,
			NeedUpload:  needUpload,
			DailyLimit:  dailyLimit,
			NowUnix:     now.Unix(),
			Today:       repository.ShanghaiDay(now),
			ExcludedIDs: excludedIDs,
		}
		lease, acquired, err := s.repo.AcquireImageAccount(ctx, filter, concurrency)
		if err != nil {
			return repository.ImageLease{}, err
		}
		if acquired {
			if tokenExpiresWithin(lease.AccessToken, 5*time.Minute) {
				if next, _, refreshErr := s.refreshTokenForEmail(ctx, lease.Email, "", false, 5*time.Minute); refreshErr == nil && next != "" && next != lease.AccessToken {
					lease.AccessToken = next
					if updated, err := s.repo.AccountByID(ctx, lease.AccountID); err == nil {
						lease.AccountIDHeader = updated.AccountID
						lease.Type = updated.Type
					}
				}
			}
			return lease, nil
		}

		available, err := s.repo.ImageAccountAvailable(ctx, filter)
		if err != nil {
			return repository.ImageLease{}, err
		}
		if !available {
			authFilter := repository.ImageSelectFilter{
				Routes:     routes,
				Plans:      plans,
				NeedUpload: needUpload,
				DailyLimit: dailyLimit,
				NowUnix:    now.Unix(),
				Today:      repository.ShanghaiDay(now),
			}
			if authFilter.HasRestriction() {
				hasAuthorized, err := s.repo.HasAuthorizedImageAccount(ctx, authFilter)
				if err != nil {
					return repository.ImageLease{}, err
				}
				if !hasAuthorized {
					return repository.ImageLease{}, &ImageError{
						Err:    errors.New("no available image account for authorized plans/routes"),
						Status: http.StatusForbidden,
						Type:   "permission_error",
						Code:   "no_authorized_image_account",
					}
				}
			}
			retryAfter, _ := s.repo.EarliestImageRecovery(ctx, authFilter)
			msg := "no available image quota"
			if retryAfter > 0 {
				msg = fmt.Sprintf("no available image quota (earliest account recovers in %ds)", retryAfter)
			}
			return repository.ImageLease{}, &ImageError{
				Err:        errors.New(msg),
				Status:     http.StatusTooManyRequests,
				Type:       "insufficient_quota",
				Code:       "insufficient_quota",
				RetryAfter: int(retryAfter),
			}
		}

		waits++
		if waits > maxWaitTicks {
			return repository.ImageLease{}, &ImageError{
				Err:        errors.New("all image accounts are currently busy"),
				Status:     http.StatusTooManyRequests,
				Type:       "rate_limit_error",
				Code:       "rate_limit_exceeded",
				RetryAfter: 5,
			}
		}
		select {
		case <-ctx.Done():
			return repository.ImageLease{}, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (s *AccountService) FinishImageLease(ctx context.Context, lease repository.ImageLease, outcome repository.ImageOutcome) {
	if _, err := s.repo.FinishImageLease(context.WithoutCancel(ctx), lease, outcome); err != nil {
		log.Printf("图片账号租约结算失败 (account=%s kind=%d): %v", lease.Email, outcome.Kind, err)
	}
}

func (s *AccountService) Refresh(ctx context.Context, tokens []string) (int, []map[string]string) {
	refreshed, failures := 0, []map[string]string{}
	var mu sync.Mutex
	var wait sync.WaitGroup
	slots := make(chan struct{}, 8)
	for _, token := range tokens {
		slots <- struct{}{}
		wait.Add(1)
		go func(token string) {
			defer wait.Done()
			defer func() { <-slots }()
			item, err := s.remoteInfo(ctx, token)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failures = append(failures, map[string]string{"token": tokenID(token), "error": err.Error()})
			} else if item.AccessToken != "" {
				refreshed++
			}
		}(token)
	}
	wait.Wait()
	return refreshed, failures
}

func (s *AccountService) RefreshAll(ctx context.Context) (int, []map[string]string, error) {
	items, err := s.repo.Accounts(ctx)
	if err != nil {
		return 0, nil, err
	}
	refreshed, failures := s.Refresh(ctx, itemTokens(items))
	return refreshed, failures, nil
}

// RefreshScheduled 后台低噪音保活：只做 OAuth RT 临期续期、3 天保活与低频套餐类型补齐，
// 不再每 5 分钟对全池空刷已失真的 /backend-api/conversation/init。
func (s *AccountService) RefreshScheduled(ctx context.Context) error {
	items, err := s.repo.Accounts(ctx)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	expiring := []repository.Account{}
	keepalive := []repository.Account{}
	planSync := []repository.Account{}
	expiringEmails := map[string]bool{}
	for _, item := range items {
		if item.Email == nil || item.Status == "禁用" {
			continue
		}
		if item.RefreshToken != "" && tokenExpiresWithin(item.AccessToken, 24*time.Hour) {
			expiring = append(expiring, item)
			expiringEmails[*item.Email] = true
		} else if item.RefreshToken != "" && refreshKeepaliveDue(item, now) {
			keepalive = append(keepalive, item)
		}
		if item.Status == "正常" && item.Type == "free" {
			planSync = append(planSync, item)
		}
	}
	for _, item := range expiring {
		_, _, _ = s.refreshTokenForEmail(ctx, *item.Email, "", false, 24*time.Hour)
	}
	sort.Slice(keepalive, func(i, j int) bool {
		return refreshKeepaliveAnchor(keepalive[i]).Before(refreshKeepaliveAnchor(keepalive[j]))
	})
	count := 0
	for _, item := range keepalive {
		if count == 3 {
			break
		}
		if expiringEmails[*item.Email] {
			continue
		}
		_, _, _ = s.refreshTokenForEmail(ctx, *item.Email, "", true, 0)
		count++
	}
	// 每轮最多同步 1 个标记为 free 的正常号，自动修正升级 Plus 后旧 JWT 遗留的套餐标签（非致命）。
	if len(planSync) > 0 {
		item := planSync[0]
		planClient := s.newBackendAPI(item, item.AccessToken)
		plan, acctID, err := planClient.AccountPlan(ctx)
		planClient.Close()
		if err == nil && plan != "" && (plan != item.Type || (acctID != "" && item.AccountID == "")) {
			_, _ = s.repo.RecordAccountHealthCheck(ctx, item.ID, plan, acctID, 0, "")
		}
	}
	s.probeUnverifiedAccounts(ctx, items, now)
	return nil
}

// probeUnverifiedAccounts 每轮低噪音抽检少量从未成功过的正常账号，
// 按「从未探测 / 最久未探测」公平轮转并在锁内原子预占名额，
// 及时清理注册后即被上游吊销（token_revoked）的死号，避免它们虚占额度或造成队列饥饿。
func (s *AccountService) probeUnverifiedAccounts(ctx context.Context, items []repository.Account, now time.Time) {
	liveIDs := make(map[int64]struct{}, len(items))
	type probeCandidate struct {
		item   repository.Account
		lastAt time.Time
	}
	candidates := make([]probeCandidate, 0)

	s.probeMu.Lock()
	if s.probeNextAt == nil {
		s.probeNextAt = map[int64]time.Time{}
	}
	if s.probeLastAt == nil {
		s.probeLastAt = map[int64]time.Time{}
	}
	for _, item := range items {
		liveIDs[item.ID] = struct{}{}
		if item.Status != "正常" || item.Email == nil || *item.Email == "" || item.Success > 0 {
			continue
		}
		if nextAt, ok := s.probeNextAt[item.ID]; ok && now.Before(nextAt) {
			continue
		}
		if item.Fail == 0 {
			if created, err := accountTime(item.CreatedAt); err == nil && now.Sub(created) < scheduledProbeMinAge {
				continue
			}
		}
		candidates = append(candidates, probeCandidate{
			item:   item,
			lastAt: s.probeLastAt[item.ID],
		})
	}
	for id := range s.probeNextAt {
		if _, ok := liveIDs[id]; !ok {
			delete(s.probeNextAt, id)
		}
	}
	for id := range s.probeLastAt {
		if _, ok := liveIDs[id]; !ok {
			delete(s.probeLastAt, id)
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].lastAt.IsZero() != candidates[j].lastAt.IsZero() {
			return candidates[i].lastAt.IsZero()
		}
		if !candidates[i].lastAt.Equal(candidates[j].lastAt) {
			return candidates[i].lastAt.Before(candidates[j].lastAt)
		}
		if (candidates[i].item.Fail > 0) != (candidates[j].item.Fail > 0) {
			return candidates[i].item.Fail > 0
		}
		ti, errI := accountTime(candidates[i].item.CreatedAt)
		tj, errJ := accountTime(candidates[j].item.CreatedAt)
		if errI == nil && errJ == nil && !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return candidates[i].item.ID < candidates[j].item.ID
	})

	limit := min(scheduledProbeLimit, len(candidates))
	selected := make([]repository.Account, 0, limit)
	for _, candidate := range candidates[:limit] {
		// 锁内原子预占名额并设置短退避，既防止并发重复探测，又防止瞬时网络故障号阻塞后续队列。
		s.probeLastAt[candidate.item.ID] = now
		s.probeNextAt[candidate.item.ID] = now.Add(scheduledProbeRetryCooldown)
		selected = append(selected, candidate.item)
	}
	s.probeMu.Unlock()

	for _, item := range selected {
		if ctx.Err() != nil {
			return
		}
		s.probeSingleAccount(ctx, item, now)
	}
}

func (s *AccountService) markProbeHealthy(id int64, now time.Time) {
	s.probeMu.Lock()
	if s.probeNextAt == nil {
		s.probeNextAt = map[int64]time.Time{}
	}
	if s.probeLastAt == nil {
		s.probeLastAt = map[int64]time.Time{}
	}
	s.probeLastAt[id] = now
	s.probeNextAt[id] = now.Add(scheduledProbeCooldown)
	s.probeMu.Unlock()
}

func (s *AccountService) probeSingleAccount(ctx context.Context, item repository.Account, now time.Time) {
	current, err := s.repo.AccountByID(ctx, item.ID)
	if err != nil || current.Status != "正常" || current.Email == nil || *current.Email == "" || current.Success > 0 {
		return
	}
	email := *current.Email
	active := current.AccessToken
	check := func(acct repository.Account, token string) error {
		client := s.newBackendAPI(acct, token)
		defer client.Close()
		_, err := client.Me(ctx)
		return err
	}
	err = check(current, active)
	if err == nil {
		s.markProbeHealthy(current.ID, now)
		return
	}
	if !invalidTokenError(err) {
		return
	}
	refreshed, authFailed, refreshErr := s.refreshTokenForEmail(ctx, email, active, true, 0)
	if refreshErr == nil && refreshed != "" && refreshed != active {
		updated, getErr := s.repo.AccountByID(ctx, current.ID)
		if getErr != nil {
			return
		}
		active = refreshed
		err = check(updated, active)
		if err == nil {
			s.markProbeHealthy(current.ID, now)
			return
		}
		if !invalidTokenError(err) {
			return
		}
	} else if !authFailed {
		// 刷新遇瞬时网络/代理错误，绝不误删或标异常。
		return
	}
	s.MarkInvalidIfTokenMatches(ctx, current.ID, active, err.Error())
}

// refreshTokenForEmail 按邮箱串行化 OAuth RT 刷新，避免并发重放旧 RT 导致 Auth0 吊销会话家族。
// 返回值：
// - newToken: 当前可用的最新 access_token（未变更时返回当前值）
// - authFailed: 仅当确定认证失败（无 RT 或 /oauth/token 返回 400/401/403）时为 true；网络/代理/5xx 超时为 false，绝不误杀账号。
func (s *AccountService) refreshTokenForEmail(ctx context.Context, email string, failedToken string, force bool, expiryWindow time.Duration) (string, bool, error) {
	if email == "" {
		return "", false, repository.ErrNotFound
	}
	unlock, err := s.acquireEmailLock(ctx, email)
	if err != nil {
		return "", false, err
	}
	defer unlock()

	current, err := s.repo.AccountByEmail(ctx, email)
	if err != nil {
		return "", false, err
	}
	// 并发去重：若另一协程已完成刷新，直接复用新 token。
	if failedToken != "" && current.AccessToken != failedToken {
		return current.AccessToken, false, nil
	}
	if !force && expiryWindow > 0 && !tokenExpiresWithin(current.AccessToken, expiryWindow) {
		return current.AccessToken, false, nil
	}
	if current.RefreshToken == "" {
		return current.AccessToken, force, errors.New("账号未配置 refresh_token")
	}
	claims := tokenClaims(current.AccessToken)
	clientID, _ := claims["client_id"].(string)
	if clientID == "" {
		s.recordRefreshError(ctx, current.AccessToken, "refresh token failed: missing client_id")
		return current.AccessToken, force, errors.New("refresh token failed: missing client_id")
	}
	authBase := openAIAuthBase
	if s.oauthBaseURL != "" {
		authBase = s.oauthBaseURL
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {current.RefreshToken}, "client_id": {clientID}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, authBase+"/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", openAIUserAgent)
	response, err := s.proxy.Client(current.Proxy, false, false).Do(req)
	if err != nil {
		s.recordRefreshError(ctx, current.AccessToken, err.Error())
		return current.AccessToken, false, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		s.recordRefreshError(ctx, current.AccessToken, err.Error())
		return current.AccessToken, false, err
	}
	result := map[string]any{}
	_ = json.Unmarshal(body, &result)
	newToken, _ := result["access_token"].(string)
	if response.StatusCode != http.StatusOK || newToken == "" {
		detail, _ := result["error_description"].(string)
		if detail == "" {
			detail, _ = result["error"].(string)
		}
		if detail == "" {
			detail, _ = result["message"].(string)
		}
		if detail == "" {
			detail = string(body)
		}
		detail = truncateRunes(detail, 300)
		errMsg := fmt.Sprintf("oauth_refresh_http_%d: %s", response.StatusCode, detail)
		s.recordRefreshError(ctx, current.AccessToken, errMsg)
		lowerDetail := strings.ToLower(detail)
		definitive := response.StatusCode == http.StatusBadRequest || response.StatusCode == http.StatusUnauthorized ||
			(response.StatusCode == http.StatusForbidden && (strings.Contains(lowerDetail, "invalid_grant") || strings.Contains(lowerDetail, "invalid_token") || strings.Contains(lowerDetail, "revoked") || strings.Contains(lowerDetail, "refresh_token")))
		return current.AccessToken, definitive, errors.New(errMsg)
	}
	updated := current
	updated.AccessToken = newToken
	if value, _ := result["refresh_token"].(string); value != "" {
		updated.RefreshToken = value
	}
	if value, _ := result["id_token"].(string); value != "" {
		updated.IDToken = value
	}
	// 同步新 token 里的套餐、user_id、account_id、codex 声明（非破坏性，保留原邮箱防意外覆盖）。
	prevEmail := updated.Email
	prevType := updated.Type
	prevAcctID := updated.AccountID
	if err := applyTokenClaims(&updated); err != nil {
		updated.Email = prevEmail
		updated.Type = prevType
		updated.AccountID = prevAcctID
	} else {
		if updated.Email == nil {
			updated.Email = prevEmail
		}
		if updated.AccountID == "" {
			updated.AccountID = prevAcctID
		}
		if updated.Type == "free" && prevType != "" && prevType != "free" {
			// 旧 JWT 缺失 plan claim 时不把已核实的付费账号降回 free
			updated.Type = prevType
		}
	}
	updated.LastRefreshAt = stringPointer(time.Now().UTC().Format(time.RFC3339))
	updated.LastError = nil
	// OAuth 响应已成功返回并可能轮换了新 refresh_token，使用独立短超时 Context 完成落库，
	// 避免批次取消或轮询截止时间恰好到来导致新凭据丢失、旧 RT 失效进而误杀账号。
	persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelPersist()
	saved, replaced, err := s.repo.ReplaceAccountTokenIfMatches(persistCtx, current.ID, current.AccessToken, updated)
	if err != nil {
		s.recordRefreshError(persistCtx, current.AccessToken, err.Error())
		return current.AccessToken, false, err
	}
	if !replaced {
		return saved.AccessToken, false, nil
	}
	return saved.AccessToken, false, nil
}

// remoteInfo 供手动“刷新额度/查询全部额度”和导入账号使用：验证认证活性 + 同步真实套餐类型，
// 绝不因上游失真的 120 计数锁死账号或覆盖生效中的运行时冷却。
func (s *AccountService) remoteInfo(ctx context.Context, token string) (repository.Account, error) {
	email := tokenEmail(token)
	item, err := s.repo.AccountByEmail(ctx, email)
	if err != nil {
		return repository.Account{}, err
	}
	active, _, _ := s.refreshTokenForEmail(ctx, email, "", false, 24*time.Hour)
	item, err = s.repo.AccountByEmail(ctx, email)
	if err != nil {
		return repository.Account{}, err
	}
	if active == "" {
		active = item.AccessToken
	}

	client := chatgpt.NewOpenAIBackendAPI(active, item.Proxy, s.proxy, s.proxy.config).WithAccountID(item.AccountID)
	remaining, resetAfter, err := client.QuotaInfo(ctx)
	if err != nil && invalidTokenError(err) {
		refreshed, authFailed, refreshErr := s.refreshTokenForEmail(ctx, email, active, true, 0)
		if refreshErr == nil && refreshed != "" && refreshed != active {
			item, err = s.repo.AccountByEmail(ctx, email)
			if err != nil {
				return repository.Account{}, err
			}
			active = refreshed
			client = chatgpt.NewOpenAIBackendAPI(active, item.Proxy, s.proxy, s.proxy.config).WithAccountID(item.AccountID)
			remaining, resetAfter, err = client.QuotaInfo(ctx)
		} else if !authFailed {
			// 刷新遇代理/网络抖动，不标记账号异常
			return repository.Account{}, err
		}
	}
	if err != nil {
		if invalidTokenError(err) {
			s.MarkInvalidIfTokenMatches(ctx, item.ID, active, err.Error())
		}
		return repository.Account{}, err
	}

	// 同步真实订阅类型（非致命，失败不影响本次健康检查通过）
	planType, accountID, _ := client.AccountPlan(ctx)
	return s.repo.RecordAccountHealthCheck(ctx, item.ID, planType, accountID, remaining, resetAfter)
}

func (s *AccountService) newBackendAPI(item repository.Account, token string) *chatgpt.OpenAIBackendAPI {
	accountID := strings.TrimSpace(item.AccountID)
	if accountID == "" {
		accountID = tokenAccountID(token)
	}
	client := chatgpt.NewOpenAIBackendAPI(token, item.Proxy, s.proxy, s.proxy.config).WithAccountID(accountID)
	if s.backendBaseURL != "" {
		client.WithBaseURL(s.backendBaseURL)
	}
	return client
}

// withAccountBackend 在指定账号上执行一次 ChatGPT 官网操作：
// 复用按邮箱串行化的 OAuth RT 刷新机制；遇到 401 时安全刷新并重试一次；
// 刷新若因网络/代理抖动失败则绝不误杀账号，仅在确认令牌失效时条件标记异常。
func (s *AccountService) withAccountBackend(ctx context.Context, token string, fn func(client *chatgpt.OpenAIBackendAPI) error) (repository.Account, error) {
	email := tokenEmail(token)
	if email == "" {
		return repository.Account{}, repository.ErrNotFound
	}
	item, err := s.repo.AccountByEmail(ctx, email)
	if err != nil {
		return repository.Account{}, err
	}
	active, _, _ := s.refreshTokenForEmail(ctx, email, "", false, 24*time.Hour)
	item, err = s.repo.AccountByEmail(ctx, email)
	if err != nil {
		return repository.Account{}, err
	}
	if active == "" {
		active = item.AccessToken
	}

	client := s.newBackendAPI(item, active)
	err = fn(client)
	if err != nil && invalidTokenError(err) {
		refreshed, authFailed, refreshErr := s.refreshTokenForEmail(ctx, email, active, true, 0)
		if refreshErr == nil && refreshed != "" && refreshed != active {
			item, err = s.repo.AccountByEmail(ctx, email)
			if err != nil {
				return repository.Account{}, err
			}
			active = refreshed
			client = s.newBackendAPI(item, active)
			err = fn(client)
		} else if !authFailed {
			// 刷新遇代理/网络抖动，不标记账号异常
			return repository.Account{}, err
		}
	}
	if err != nil {
		if invalidTokenError(err) {
			s.MarkInvalidIfTokenMatches(ctx, item.ID, active, err.Error())
		}
		return repository.Account{}, err
	}
	return item, nil
}

func itemTokens(items []repository.Account) []string {
	result := make([]string, 0, len(items))
	for _, item := range items {
		result = append(result, item.AccessToken)
	}
	return result
}

func tokenClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return map[string]any{}
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return map[string]any{}
	}
	result := map[string]any{}
	_ = json.Unmarshal(data, &result)
	return result
}

func tokenEmail(token string) string {
	profile, _ := tokenClaims(token)["https://api.openai.com/profile"].(map[string]any)
	email, _ := profile["email"].(string)
	return email
}

func tokenAccountID(token string) string {
	auth, _ := tokenClaims(token)["https://api.openai.com/auth"].(map[string]any)
	accountID, _ := auth["chatgpt_account_id"].(string)
	return strings.TrimSpace(accountID)
}

func tokenID(token string) string {
	if len(token) < 12 {
		return "token"
	}
	return token[:6] + "..." + token[len(token)-4:]
}

func stringPointer(value string) *string { return &value }

func truncateRunes(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit])
}

func (s *AccountService) recordRefreshError(ctx context.Context, token string, message string) {
	_, _ = s.repo.UpdateAccount(ctx, tokenEmail(token), map[string]any{"last_error": message})
}

func (s *AccountService) RemoveInvalid(ctx context.Context, token string) {
	email := tokenEmail(token)
	if email == "" {
		return
	}
	item, err := s.repo.AccountByEmail(ctx, email)
	if err != nil {
		return
	}
	s.MarkInvalidIfTokenMatches(ctx, item.ID, token, "")
}

// MarkInvalidIfTokenMatches 仅当数据库中该账号仍持有失效的 failedToken 时原子执行删除/标异常，
// 使用独立短超时 Context 避免批次取消打断已确认的死号持久化，并记录数据库异常。
func (s *AccountService) MarkInvalidIfTokenMatches(ctx context.Context, id int64, failedToken string, reason string) {
	if failedToken == "" {
		return
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if s.proxy.config.Account.AutoRemoveInvalid {
		if _, err := s.repo.DeleteAccountIfTokenMatches(persistCtx, id, failedToken); err != nil {
			log.Printf("自动删除失效账号失败 (id=%d): %v", id, err)
		}
		return
	}
	if _, err := s.repo.MarkAccountAbnormalIfTokenMatches(persistCtx, id, failedToken, reason); err != nil {
		log.Printf("标记异常账号失败 (id=%d): %v", id, err)
	}
}

func invalidTokenError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, chatgpt.ErrTokenInvalidated) {
		return true
	}
	var upstreamError *chatgpt.UpstreamHTTPError
	if errors.As(err, &upstreamError) && upstreamError.StatusCode == http.StatusUnauthorized {
		return upstreamError.Context != "image download" && upstreamError.Context != "image upload"
	}
	return false
}

func tokenExpiresWithin(token string, window time.Duration) bool {
	expiry, _ := tokenClaims(token)["exp"].(float64)
	return expiry > 0 && time.Until(time.Unix(int64(expiry), 0)) <= window
}

func refreshKeepaliveAnchor(item repository.Account) time.Time {
	if item.LastRefreshAt != nil {
		if parsed, err := accountTime(*item.LastRefreshAt); err == nil {
			return parsed
		}
	}
	issued, _ := tokenClaims(item.AccessToken)["iat"].(float64)
	if issued > 0 {
		return time.Unix(int64(issued), 0)
	}
	if parsed, err := accountTime(item.CreatedAt); err == nil {
		return parsed
	}
	return time.Time{}
}

func accountTime(value string) (time.Time, error) {
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed, nil
	}
	return time.Parse("2006-01-02 15:04:05", value)
}

func refreshKeepaliveDue(item repository.Account, now time.Time) bool {
	anchor := refreshKeepaliveAnchor(item)
	return anchor.IsZero() || !anchor.Add(3*24*time.Hour).After(now)
}

func mergeImportedAccount(current repository.Account, incoming repository.Account) repository.Account {
	if incoming.RefreshToken == "" {
		incoming.RefreshToken = current.RefreshToken
	}
	if incoming.IDToken == "" {
		incoming.IDToken = current.IDToken
	}
	if incoming.Email == nil {
		incoming.Email = current.Email
	}
	if incoming.UserID == nil {
		incoming.UserID = current.UserID
	}
	if incoming.AccountID == "" {
		incoming.AccountID = current.AccountID
	}
	if incoming.Type == "" {
		incoming.Type = current.Type
	}
	if incoming.Status == "" || incoming.Status == "限流" {
		if current.Status == "" || current.Status == "限流" {
			incoming.Status = "正常"
		} else {
			incoming.Status = current.Status
		}
	}
	if incoming.Quota == 0 {
		incoming.Quota = current.Quota
	}
	if incoming.Proxy == "" {
		incoming.Proxy = current.Proxy
	}
	if incoming.Remaining == 0 {
		incoming.Remaining = current.Remaining
	}
	if incoming.ResetAfter == nil {
		incoming.ResetAfter = current.ResetAfter
	}
	if incoming.Success == 0 {
		incoming.Success = current.Success
	}
	if incoming.Fail == 0 {
		incoming.Fail = current.Fail
	}
	if incoming.LastUsedAt == nil {
		incoming.LastUsedAt = current.LastUsedAt
	}
	if incoming.LastRefreshAt == nil {
		incoming.LastRefreshAt = current.LastRefreshAt
	}
	if incoming.LastError == nil {
		incoming.LastError = current.LastError
	}
	if incoming.ImageInflight == 0 {
		incoming.ImageInflight = current.ImageInflight
	}
	if incoming.CreatedAt == "" {
		incoming.CreatedAt = current.CreatedAt
	}
	incoming.ID = current.ID
	return incoming
}

func applyTokenClaims(item *repository.Account) error {
	parts := strings.Split(item.AccessToken, ".")
	if len(parts) != 3 {
		return errors.New("access_token 声明格式不正确")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return err
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil {
		return errors.New("access_token 声明解析失败")
	}
	item.IsCodex = claims["client_id"] == codexClientID
	auth, ok := claims["https://api.openai.com/auth"].(map[string]any)
	if !ok {
		return errors.New("access_token 缺少账号声明")
	}
	plan, _ := auth["chatgpt_plan_type"].(string)
	plan = strings.ToLower(strings.TrimSpace(plan))
	if plan == "" {
		plan = "free"
	}
	item.Type = plan
	if auth != nil {
		if value, ok := auth["chatgpt_user_id"].(string); ok {
			item.UserID = &value
		}
		if value, ok := auth["chatgpt_account_id"].(string); ok {
			item.AccountID = value
		}
	}
	if profile, ok := claims["https://api.openai.com/profile"].(map[string]any); ok {
		if value, ok := profile["email"].(string); ok {
			item.Email = &value
		}
	}
	if item.Email == nil {
		return errors.New("access_token 缺少邮箱声明")
	}
	return nil
}
