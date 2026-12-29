package repository

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
)

const (
	AccountHealthPending           = "pending"
	AccountHealthVerified          = "verified"
	AccountHealthSuspect           = "suspect"
	AccountHealthObserveWindowSecs = 45
)

type Account struct {
	ID                   int64   `gorm:"primaryKey"`
	AccessToken          string  `gorm:"type:text;not null"`
	RefreshToken         string  `gorm:"type:text;not null"`
	IDToken              string  `gorm:"type:text;not null"`
	Email                *string `gorm:"size:255;uniqueIndex"`
	UserID               *string `gorm:"size:255"`
	AccountID            string  `gorm:"size:255;not null"`
	Type                 string  `gorm:"size:64;not null;default:free"`
	IsCodex              bool    `gorm:"not null;default:false"`
	Status               string  `gorm:"size:32;not null;default:正常"`
	Quota                int     `gorm:"not null;default:0"`
	Proxy                string  `gorm:"type:text;not null"`
	Remaining            int     `gorm:"not null;default:0"`
	ResetAfter           *string `gorm:"size:64"`
	Success              int     `gorm:"not null;default:0"`
	Fail                 int     `gorm:"not null;default:0"`
	LastUsedAt           *string `gorm:"size:32"`
	LastRefreshAt        *string `gorm:"size:32"`
	LastError            *string `gorm:"type:text"`
	CreatedAt            string  `gorm:"size:32;not null"`
	ImageInflight        int     `gorm:"not null;default:0"`
	UploadInflight       int     `gorm:"not null;default:0"`
	ImageCooldownUntil   int64   `gorm:"not null;default:0"` // UTC unix seconds; 0=none, 1=expired probe sentinel
	UploadCooldownUntil  int64   `gorm:"not null;default:0"` // UTC unix seconds; 0=none
	CooldownReason       *string `gorm:"size:255"`
	ImageCooldownStreak  int     `gorm:"not null;default:0"`
	UploadCooldownStreak int     `gorm:"not null;default:0"`
	DailyImageDate       string  `gorm:"size:16;not null;default:''"` // Asia/Shanghai YYYY-MM-DD
	DailyImageCount      int     `gorm:"not null;default:0"`
	HealthState          string  `gorm:"size:16;not null;default:'pending';index"`
	LastVerifiedAt       int64   `gorm:"not null;default:0"`
	NextCheckAt          int64   `gorm:"not null;default:0;index"`
	HealthFailures       int     `gorm:"not null;default:0"`
}

func (Account) TableName() string { return "accounts" }

func (a Account) NormalizedHealthState() string {
	switch a.HealthState {
	case AccountHealthVerified, AccountHealthPending, AccountHealthSuspect:
		return a.HealthState
	default:
		if a.Success > 0 {
			return AccountHealthVerified
		}
		return AccountHealthPending
	}
}

// EffectiveStatus 计算账号当前对外的运行态展示（持久状态仅保留 正常/异常/禁用）。
func (a Account) EffectiveStatus(dailyLimit int, now time.Time) (string, string) {
	if a.Status != "正常" {
		return a.Status, ""
	}
	nowUnix := now.Unix()
	today := ShanghaiDay(now)
	imgCool := a.ImageCooldownUntil > nowUnix
	upCool := a.UploadCooldownUntil > nowUnix
	dailyHit := dailyLimit > 0 && a.DailyImageDate == today && a.DailyImageCount >= dailyLimit
	switch {
	case imgCool && upCool:
		return "生图冷却", "both"
	case imgCool:
		return "生图冷却", "image"
	case upCool:
		return "上传冷却", "upload"
	case dailyHit:
		return "达日上限", "daily_limit"
	default:
		return "正常", ""
	}
}

func (a Account) IsCoolingOrCapped(dailyLimit int, now time.Time) bool {
	if a.Status != "正常" {
		return false
	}
	_, kind := a.EffectiveStatus(dailyLimit, now)
	return kind != ""
}

func (a Account) TodayImageCount(now time.Time) int {
	if a.DailyImageDate == ShanghaiDay(now) {
		return a.DailyImageCount
	}
	return 0
}

