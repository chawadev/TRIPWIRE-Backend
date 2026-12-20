// Command server is the Tripwire backend entrypoint.
//
// Startup order:
//  1. Load .env (ignored if absent — real env vars still work).
//  2. Initialise the structured logger.
//  3. Connect to MongoDB.
//  4. Build repositories → services → handlers per domain.
//  5. Register routes and start the HTTP server.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"

	"tripwireserver/internal/config"
	"tripwireserver/internal/database"
	"tripwireserver/internal/decisions"
	"tripwireserver/internal/discovery"
	"tripwireserver/internal/findings"
	"tripwireserver/internal/integrations/gemini"
	"tripwireserver/internal/integrations/jira"
	"tripwireserver/internal/jobs"
	"tripwireserver/internal/middleware"
	"tripwireserver/internal/monitor"
	"tripwireserver/internal/notify"
	"tripwireserver/internal/routes"
	"tripwireserver/internal/tenants"
	"tripwireserver/internal/tripwires"
	"tripwireserver/internal/util"
)

func main() {
	// .env is convenient locally; in deployed environments the real env vars
	// take precedence, so a missing file is not an error.
	if err := godotenv.Load(); err != nil {
		log.Println("no .env file found, using environment variables")
	}

	cfg := config.Load()
	util.Init(cfg.LogLevel, cfg.LogFormat)

	ctx := context.Background()

	mongoClient, db, err := database.Connect(ctx, cfg.MongoURI, cfg.MongoDB)
	if err != nil {
		util.Error("failed to connect to mongodb", "error", err)
		os.Exit(1)
	}
	defer func() {
		disconnectCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := mongoClient.Disconnect(disconnectCtx); err != nil {
			util.Error("mongo disconnect failed", "error", err)
		}
	}()

	// --- Tenants domain ---
	// One tenant per Forge installation, keyed by cloudId. The middleware
	// auto-registers tenants on first authenticated contact and scopes every
	// downstream query via context.
	tenantRepo := tenants.NewRepository(db)
	if err := tenantRepo.EnsureIndexes(ctx); err != nil {
		util.Warn("failed to ensure tenant indexes", "error", err)
	}
	tenantHandler := tenants.NewHandler(tenantRepo)

	// --- Decisions domain ---
	decisionRepo := decisions.NewRepository(db)
	if err := decisionRepo.EnsureIndexes(ctx); err != nil {
		util.Warn("failed to ensure decision indexes", "error", err)
	}
	decisionSvc := decisions.NewService(decisionRepo)
	decisionHandler := decisions.NewHandler(decisionSvc)

	// --- Jira integration (optional: only wired when credentials exist) ---
	var jiraService *jira.Service
	var jiraHandler *jira.Handler
	if cfg.JiraConfigured() {
		jiraClient, err := jira.NewClient(jira.Config{
			BaseURL:    cfg.JiraBaseURL,
			Email:      cfg.JiraEmail,
			APIToken:   cfg.JiraAPIToken,
			APIVersion: cfg.JiraAPIVersion,
		})
		if err != nil {
			util.Error("failed to create jira client", "error", err)
			os.Exit(1)
		}
		jiraService = jira.NewService(jiraClient)
		jiraHandler = jira.NewHandler(jiraService)
		util.Info("jira integration enabled", "site", cfg.JiraBaseURL)
	} else {
		util.Warn("jira credentials not configured; /integrations/jira routes disabled")
	}

	// --- Discovery domain ---
	// Needs Mongo (always present) + Jira service. Gemini is optional: without
	// it, GET /discovery still works and POST /sync returns 503.
	discoveryRepo := discovery.NewRepository(db)
	if err := discoveryRepo.EnsureIndexes(ctx); err != nil {
		util.Warn("failed to ensure discovery indexes", "error", err)
	}

	var geminiClient *gemini.Client
	if cfg.GeminiConfigured() {
		geminiClient, err = gemini.NewClient(gemini.Config{
			APIKey: cfg.GeminiAPIKey,
			Model:  cfg.GeminiModel,
		})
		if err != nil {
			util.Error("failed to create gemini client", "error", err)
			os.Exit(1)
		}
		util.Info("gemini integration enabled", "model", cfg.GeminiModel)
	} else {
		util.Warn("gemini api key not configured; /integrations/jira/sync will return 503")
	}

	// Pass nil as the interface (not a typed nil pointer) so the service's
	// "gemini == nil" check works correctly.
	var geminiGen discovery.Generator
	if geminiClient != nil {
		geminiGen = geminiClient
	}

	discoverySvc := discovery.NewService(discoveryRepo, jiraService, geminiGen, decisionSvc, tenantRepo, cfg.JiraProjectKey)
	discoveryHandler := discovery.NewHandler(discoverySvc)

	// --- Tripwires domain ---
	// Tripwires live embedded on decision docs; generation needs Gemini.
	tripwireSvc := tripwires.NewService(decisionSvc, geminiGen)
	tripwireHandler := tripwires.NewHandler(tripwireSvc)

	// --- Monitor domain (evaluation engine + scheduler + alerts) ---
	// One central scheduler evaluates stored evidence every 5 minutes across
	// all tenants; the same engine backs the manual evaluate endpoint.
	monitorStateRepo := monitor.NewStateRepository(db)
	if err := monitorStateRepo.EnsureIndexes(ctx); err != nil {
		util.Warn("failed to ensure monitor state indexes", "error", err)
	}
	// Durable notification queue: monitor enqueues jobs (never blocks on
	// SMTP); the worker below drains them with retries.
	jobRepo := notify.NewJobRepository(db)
	if err := jobRepo.EnsureIndexes(ctx); err != nil {
		util.Warn("failed to ensure notification job indexes", "error", err)
	}
	queueNotifier := notify.NewQueueNotifier(jobRepo)

	// Direct SMTP mailer — used ONLY by the delivery worker. nil when SMTP
	// isn't configured; queued jobs then wait as pending, not lost.
	var smtpMailer *notify.Mailer
	if m := notify.New(notify.LoadConfig()); m != nil {
		smtpMailer = m
		util.Info("email notifications enabled", "host", notify.LoadConfig().Host)
	} else {
		util.Warn("smtp not configured; alert emails will queue until configured")
	}
	notifyCfg := notify.LoadConfig()
	var workerSender notify.Sender
	if smtpMailer != nil {
		workerSender = smtpMailer
	}
	notifyWorker := notify.NewWorker(jobRepo, workerSender, notifyCfg)
	notifyHandler := notify.NewHandler(jobRepo)

	monitorSvc := monitor.NewService(decisionRepo, monitorStateRepo, discoveryRepo, geminiGen, queueNotifier, tenantRepo)
	monitorHandler := monitor.NewHandler(monitorSvc)

	// Job status store: lets the frontend poll real progress of the
	// background pipelines (evidence sync, post-confirm generation,
	// tripwire evaluation) via GET /api/v1/jobs/status.
	jobStore := jobs.NewStore()
	jobsHandler := jobs.NewHandler(jobStore)
	discoverySvc.SetJobStore(jobStore)

	// Event-driven path: fresh Jira evidence triggers evaluation for the
	// tenant that just synced (in addition to the 5-minute reconciliation).
	discoverySvc.SetPostSyncHook(func(hctx context.Context) {
		tid := tenants.FromContext(hctx)
		if tid == "" {
			return
		}
		job := jobStore.Begin(tid, "evaluation")
		job.Stage("Evaluating tripwires", "Checking stored evidence against active tripwires")
		if _, err := monitorSvc.EvaluateTenant(hctx, tid); err != nil {
			job.Finish(err, "")
			util.Warn("post-sync evaluation failed", "tenant", tid, "error", err)
			return
		}
		job.Finish(nil, "")
	})

	// Auto-pipeline: confirming a discovery candidate immediately generates
	// tripwires for the new decision, then evaluates the tenant's tripwires
	// so violations surface (and email) without a manual click.
	discoverySvc.SetPostConfirmHook(func(cctx context.Context, decisionID, tenantID string) {
		if tenantID == "" {
			tenantID = tenants.FromContext(cctx)
		}
		if tenantID == "" || decisionID == "" {
			return
		}
		job := jobStore.Begin(tenantID, "decision-setup")
		job.Stage("Generating tripwires", "Analyzing the decision's assumptions for monitorable conditions")
		tws, err := tripwireSvc.Generate(cctx, decisionID)
		switch {
		case errors.Is(err, tripwires.ErrNothingToMonitor):
			job.Finish(nil, "No monitorable assumptions — add a tripwire manually from the decision page.")
			return
		case err != nil:
			job.Finish(err, "")
			util.Warn("post-confirm tripwire generation failed", "decision", decisionID, "error", err)
			return
		}
		job.Stage("Tripwires generated", fmt.Sprintf("%d active — evaluating against latest evidence", len(tws)))
		if _, err := monitorSvc.EvaluateTenant(cctx, tenantID); err != nil {
			job.Finish(err, "")
			util.Warn("post-confirm evaluation failed", "tenant", tenantID, "error", err)
			return
		}
		job.Finish(nil, "")
	})

	// --- HTTP server ---
	if cfg.LogLevel != "debug" {
		gin.SetMode(gin.ReleaseMode)
	}
	r := gin.New()
	r.Use(middleware.Logger(), middleware.CORS())
	// Tenant resolution runs before any domain handler: it authenticates the
	// caller (Forge shared secret, or dev header in development) and stamps
	// the tenant id onto the request context for all repositories.
	r.Use(tenants.Resolve(tenantRepo, cfg.ForgeSharedSecret, cfg.AppEnv))
	routes.Register(r, routes.Deps{
		Decisions: decisionHandler,
		Jira:      jiraHandler,
		Discovery: discoveryHandler,
		Tripwires: tripwireHandler,
		Monitor:   monitorHandler,
		Notify:    notifyHandler,
		Jobs:      jobsHandler,
		Tenants:   tenantHandler,
		Findings:  findings.NewHandler(decisionSvc),
	})

	// Central evaluation scheduler — one ticker for the whole deployment.
	schedCtx, schedCancel := context.WithCancel(context.Background())
	defer schedCancel()
	go monitorSvc.RunScheduler(schedCtx, 5*time.Minute)
	// Email delivery worker — drains notification_jobs every 30s.
	go notifyWorker.Run(schedCtx, 30*time.Second)

	srv := &http.Server{
		Addr:              cfg.Port,
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Graceful shutdown on SIGINT/SIGTERM so in-flight requests can finish.
	go func() {
		util.Info("server listening", "port", cfg.Port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			util.Error("server failed", "error", err)
			os.Exit(1)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	util.Info("shutting down server")
	schedCancel()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		util.Error("graceful shutdown failed", "error", err)
	}
}
