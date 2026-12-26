package service

import (
	"context"
	"time"

	"github.com/basketikun/chatgpt2api/internal/config"
)

type Scheduler struct {
	accounts *AccountService
	images   *ImageService
	uploads  *UploadService
	tasks    *TaskService
	logs     *LogService
	config   *config.Config
}

func NewScheduler(accounts *AccountService, images *ImageService, uploads *UploadService, tasks *TaskService, logs *LogService, config *config.Config) *Scheduler {
	return &Scheduler{accounts: accounts, images: images, uploads: uploads, tasks: tasks, logs: logs, config: config}
}
func (s *Scheduler) Run(ctx context.Context) {
	_ = s.accounts.BootstrapHealthStates(ctx)
	go s.refreshAccounts(ctx)
	go s.probeAccountHealth(ctx)
	go s.cleanupImages(ctx)
}

func (s *Scheduler) probeAccountHealth(ctx context.Context) {
	const (
		probeInterval = 30 * time.Second
		minWakeGap    = 5 * time.Second
	)
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()
	lastRun := time.Time{}
	wake := s.accounts.HealthWake()
	for {
		if ctx.Err() != nil {
			return
		}
		s.accounts.RunHealthProbeBatch(ctx)
		lastRun = time.Now()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-wake:
			if wait := minWakeGap - time.Since(lastRun); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
		}
	}
}
func (s *Scheduler) refreshAccounts(ctx context.Context) {
	ticker := time.NewTicker(time.Duration(s.config.Account.RefreshIntervalMinute) * time.Minute)
	defer ticker.Stop()
	for {
		s.accounts.RefreshScheduled(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
func (s *Scheduler) cleanupImages(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Minute)
	defer ticker.Stop()
	for {
		s.images.CleanupExpired(ctx)
		if s.uploads != nil {
			s.uploads.CleanupExpired(ctx)
		}
		s.images.Cleanup(ctx, int64(s.config.Image.MinFreeMB), false)
		s.tasks.CleanupExpired(ctx)
		s.logs.CleanupExpired(ctx, time.Now().AddDate(0, 0, -s.config.Image.RetentionDays))
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