func (r *Repository) AccountPage(ctx context.Context, page int, pageSize int, query string, accountType string, status string) ([]Account, int64, []string, error) {
	return r.AccountPageWithLimit(ctx, page, pageSize, query, accountType, status, 0, time.Now().UTC())
}

func (r *Repository) AccountPageWithLimit(ctx context.Context, page int, pageSize int, query string, accountType string, status string, dailyLimit int, now time.Time) ([]Account, int64, []string, error) {
	db := r.db.WithContext(ctx).Model(&Account{})
	if query != "" {
		operator := "LIKE"
		if r.db.Dialector.Name() == "postgres" {
			operator = "ILIKE"
		}
		db = db.Where("email "+operator+" ?", "%"+query+"%")
	}
	if accountType != "" {
		db = db.Where("type = ?", accountType)
	}
	nowUnix := now.Unix()
	today := ShanghaiDay(now)
	switch status {
	case "":
	case "限流", "冷却中":
		if dailyLimit > 0 {
			db = db.Where(
				"status = ? AND (image_cooldown_until > ? OR upload_cooldown_until > ? OR (COALESCE(daily_image_date, '') = ? AND daily_image_count >= ?))",
				"正常", nowUnix, nowUnix, today, dailyLimit,
			)
		} else {
			db = db.Where("status = ? AND (image_cooldown_until > ? OR upload_cooldown_until > ?)", "正常", nowUnix, nowUnix)
		}
	case "生图冷却":
		db = db.Where("status = ? AND image_cooldown_until > ?", "正常", nowUnix)
	case "上传冷却":
		db = db.Where("status = ? AND image_cooldown_until <= ? AND upload_cooldown_until > ?", "正常", nowUnix, nowUnix)
	case "达日上限":
		if dailyLimit > 0 {
			db = db.Where("status = ? AND COALESCE(daily_image_date, '') = ? AND daily_image_count >= ?", "正常", today, dailyLimit)
		} else {
			db = db.Where("1 = 0")
		}
	case "正常":
		if dailyLimit > 0 {
			db = db.Where(
				"status = ? AND image_cooldown_until <= ? AND upload_cooldown_until <= ? AND (COALESCE(daily_image_date, '') != ? OR daily_image_count < ?)",
				"正常", nowUnix, nowUnix, today, dailyLimit,
			)
		} else {
			db = db.Where("status = ? AND image_cooldown_until <= ? AND upload_cooldown_until <= ?", "正常", nowUnix, nowUnix)
		}
	default:
		db = db.Where("status = ?", status)
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, nil, err
	}
	var items []Account
	if err := db.Order("id").Offset((page - 1) * pageSize).Limit(pageSize).Find(&items).Error; err != nil {
		return nil, 0, nil, err
	}
	var types []string
	if err := r.db.WithContext(ctx).Model(&Account{}).Distinct().Order("type").Pluck("type", &types).Error; err != nil {
		return nil, 0, nil, err
	}
	return items, total, types, nil
}

func (r *Repository) Accounts(ctx context.Context) ([]Account, error) {
	var items []Account
	err := r.db.WithContext(ctx).Order("id").Find(&items).Error
	return items, err
}

func (r *Repository) AccountTypes(ctx context.Context) ([]string, error) {
	var types []string
	err := r.db.WithContext(ctx).Model(&Account{}).Distinct().Order("type").Pluck("type", &types).Error
	return types, err
}

func (r *Repository) AccountTypeCounts(ctx context.Context) (map[string]int64, error) {
	var rows []struct {
		Type  string
		Count int64
	}
	if err := r.db.WithContext(ctx).Model(&Account{}).Select("type, count(*) AS count").Where("status NOT IN ?", []string{"禁用", "异常"}).Group("type").Scan(&rows).Error; err != nil {
		return nil, err
	}
	result := make(map[string]int64, len(rows))
	for _, row := range rows {
		result[row.Type] = row.Count
	}
	return result, nil
}

