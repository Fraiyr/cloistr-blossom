package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"
	_ "github.com/mattn/go-sqlite3"
	"go.uber.org/zap"

	ginApi "git.aegis-hq.xyz/coldforge/cloistr-blossom/api/gin"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/cache"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/metrics"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/config"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/pkg/logging"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/service"
)

func main() {
	logging.CatchStandardLog()
	if os.Getenv(gin.EnvGinMode) == "" {
		gin.SetMode(gin.ReleaseMode) // debug mode prints paths past the logger
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	conf, err := config.NewConfig("config.yml")
	if err != nil {
		log.Fatalf("new config: %v", err)
	}

	logger, err := logging.NewLog(conf.LogLevel)
	if err != nil {
		logger.Warn("log_level not understood", zap.Error(err))
	}

	// Initialize cache (optional Redis/Dragonfly, falls back to in-memory)
	var appCache cache.Cache
	if conf.Cache.URL != "" {
		redisCache, err := cache.NewRedisCache(conf.Cache.URL, "blossom:")
		if err != nil {
			logger.Warn("failed to connect to the cache, using memory instead", zap.Error(err))
			appCache = cache.NewMemoryCache(100 * 1024 * 1024)
		} else {
			logger.Info("connected to the cache")
			appCache = redisCache
		}
	}

	// Initialize database with new configuration
	dbConfig := db.DBConfig{
		Driver:   conf.Database.Driver,
		Host:     conf.Database.Postgres.Host,
		Port:     conf.Database.Postgres.Port,
		User:     conf.Database.Postgres.User,
		Password: conf.Database.Postgres.Password,
		Database: conf.Database.Postgres.Database,
		SSLMode:  conf.Database.Postgres.SSLMode,

		MaxOpenConns: conf.Database.Postgres.MaxOpenConns,
	}

	// For SQLite, use the path as DSN
	if conf.Database.Driver == "sqlite" || conf.Database.Driver == "" {
		dbConfig.Driver = "sqlite"
		dbConfig.DSN = conf.GetDatabasePath()
	}

	database, err := db.NewDBWithConfig(dbConfig, "db/migrations")
	if err != nil {
		logger.Fatal(err.Error())
	}
	queries := db.New(database)

	services := service.New(
		ctx,
		database,
		queries,
		conf,
		appCache,
		logger,
	)
	if err := services.Init(ctx); err != nil {
		logger.Error(err.Error())
	}

	// Initialize metrics with default label values (so they show 0 instead of "no data")
	metrics.Init()

	// Start background metrics updater
	go updateMetricsPeriodically(ctx, services, queries)

	// Remove abandoned resumable uploads. Every replica runs it; they share
	// the store and skip what another already removed.
	if services.TusUploads() != nil {
		go service.RunTusExpirySweep(ctx, services.TusUploads(), time.Hour, logger)
	}

	api := ginApi.SetupRoutes(
		services,
		conf.CdnUrl,
		conf.AdminPubkey,
		conf,
		appCache,
		logger,
	)
	// A deploy sends SIGTERM: let running uploads finish instead of cutting
	// them off. ctx, which the workers use, ends only after that.
	stop, stopNotify := signal.NotifyContext(ctx, syscall.SIGTERM, os.Interrupt)
	defer stopNotify()
	go func() {
		inside := ginApi.NewHTTPServer(conf.InternalAddr, ginApi.SetupInsideRoutes(services, logger), logger)
		if err := ginApi.ListenAndServeUntil(stop, inside); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatal("inside http server stopped", zap.Error(err))
		}
	}()
	if err := ginApi.ListenAndServeUntil(stop, ginApi.NewHTTPServer(conf.ApiAddr, api, logger)); err != nil {
		logger.Fatal("http server stopped", zap.Error(err))
	}
	logger.Info("http server stopped after running requests finished")
}

// updateMetricsPeriodically updates Prometheus gauges with current stats
func updateMetricsPeriodically(ctx context.Context, services core.Services, queries *db.Queries) {
	// Update immediately on startup
	updateMetrics(ctx, services, queries)

	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			updateMetrics(ctx, services, queries)
		}
	}
}

func updateMetrics(ctx context.Context, services core.Services, queries *db.Queries) {
	// A failure shows as an old refresh time, which has its own alert.
	_ = services.Moderation().RefreshReportMetrics(ctx)
	_ = service.RefreshObjectRemovalMetrics(ctx, queries)

	stats, err := services.Stats().Get(ctx)
	if err != nil {
		return
	}

	metrics.StorageBytes.Set(float64(stats.BytesStored))
	metrics.StoredBlobs.Set(float64(stats.BlobCount))
	metrics.ActiveUsers.Set(float64(stats.PubkeyCount))
}
