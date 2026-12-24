package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/handler"
	"github.com/basketikun/chatgpt2api/internal/repository"
	"github.com/basketikun/chatgpt2api/internal/service"
	"github.com/gin-gonic/gin"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	cfg, err := config.Load("config.yaml")
	if err != nil {
		log.Fatal(err)
	}
	repo, err := repository.Open(cfg.DatabaseURL)
	if err != nil {
		log.Fatal(err)
	}
	defer repo.Close()
	proxyService := service.NewProxyService(cfg)
	accountService := service.NewAccountService(repo, proxyService)
	imageService := service.NewImageService(repo, cfg)
	uploadService := service.NewUploadService(cfg)
	logService := service.NewLogService(repo)
	conversationService := service.NewConversationService(repo)
	catalogService := service.NewCatalogService(accountService, proxyService, cfg)
	aiService := service.NewAIService(accountService, catalogService, imageService, logService, proxyService, cfg)
	audioService := service.NewAudioService(accountService, logService, proxyService, cfg)
	authService := service.NewAuthService(repo, cfg.APIKey)
	taskService := service.NewTaskService(repo, aiService, cfg)
	authHandler := handler.NewAuthHandler(authService, cfg.Version)
	systemHandler := handler.NewSystemHandler(cfg, proxyService)
	engine := gin.New()
	engine.Use(gin.Recovery(), handler.CORS, handler.LimitBody(cfg))
	authHandler.RegisterLogin(engine)
	systemHandler.RegisterVersion(engine)
	imageHandler := handler.NewImageHandler(imageService)
	imageHandler.RegisterPublic(engine)
	taskHandler := handler.NewTaskHandler(taskService, uploadService, imageService, cfg)
	identity := handler.Identity(authService)
	api := engine.Group("/api", identity)
	handler.NewConversationHandler(conversationService).RegisterRoutes(api)
	handler.NewUploadHandler(uploadService).RegisterRoutes(api)
	taskHandler.RegisterRoutes(api)
	admin := engine.Group("/api", identity, handler.Admin)
	handler.NewAccountHandler(accountService).RegisterRoutes(admin)
	authHandler.RegisterRoutes(admin)
	systemHandler.RegisterRoutes(admin)
	handler.NewOAuthHandler(service.NewOAuthService(proxyService), accountService).RegisterRoutes(admin)
	handler.NewSourceHandler(service.NewSourceService(repo, accountService, proxyService)).RegisterRoutes(admin)
	imageHandler.RegisterRoutes(admin)
	handler.NewLogHandler(logService).RegisterRoutes(admin)
	handler.NewOverviewHandler(service.NewOverviewService(repo)).RegisterRoutes(admin)
	handler.NewRegisterProxyHandler(cfg.RegisterSidecarURL, cfg.RegisterAuthKey).RegisterRoutes(admin)
	v1Limiter := handler.NewConcurrencyLimiter(cfg.Concurrency.MaxInflight, cfg.Concurrency.MaxInflightPerKey)
	engine.GET("/healthz", func(c *gin.Context) {
		pingCtx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		defer cancel()
		dbOK := repo.Ping(pingCtx) == nil
		inflight, maxInflight := v1Limiter.Stats()
		pool := repo.PoolStats()
		logPending, logDropped, logFailed := logService.Stats()
		status := http.StatusOK
		state := "ok"
		if !dbOK {
			status = http.StatusServiceUnavailable
			state = "degraded"
		}
		c.JSON(status, gin.H{
			"status":        state,
			"version":       cfg.Version,
			"db":            dbOK,
			"inflight":      inflight,
			"max_inflight":  maxInflight,
			"db_open_conns": pool.OpenConnections,
			"db_in_use":     pool.InUse,
			"log_pending":   logPending,
			"log_dropped":   logDropped,
			"log_failed":    logFailed,
		})
	})
	v1 := engine.Group("/v1", identity, v1Limiter.Middleware())
	handler.NewCatalogHandler(catalogService, cfg).RegisterRoutes(v1)
	handler.NewAIHandler(aiService, logService, uploadService, imageService, cfg).RegisterRoutes(v1)
	handler.NewAudioHandler(audioService, logService).RegisterRoutes(v1)
	engine.NoRoute(handler.Static("web"))
	repo.FailRunningTasks(context.Background(), time.Now().UTC())
	if err := repo.FailRunningLogs(context.Background(), time.Now().UTC()); err != nil {
		log.Printf("收敛历史运行中日志失败: %v", err)
	}
	repo.ResetAccountImageInflight(context.Background())
	if err := repo.RecoverLegacyLimitedAccounts(context.Background()); err != nil {
		log.Printf("恢复历史限流账号失败: %v", err)
	}

	scheduler := service.NewScheduler(accountService, imageService, uploadService, taskService, logService, cfg)
	scheduler.Run(ctx)
	server := &http.Server{
		Addr:              net.JoinHostPort(cfg.Bind, cfg.Port),
		Handler:           engine,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			log.Printf("HTTP 服务优雅停机超时: %v", err)
		}
		aiCtx, aiCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := aiService.Close(aiCtx); err != nil {
			log.Printf("AI 共享计算排空超时: %v", err)
		}
		aiCancel()
		proxyCtx, proxyCancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := proxyService.Close(proxyCtx); err != nil {
			log.Printf("代理清障任务排空超时: %v", err)
		}
		proxyCancel()
		authCtx, authCancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := authService.Close(authCtx); err != nil {
			log.Printf("鉴权异步写入排空超时: %v", err)
		}
		authCancel()
		logCloseCtx, logCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := logService.Close(logCloseCtx); err != nil {
			log.Printf("调用日志队列排空超时: %v", err)
		}
		logCancel()
	}()
	if err = server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-shutdownDone
}