func (r *Repository) ActiveAccounts(ctx context.Context) ([]Account, error) {
	var items []Account
	err := r.db.WithContext(ctx).Where("status NOT IN ?", []string{"禁用", "异常"}).Order("id").Find(&items).Error
	return items, err
}

// NextTextAccount 取最久未使用的可用账号；types 为 nil 表示不限套餐
func (r *Repository) NextTextAccount(ctx context.Context, types []string, excludedEmails []string) (Account, error) {
	db := r.db.WithContext(ctx).Where("access_token <> '' AND status NOT IN ?", []string{"禁用", "异常"})
	if types != nil {
		db = db.Where("type IN ?", types)
	}
	if len(excludedEmails) > 0 {
		db = db.Where("email NOT IN ?", excludedEmails)
	}
	var item Account
	if err := db.Order("COALESCE(last_used_at, '') ASC, id ASC").First(&item).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Account{}, ErrNotFound
		}
		return Account{}, err
	}
	return item, nil
}

func (r *Repository) AccountByEmail(ctx context.Context, email string) (Account, error) {
	var item Account
	err := r.db.WithContext(ctx).Where("email = ?", email).First(&item).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Account{}, ErrNotFound
	}
	return item, err
}

func (r *Repository) AccountByID(ctx context.Context, id int64) (Account, error) {
	var item Account
	err := r.db.WithContext(ctx).Where("id = ?", id).First(&item).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Account{}, ErrNotFound
	}
	return item, err
}

func (r *Repository) SaveAccounts(ctx context.Context, items []Account) (int, int, error) {
	added, updated := 0, 0
	nowUnix := time.Now().UTC().Unix()
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, item := range items {
			if item.Status == "" || item.Status == "限流" {
				item.Status = "正常"
			}
			var current Account
			err := tx.Where("email = ?", item.Email).First(&current).Error
			if err == nil {
				fields := []string{"access_token", "refresh_token", "id_token", "user_id", "account_id", "type", "is_codex", "proxy", "last_refresh_at", "last_error"}
				// 同邮箱重新导入了不同的 access_token 时重置健康态，避免旧成功计数掩盖新凭据风险。
				if item.AccessToken != current.AccessToken {
					item.HealthState = AccountHealthPending
					item.LastVerifiedAt = 0
					if item.NextCheckAt <= 0 {
						item.NextCheckAt = nowUnix + AccountHealthObserveWindowSecs
					}
					item.HealthFailures = 0
					fields = append(fields, "health_state", "last_verified_at", "next_check_at", "health_failures")
				}
				if err := tx.Model(&current).Select(fields).Updates(&item).Error; err != nil {
					return err
				}
				updated++
				continue
			} else if errors.Is(err, gorm.ErrRecordNotFound) {
				if item.HealthState == "" {
					if item.Success > 0 {
						item.HealthState = AccountHealthVerified
						if item.LastVerifiedAt == 0 {
							item.LastVerifiedAt = nowUnix
						}
					} else {
						item.HealthState = AccountHealthPending
						if item.NextCheckAt == 0 {
							nextAt := nowUnix + AccountHealthObserveWindowSecs
							if item.CreatedAt != "" {
								if created, parseErr := time.Parse(time.RFC3339, item.CreatedAt); parseErr == nil && nowUnix-created.Unix() >= AccountHealthObserveWindowSecs {
									nextAt = nowUnix
								} else if created, parseErr := time.Parse("2006-01-02 15:04:05", item.CreatedAt); parseErr == nil && nowUnix-created.Unix() >= AccountHealthObserveWindowSecs {
									nextAt = nowUnix
								}
							}
							item.NextCheckAt = nextAt
						}
					}
				}
				added++
			} else {
				return err
			}
			if err := tx.Save(&item).Error; err != nil {
				return err
			}
		}
		return nil
	})
	return added, updated, err
}

func (r *Repository) DeleteAccounts(ctx context.Context, emails []string) (int64, error) {
	result := r.db.WithContext(ctx).Where("email IN ?", emails).Delete(&Account{})
	return result.RowsAffected, result.Error
}

