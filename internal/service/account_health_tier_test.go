package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	stdhttp "net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/repository"
	http "github.com/bogdanfinn/fhttp"
)

func TestAcquireImageAccountSoftTierPrefersVerifiedAndFallsBackToPendingUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "soft_tier.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339)
	usedStr := now.Add(-1 * time.Minute).Format(time.RFC3339)

	// 故意让 pending 账号 ID 更小且 last_used_at 为空，验证软分层依然把 verified 排第 1 顺位
	emPending := "1-pending@test"
	emVerified := "2-verified@test"
	tokPending := makeJWT(emPending, "free", "client-web", now.Add(48*time.Hour))
	tokVerified := makeJWT(emVerified, "free", "client-web", now.Add(48*time.Hour))
	if _, _, err := repo.SaveAccounts(ctx, []repository.Account{
		{AccessToken: tokPending, Email: &emPending, Type: "free", Status: "正常", CreatedAt: nowStr, HealthState: repository.AccountHealthPending, NextCheckAt: now.Unix() + 180},
		{AccessToken: tokVerified, Email: &emVerified, Type: "free", Status: "正常", CreatedAt: nowStr, LastUsedAt: &usedStr, Success: 5, HealthState: repository.AccountHealthVerified, LastVerifiedAt: now.Unix()},
	}); err != nil {
		t.Fatal(err)
	}

	filter := repository.ImageSelectFilter{Routes: []string{"web"}, NowUnix: now.Unix()}
	// 第 1 次选号必须优先命中 verified 老号
	lease1, ok1, err := repo.AcquireImageAccount(ctx, filter, 1)
	if err != nil || !ok1 {
		t.Fatalf("first acquire failed: ok=%v err=%v", ok1, err)
	}
	if lease1.Email != emVerified {
		t.Fatalf("first acquire selected %q, want verified %q", lease1.Email, emVerified)
	}

	// 第 2 次并发选号：verified 已满并发（concurrency=1），必须自动弹性兜底借用 pending 新号，绝不拒单！
	lease2, ok2, err := repo.AcquireImageAccount(ctx, filter, 1)
	if err != nil || !ok2 {
		t.Fatalf("second concurrent acquire must fall back to pending: ok=%v err=%v", ok2, err)
	}
	if lease2.Email != emPending {
		t.Fatalf("fallback acquire selected %q, want pending %q", lease2.Email, emPending)
	}

	// 借用的 pending 号成功出图后，应立即转正为 verified 并安排 15 分钟二次复检
	updated, err := repo.FinishImageLease(ctx, lease2, repository.ImageOutcome{Kind: repository.ImageOutcomeSuccess, Now: now})
	if err != nil {
		t.Fatalf("FinishImageLease failed: %v", err)
	}
	if updated.HealthState != repository.AccountHealthVerified {
		t.Fatalf("pending account after success = %q, want verified", updated.HealthState)
	}
	if updated.NextCheckAt < now.Unix()+14*60 {
		t.Fatalf("promoted pending account should schedule ~15m recheck, got next_check_at=%d (now=%d)", updated.NextCheckAt, now.Unix())
	}
	_, _ = repo.FinishImageLease(ctx, lease1, repository.ImageOutcome{Kind: repository.ImageOutcomeReleaseOnly, Now: now})
}

func TestBootstrapAndLongCooldownSchedulesPreExpiryHealthCheck(t *testing.T) {
	ctx := context.Background()
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "bootstrap_cd.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339)
	emOld := "old@test"
	tokOld := makeJWT(emOld, "free", "client-web", now.Add(48*time.Hour))
	if _, _, err := repo.SaveAccounts(ctx, []repository.Account{
		{AccessToken: tokOld, Email: &emOld, Type: "free", Status: "正常", Success: 10, CreatedAt: nowStr, HealthState: repository.AccountHealthPending},
	}); err != nil {
		t.Fatal(err)
	}
	// 存量有成功记录的老号经 BootstrapAccountHealthStates 应平滑升级为 verified
	if err := repo.BootstrapAccountHealthStates(ctx, now); err != nil {
		t.Fatal(err)
	}
	a, err := repo.AccountByEmail(ctx, emOld)
	if err != nil || a.HealthState != repository.AccountHealthVerified {
		t.Fatalf("bootstrap should promote legacy success>0 account to verified, got err=%v state=%q", err, a.HealthState)
	}

	// 进入 2 小时生图冷却时，自动安排冷却到期前 2 分钟的健康复核
	lease, ok, err := repo.AcquireImageAccount(ctx, repository.ImageSelectFilter{Routes: []string{"web"}, NowUnix: now.Unix()}, 1)
	if err != nil || !ok {
		t.Fatalf("acquire failed: ok=%v err=%v", ok, err)
	}
	until := now.Add(2 * time.Hour).Unix()
	cooled, err := repo.FinishImageLease(ctx, lease, repository.ImageOutcome{
		Kind:          repository.ImageOutcomeImageCooldown,
		CooldownUntil: until,
		Reason:        "生图额度不足",
		Now:           now,
	})
	if err != nil {
		t.Fatal(err)
	}
	wantCheck := until - 120
	if cooled.NextCheckAt != wantCheck {
		t.Fatalf("long cooldown next_check_at = %d, want %d", cooled.NextCheckAt, wantCheck)
	}
}