// DeleteAccountIfTokenMatches 仅当数据库中该账号仍持有失效的 failedToken 时原子删除，
// 防止并发刷新或重新导入的新凭据被旧 401 响应误删。
func (r *Repository) DeleteAccountIfTokenMatches(ctx context.Context, id int64, failedToken string) (bool, error) {
	result := r.db.WithContext(ctx).
		Where("id = ? AND access_token = ?", id, failedToken).
		Delete(&Account{})
	return result.RowsAffected > 0, result.Error
}

func (r *Repository) UpdateAccount(ctx context.Context, email string, values map[string]any) (Account, error) {
	result := r.db.WithContext(ctx).Model(&Account{}).Where("email = ?", email).Updates(values)
	if result.Error != nil {
		return Account{}, result.Error
	}
	if result.RowsAffected == 0 {
		return Account{}, ErrNotFound
	}
	return r.AccountByEmail(ctx, email)
}

func (r *Repository) ReplaceAccountToken(ctx context.Context, email string, item Account) (Account, error) {
	values := map[string]any{
		"access_token":    item.AccessToken,
		"refresh_token":   item.RefreshToken,
		"id_token":        item.IDToken,
		"email":           item.Email,
		"user_id":         item.UserID,
		"account_id":      item.AccountID,
		"type":            item.Type,
		"is_codex":        item.IsCodex,
		"proxy":           item.Proxy,
		"last_refresh_at": item.LastRefreshAt,
		"last_error":      item.LastError,
	}
	result := r.db.WithContext(ctx).Model(&Account{}).Where("email = ?", email).Updates(values)
	if result.Error != nil {
		return Account{}, result.Error
	}
	if result.RowsAffected == 0 {
		return Account{}, ErrNotFound
	}
	return r.AccountByEmail(ctx, email)
}

// ReplaceAccountTokenIfMatches 仅当数据库当前 access_token 仍是 oldAccessToken 时写入新凭据，
// 防止并发导入或刷新被旧结果覆盖。
func (r *Repository) ReplaceAccountTokenIfMatches(ctx context.Context, id int64, oldAccessToken string, item Account) (Account, bool, error) {
	values := map[string]any{
		"access_token":    item.AccessToken,
		"refresh_token":   item.RefreshToken,
		"id_token":        item.IDToken,
		"user_id":         item.UserID,
		"account_id":      item.AccountID,
		"type":            item.Type,
		"is_codex":        item.IsCodex,
		"last_refresh_at": item.LastRefreshAt,
		"last_error":      item.LastError,
	}
	result := r.db.WithContext(ctx).Model(&Account{}).Where("id = ? AND access_token = ?", id, oldAccessToken).Updates(values)
	if result.Error != nil {
		return Account{}, false, result.Error
	}
	current, err := r.AccountByID(ctx, id)
	if err != nil {
		return Account{}, false, err
	}
	return current, result.RowsAffected > 0, nil
}

// MarkAccountAbnormalIfTokenMatches 仅当账号当前仍使用失效的 token 时标记为异常，避免旧请求覆盖新刷新的凭据。
func (r *Repository) MarkAccountAbnormalIfTokenMatches(ctx context.Context, id int64, failedToken string, lastError string) (bool, error) {
	values := map[string]any{"status": "异常"}
	if lastError != "" {
		values["last_error"] = lastError
	}
	result := r.db.WithContext(ctx).Model(&Account{}).
		Where("id = ? AND access_token = ? AND status <> ?", id, failedToken, "禁用").
		Updates(values)
	return result.RowsAffected > 0, result.Error
}

func (r *Repository) TouchAccount(ctx context.Context, email string, now string) error {
	result := r.db.WithContext(ctx).Model(&Account{}).Where("email = ?", email).Update("last_used_at", now)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *Repository) ResetAccountImageInflight(ctx context.Context) error {
	return r.db.WithContext(ctx).Model(&Account{}).
		Where("image_inflight > 0 OR upload_inflight > 0").
		Updates(map[string]any{
			"image_inflight":  0,
			"upload_inflight": 0,
		}).Error
}