func TestRunHealthProbeBatchPromotesRemovesAndBacksOffSuspect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "probe_batch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	now := time.Now().UTC()
	tokHealthy := makeJWT("1-healthy@test", "free", "client-web", now.Add(48*time.Hour))
	tokRevoked := makeJWT("2-revoked@test", "free", "client-web", now.Add(48*time.Hour))
	tokFlaky := makeJWT("3-flaky@test", "free", "client-web", now.Add(48*time.Hour))
	tokRefreshable := makeJWT("4-refresh@test", "free", "client-web", now.Add(48*time.Hour))
	tokRefreshedNew := makeJWT("4-refresh@test", "free", "client-web", now.Add(72*time.Hour))

	backendSrv := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch tok {
		case tokHealthy, tokRefreshedNew:
			w.WriteHeader(stdhttp.StatusOK)
			_, _ = w.Write([]byte(`{"email":"ok"}`))
		case tokFlaky:
			w.WriteHeader(stdhttp.StatusBadGateway)
			_, _ = w.Write([]byte("proxy 502"))
		default:
			w.WriteHeader(stdhttp.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"token_revoked"}}`))
		}
	}))
	defer backendSrv.Close()

	oauthSrv := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "rt-refresh") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(stdhttp.StatusOK)
			_, _ = w.Write([]byte(fmt.Sprintf(`{"access_token":%q,"refresh_token":"rt-new"}`, tokRefreshedNew)))
			return
		}
		w.WriteHeader(stdhttp.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer oauthSrv.Close()

	cfg := &config.Config{Account: config.AccountSettings{AutoRemoveInvalid: true}}
	accounts := NewAccountService(repo, NewProxyService(cfg)).WithUpstreamBaseURLs(backendSrv.URL, oauthSrv.URL)

	oldCreated := now.Add(-5 * time.Minute).Format(time.RFC3339)
	em1, em2, em3, em4 := "1-healthy@test", "2-revoked@test", "3-flaky@test", "4-refresh@test"
	if _, _, err := repo.SaveAccounts(ctx, []repository.Account{
		{AccessToken: tokHealthy, RefreshToken: "rt-1", Email: &em1, Type: "free", Status: "正常", CreatedAt: oldCreated, HealthState: repository.AccountHealthPending, NextCheckAt: now.Unix() - 10},
		{AccessToken: tokRevoked, RefreshToken: "rt-2", Email: &em2, Type: "free", Status: "正常", CreatedAt: oldCreated, HealthState: repository.AccountHealthPending, NextCheckAt: now.Unix() - 10},
		{AccessToken: tokFlaky, RefreshToken: "rt-3", Email: &em3, Type: "free", Status: "正常", CreatedAt: oldCreated, HealthState: repository.AccountHealthPending, NextCheckAt: now.Unix() - 10},
		{AccessToken: tokRefreshable, RefreshToken: "rt-refresh", Email: &em4, Type: "free", Status: "正常", CreatedAt: oldCreated, HealthState: repository.AccountHealthPending, NextCheckAt: now.Unix() - 10},
	}); err != nil {
		t.Fatal(err)
	}

	probed := accounts.RunHealthProbeBatch(ctx)
	if probed != 4 {
		t.Fatalf("RunHealthProbeBatch probed = %d, want 4", probed)
	}

	a1, err := repo.AccountByEmail(ctx, em1)
	if err != nil || a1.HealthState != repository.AccountHealthVerified || a1.NextCheckAt <= now.Unix() {
		t.Fatalf("healthy new account must promote to verified with recheck: err=%v state=%q next=%d", err, a1.HealthState, a1.NextCheckAt)
	}
	if _, err := repo.AccountByEmail(ctx, em2); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("revoked account must be atomically removed, got err=%v", err)
	}
	a3, err := repo.AccountByEmail(ctx, em3)
	if err != nil || a3.Status != "正常" || a3.HealthState != repository.AccountHealthSuspect || a3.NextCheckAt <= now.Unix() {
		t.Fatalf("flaky 502 account must become suspect with backoff (not deleted): err=%v status=%q health=%q next=%d", err, a3.Status, a3.HealthState, a3.NextCheckAt)
	}
	a4, err := repo.AccountByEmail(ctx, em4)
	if err != nil || a4.HealthState != repository.AccountHealthVerified || a4.AccessToken != tokRefreshedNew {
		t.Fatalf("refreshable account must persist new token and become verified: err=%v health=%q tokMatch=%v", err, a4.HealthState, a4.AccessToken == tokRefreshedNew)
	}

	summary, err := repo.AccountSummaryWithLimit(ctx, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if summary["verified_active"] != 2 || summary["suspect_count"] != 1 || summary["pending_count"] != 0 {
		t.Fatalf("unexpected summary after probe batch: %+v", summary)
	}
}

func TestPreConvInvalidEliminatedUsesSeparateBudgetAndReachesHealthyAccount(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	oauth400 := oauthTransportFunc(func(r *stdhttp.Request) (*stdhttp.Response, error) {
		return &stdhttp.Response{
			StatusCode: stdhttp.StatusBadRequest,
			Header:     stdhttp.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)),
		}, nil
	})
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "preconv_budget.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	cfg := &config.Config{
		DefaultModel:   "gpt-6-2",
		ImageModelName: "gpt-image-2.6",
		Account:        config.AccountSettings{AutoRemoveInvalid: true},
		Image: config.ImageSettings{
			AccountConcurrency:     1,
			AccountRetries:         1,
			MaxAccountAttempts:     3, // 故意把限流上限设得很小（3），验证建会话前删 6 个死号不受 3 限制
			PollTimeoutSeconds:     2,
			PollIntervalSeconds:    0.02,
			PollInitialWaitSeconds: 0.01,
		},
	}
	proxy := NewProxyService(cfg)
	stub := &route401Stub{behaviorByTok: map[string]string{}}
	proxy.tlsClient["|300"] = stub
	proxy.clients[""] = &stdhttp.Client{Transport: oauth400}

	nowStr := time.Now().UTC().Format(time.RFC3339)
	accts := make([]repository.Account, 0, 7)
	for i := 1; i <= 6; i++ {
		em := fmt.Sprintf("%02d-dead@test", i)
		tok := makeJWT(em, "free", "client-web", time.Now().Add(48*time.Hour))
		stub.behaviorByTok[tok] = "401"
		accts = append(accts, repository.Account{
			AccessToken: tok, RefreshToken: "rt-dead", Email: &em, Type: "free", Status: "正常",
			CreatedAt: nowStr, HealthState: repository.AccountHealthVerified,
		})
	}
	emOK := "07-ok@test"
	tokOK := makeJWT(emOK, "free", "client-web", time.Now().Add(48*time.Hour))
	stub.behaviorByTok[tokOK] = "ok"
	accts = append(accts, repository.Account{
		AccessToken: tokOK, RefreshToken: "rt-ok", Email: &emOK, Type: "free", Status: "正常",
		CreatedAt: nowStr, HealthState: repository.AccountHealthVerified,
	})
	if _, _, err := repo.SaveAccounts(ctx, accts); err != nil {
		t.Fatal(err)
	}

	accounts := NewAccountService(repo, proxy)
	images := NewImageService(repo, cfg)
	images.root = t.TempDir()
	ai := NewAIService(accounts, nil, images, NewLogService(repo), proxy, cfg)

	// 顺便验证删除死号后会合并唤醒 healthWake
	ident := Identity{ID: "u1", Routes: []string{"web"}}
	call := ai.logs.NewCallLog(ident, "/v1/images/edits", "gpt-image-2.6", "edit", "p", time.Now())
	res, err := ai.Images(ctx, ImageRequest{Count: 1, Model: "gpt-image-2.6", Prompt: "draw"}, call)
	if err != nil || len(res) != 1 {
		t.Fatalf("expected 6 pre-conv dead accounts to be eliminated via separate budget and reach 7th healthy account, got res=%d err=%v", len(res), err)
	}
	select {
	case <-accounts.HealthWake():
	default:
		t.Fatal("expected HealthWake signal to be triggered after eliminating dead accounts")
	}
	remaining, err := repo.Accounts(ctx)
	if err != nil || len(remaining) != 1 || *remaining[0].Email != emOK {
		t.Fatalf("expected only healthy account left in DB, got len=%d err=%v", len(remaining), err)
	}
}

func TestAcquireImageAccountDailyLimitInflightDoesNotStarvePendingPastLimit100(t *testing.T) {
	ctx := context.Background()
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "daily_limit_100.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339)
	today := repository.ShanghaiDay(now)

	// 准备 105 个 verified 账号：每个今日已用 4、在途 1、DailyLimit=5、concurrency=3（按旧逻辑会占满 Limit(100) 且全部 CAS 失败）
	accts := make([]repository.Account, 0, 106)
	for i := 1; i <= 105; i++ {
		em := fmt.Sprintf("v-%03d@test", i)
		tok := makeJWT(em, "free", "client-web", now.Add(48*time.Hour))
		accts = append(accts, repository.Account{
			AccessToken: tok, Email: &em, Type: "free", Status: "正常", CreatedAt: nowStr,
			HealthState: repository.AccountHealthVerified, LastVerifiedAt: now.Unix(),
			DailyImageDate: today, DailyImageCount: 4, ImageInflight: 1,
		})
	}
	emPending := "p-free@test"
	tokPending := makeJWT(emPending, "free", "client-web", now.Add(48*time.Hour))
	accts = append(accts, repository.Account{
		AccessToken: tokPending, Email: &emPending, Type: "free", Status: "正常", CreatedAt: nowStr,
		HealthState: repository.AccountHealthPending, NextCheckAt: now.Unix() + 180,
	})
	if _, _, err := repo.SaveAccounts(ctx, accts); err != nil {
		t.Fatal(err)
	}

	filter := repository.ImageSelectFilter{Routes: []string{"web"}, DailyLimit: 5, NowUnix: now.Unix(), Today: today}
	lease, ok, err := repo.AcquireImageAccount(ctx, filter, 3)
	if err != nil || !ok {
		t.Fatalf("expected acquire to bypass 105 daily-capped verified accounts and reach pending: ok=%v err=%v", ok, err)
	}
	if lease.Email != emPending {
		t.Fatalf("selected %q, want %q", lease.Email, emPending)
	}
}

func TestFinishImageLeaseOldTokenSuccessDoesNotPromoteNewlyImportedPendingToken(t *testing.T) {
	ctx := context.Background()
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "stale_lease_promote.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339)
	em := "reimport@test"
	tokOld := makeJWT(em, "free", "client-web", now.Add(24*time.Hour))
	tokNew := makeJWT(em, "free", "client-web", now.Add(72*time.Hour))
	if _, _, err := repo.SaveAccounts(ctx, []repository.Account{{
		AccessToken: tokOld, Email: &em, Type: "free", Status: "正常", CreatedAt: nowStr,
		HealthState: repository.AccountHealthVerified, LastVerifiedAt: now.Unix(),
	}}); err != nil {
		t.Fatal(err)
	}
	leaseOld, ok, err := repo.AcquireImageAccount(ctx, repository.ImageSelectFilter{Routes: []string{"web"}, NowUnix: now.Unix()}, 1)
	if err != nil || !ok {
		t.Fatalf("acquire old lease failed: ok=%v err=%v", ok, err)
	}

	// 期间同邮箱重新导入了新 token，健康态重置为 pending
	if _, _, err := repo.SaveAccounts(ctx, []repository.Account{{
		AccessToken: tokNew, Email: &em, Type: "free", Status: "正常", CreatedAt: nowStr,
	}}); err != nil {
		t.Fatal(err)
	}

	// 旧 token 租约成功结算，绝不能把新导入的 pending 凭据误标成 verified
	after, err := repo.FinishImageLease(ctx, leaseOld, repository.ImageOutcome{Kind: repository.ImageOutcomeSuccess, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if after.AccessToken != tokNew || after.HealthState != repository.AccountHealthPending {
		t.Fatalf("newly imported token must stay pending after old lease success: tokMatch=%v health=%q", after.AccessToken == tokNew, after.HealthState)
	}
}

func TestMarkAccountProbeVerifiedPreservesFutureLongCooldownCheck(t *testing.T) {
	ctx := context.Background()
	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "preserve_cd_check.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339)
	em := "cooled@test"
	tok := makeJWT(em, "free", "client-web", now.Add(48*time.Hour))
	cdUntil := now.Add(25 * time.Minute).Unix()
	if _, _, err := repo.SaveAccounts(ctx, []repository.Account{{
		AccessToken: tok, Email: &em, Type: "free", Status: "正常", CreatedAt: nowStr,
		HealthState: repository.AccountHealthVerified, LastVerifiedAt: now.Add(-15 * time.Minute).Unix(),
		ImageCooldownUntil: cdUntil, NextCheckAt: now.Unix() - 5,
	}}); err != nil {
		t.Fatal(err)
	}
	acct, err := repo.AccountByEmail(ctx, em)
	if err != nil {
		t.Fatal(err)
	}
	accounts := NewAccountService(repo, NewProxyService(&config.Config{}))
	accounts.markAccountProbeVerified(ctx, acct, tok, now)

	updated, err := repo.AccountByEmail(ctx, em)
	if err != nil {
		t.Fatal(err)
	}
	wantCheck := cdUntil - 120
	if updated.NextCheckAt != wantCheck {
		t.Fatalf("future long-cooldown pre-expiry check was wiped: got %d, want %d", updated.NextCheckAt, wantCheck)
	}
}

func TestProbeSuspectBackoffUsesCompletionTimeNotBatchStart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	repo, err := repository.Open("sqlite:///" + filepath.Join(t.TempDir(), "probe_slow_backoff.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()

	now := time.Now().UTC()
	em := "slow-502@test"
	tok := makeJWT(em, "free", "client-web", now.Add(48*time.Hour))
	if _, _, err := repo.SaveAccounts(ctx, []repository.Account{{
		AccessToken: tok, RefreshToken: "rt-slow", Email: &em, Type: "free", Status: "正常",
		CreatedAt: now.Add(-2 * time.Minute).Format(time.RFC3339),
		HealthState: repository.AccountHealthPending, NextCheckAt: now.Unix() - 5,
	}}); err != nil {
		t.Fatal(err)
	}

	// 模拟上游慢 502（耗时 2.2s），确保至少跨越 2 个 Unix 秒，验证 suspect 退避基于实际失败完成时间而非批次开始时间。
	backendSrv := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		time.Sleep(2200 * time.Millisecond)
		w.WriteHeader(stdhttp.StatusBadGateway)
		_, _ = w.Write([]byte("slow proxy 502"))
	}))
	defer backendSrv.Close()

	accounts := NewAccountService(repo, NewProxyService(&config.Config{})).WithUpstreamBaseURLs(backendSrv.URL, backendSrv.URL)
	beforeUnix := time.Now().UTC().Unix()
	if probed := accounts.RunHealthProbeBatch(ctx); probed != 1 {
		t.Fatalf("probed = %d, want 1", probed)
	}
	afterUnix := time.Now().UTC().Unix()
	acct, err := repo.AccountByEmail(ctx, em)
	if err != nil {
		t.Fatal(err)
	}
	if acct.HealthState != repository.AccountHealthSuspect {
		t.Fatalf("health_state = %q, want suspect", acct.HealthState)
	}
	if afterUnix < beforeUnix+2 {
		t.Fatalf("test clock did not advance >=2s across 2.2s sleep: before=%d after=%d", beforeUnix, afterUnix)
	}
	// 首次 suspect 退避 30s，若用 batch start 时间则 next_check_at == beforeUnix+30，严格小于 afterUnix+29 (>= beforeUnix+31)。
	if acct.NextCheckAt < afterUnix+29 {
		t.Fatalf("suspect next_check_at = %d, want >= %d (before=%d after=%d)", acct.NextCheckAt, afterUnix+29, beforeUnix, afterUnix)
	}
}

var _ = (*sync.Mutex)(nil)
var _ = (*http.Request)(nil)