// RecoverLegacyLimitedAccounts 将历史版本因 120 倒扣写死为 status="限流" 的账号迁移到动态冷却体系：
// 恢复持久状态为 "正常" 并置入单并发过期探活态（image_cooldown_until=1），同时保留 quota/remaining=120 便于紧急回滚旧镜像。
// 新逻辑不再向 DB 写入 status="限流"，因此仅对历史遗留行生效。
func (r *Repository) RecoverLegacyLimitedAccounts(ctx context.Context) error {
	return r.db.WithContext(ctx).Model(&Account{}).
		Where("status = ?", "限流").
		Updates(map[string]any{
			"status":               "正常",
			"image_cooldown_until": gorm.Expr("CASE WHEN image_cooldown_until = 0 THEN 1 ELSE image_cooldown_until END"),
			"quota":                gorm.Expr("CASE WHEN quota <= 0 THEN 120 ELSE quota END"),
			"remaining":            gorm.Expr("CASE WHEN remaining <= 0 THEN 120 ELSE remaining END"),
		}).Error
}

func (r *Repository) ClearAccountCooldown(ctx context.Context, email string) (Account, error) {
	values := map[string]any{
		"image_cooldown_until":   0,
		"upload_cooldown_until":  0,
		"cooldown_reason":        nil,
		"image_cooldown_streak":  0,
		"upload_cooldown_streak": 0,
	}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&Account{}).Where("email = ?", email).Updates(values)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrNotFound
		}
		return tx.Model(&Account{}).Where("email = ? AND status = ?", email, "限流").Update("status", "正常").Error
	})
	if err != nil {
		return Account{}, err
	}
	return r.AccountByEmail(ctx, email)
}

// BootstrapAccountHealthStates 为升级前的存量账号平滑初始化健康状态（幂等）：
// - 已有成功记录（success > 0）的存量号直接标为 verified，避免重启后老号被降权；
// - 零成功存量号保持 pending 且 next_check_at 立即到期，交由后台独立健康巡检消化。
func (r *Repository) BootstrapAccountHealthStates(ctx context.Context, now time.Time) error {
	nowUnix := now.UTC().Unix()
	if err := r.db.WithContext(ctx).Model(&Account{}).
		Where("(health_state = '' OR (health_state = ? AND last_verified_at = 0 AND next_check_at = 0)) AND success > 0", AccountHealthPending).
		Updates(map[string]any{
			"health_state":     AccountHealthVerified,
			"last_verified_at": nowUnix,
			"health_failures":  0,
		}).Error; err != nil {
		return err
	}
	return r.db.WithContext(ctx).Model(&Account{}).
		Where("health_state = '' AND success = 0").
		Updates(map[string]any{
			"health_state": AccountHealthPending,
		}).Error
}

// ClaimDueHealthCheckAccounts 原子认领到期需要健康检查的正常账号：
// 通过条件 UPDATE 将 next_check_at 推进至 leaseUntil，防止并发或多实例重复探测同一账号。
func (r *Repository) ClaimDueHealthCheckAccounts(ctx context.Context, nowUnix int64, leaseUntil int64, limit int) ([]Account, error) {
	if limit < 1 {
		limit = 8
	}
	var candidates []struct {
		ID          int64
		NextCheckAt int64
	}
	err := r.db.WithContext(ctx).Model(&Account{}).
		Select("id", "next_check_at").
		Where(
			"status = ? AND email IS NOT NULL AND email <> '' AND ((health_state IN ? AND next_check_at <= ?) OR (health_state = ? AND next_check_at > 0 AND next_check_at <= ?))",
			"正常",
			[]string{AccountHealthPending, AccountHealthSuspect},
			nowUnix,
			AccountHealthVerified,
			nowUnix,
		).
		Order("CASE health_state WHEN 'pending' THEN 0 WHEN 'suspect' THEN 1 ELSE 2 END ASC, next_check_at ASC, id ASC").
		Limit(limit * 3).
		Find(&candidates).Error
	if err != nil {
		return nil, err
	}
	claimed := make([]Account, 0, min(limit, len(candidates)))
	for _, c := range candidates {
		if len(claimed) >= limit {
			break
		}
		res := r.db.WithContext(ctx).Model(&Account{}).
			Where("id = ? AND status = ? AND next_check_at = ?", c.ID, "正常", c.NextCheckAt).
			Update("next_check_at", leaseUntil)
		if res.Error != nil {
			return claimed, res.Error
		}
		if res.RowsAffected == 0 {
			continue
		}
		item, err := r.AccountByID(ctx, c.ID)
		if err != nil {
			continue
		}
		claimed = append(claimed, item)
	}
	return claimed, nil
}

// RecordAccountHealthVerified 仅当数据库仍持有 checkedToken 时原子标记为 verified，防止旧巡检覆盖新凭据。
func (r *Repository) RecordAccountHealthVerified(ctx context.Context, id int64, checkedToken string, nowUnix int64, nextCheckAt int64) (bool, error) {
	res := r.db.WithContext(ctx).Model(&Account{}).
		Where("id = ? AND access_token = ? AND status = ?", id, checkedToken, "正常").
		Updates(map[string]any{
			"health_state":     AccountHealthVerified,
			"last_verified_at": nowUnix,
			"next_check_at":    nextCheckAt,
			"health_failures":  0,
		})
	return res.RowsAffected > 0, res.Error
}

// RecordAccountHealthSuspect 仅当数据库仍持有 checkedToken 时标记为 suspect 并退避复检（绝不标异常或删号）。
func (r *Repository) RecordAccountHealthSuspect(ctx context.Context, id int64, checkedToken string, nextCheckAt int64, lastError string) (bool, error) {
	values := map[string]any{
		"health_state":    AccountHealthSuspect,
		"next_check_at":   nextCheckAt,
		"health_failures": gorm.Expr("health_failures + 1"),
	}
	if lastError != "" {
		values["last_error"] = lastError
	}
	res := r.db.WithContext(ctx).Model(&Account{}).
		Where("id = ? AND access_token = ? AND status = ?", id, checkedToken, "正常").
		Updates(values)
	return res.RowsAffected > 0, res.Error
}

func (r *Repository) AccountSummary(ctx context.Context) (map[string]int64, error) {
	return r.AccountSummaryWithLimit(ctx, 0, time.Now().UTC())
}

func (r *Repository) AccountSummaryWithLimit(ctx context.Context, dailyLimit int, now time.Time) (map[string]int64, error) {
	items, err := r.Accounts(ctx)
	if err != nil {
		return nil, err
	}
	result := map[string]int64{
		"total":           int64(len(items)),
		"active":          0,
		"limited":         0,
		"abnormal":        0,
		"disabled":        0,
		"quota":           0,
		"verified_active": 0,
		"verified_quota":  0,
		"pending_count":   0,
		"suspect_count":   0,
		"inflight":        0,
		"today_images":    0,
		"daily_limit":     int64(dailyLimit),
	}
	for _, a := range items {
		result["inflight"] += int64(a.ImageInflight)
		todayCount := a.TodayImageCount(now)
		result["today_images"] += int64(todayCount)
		switch a.Status {
		case "正常":
			health := a.NormalizedHealthState()
			if health == AccountHealthPending {
				result["pending_count"]++
			} else if health == AccountHealthSuspect {
				result["suspect_count"]++
			}
			_, kind := a.EffectiveStatus(dailyLimit, now)
			if kind != "" {
				result["limited"]++
			} else {
				result["active"]++
				avail := int64(max(0, a.Remaining))
				if dailyLimit > 0 {
					avail = int64(max(0, dailyLimit-todayCount))
				}
				result["quota"] += avail
				if health == AccountHealthVerified {
					result["verified_active"]++
					result["verified_quota"] += avail
				}
			}
		case "限流":
			result["limited"]++
		case "异常":
			result["abnormal"]++
		case "禁用":
			result["disabled"]++
		}
	}
	return result, nil
}
