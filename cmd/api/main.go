package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"whatsapp-ai-caller-server/internal/activity"
	"whatsapp-ai-caller-server/internal/agents"
	"whatsapp-ai-caller-server/internal/auth"
	"whatsapp-ai-caller-server/internal/broadcasts"
	"whatsapp-ai-caller-server/internal/calls"
	"whatsapp-ai-caller-server/internal/callsummary"
	"whatsapp-ai-caller-server/internal/config"
	"whatsapp-ai-caller-server/internal/db"
	"whatsapp-ai-caller-server/internal/embeddings"
	"whatsapp-ai-caller-server/internal/knowledgebases"
	"whatsapp-ai-caller-server/internal/phonenumbers"
	"whatsapp-ai-caller-server/internal/pinecone"
	"whatsapp-ai-caller-server/internal/routes"
	"whatsapp-ai-caller-server/internal/tools"
	"whatsapp-ai-caller-server/internal/users"
	"whatsapp-ai-caller-server/internal/voiceusage"
	"whatsapp-ai-caller-server/internal/whatsapplogin"

	// Blank import of the generated Swagger docs. The package is created by
	// running: swag init -g cmd/api/main.go
	_ "whatsapp-ai-caller-server/docs"
)

// @title           WhatsApp AI Caller API
// @version         1.0
// @description     Backend API foundation for the WhatsApp AI Voice Caller application.

// @host            localhost:8080
// @BasePath        /
// @schemes         http
// @securityDefinitions.apikey BearerAuth
// @in header
// @name Authorization
func main() {
	// Match high-resolution timestamps so logs can be correlated precisely
	// during live verification.
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	// Tee logs to a file for offline debugging.
	logOutput := io.Writer(os.Stderr)
	if logFile, err := os.OpenFile("tmp/server.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		logOutput = io.MultiWriter(os.Stderr, logFile)
		defer logFile.Close()
	}
	log.SetOutput(logOutput)

	// Load configuration from .env / environment variables.
	cfg := config.Load()

	// User activity (sign-ins, QR scans) is always logged. Everything else —
	// every request, whatsmeow's internals — only with VERBOSE_LOGS=true. This
	// must run before any component logger is built, since whatsmeow's loggers
	// keep whatever writer the standard logger had when they were made.
	activity.SetOutput(logOutput)
	if !cfg.VerboseLogs {
		log.SetOutput(io.Discard)
	}
	routeSignalLogs()
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		fatalf("database connection failed: %v", err)
	}
	defer pool.Close()
	// Keep the pool's idle connections live so the first request (or inbound
	// call) after a quiet spell does not pay for reviving them.
	db.KeepPoolWarm(ctx, pool)

	// No migrations here: this database is shared with whiskey-bailey-server,
	// whose Prisma migrations (whiskey-bailey-server/prisma) own the whole
	// schema, this server's voice tables included.

	// Save each activity line under its user too (the activity_logs table).
	activityRepo := activity.NewRepository(pool)
	activity.UseStore(activityRepo)

	// QR logins the last instance was running when it stopped never got an
	// outcome; close them out. 15 minutes is well past any live login's ~3.
	if settled, err := activityRepo.SettleAbandonedAttempts(ctx, 15*time.Minute); err != nil {
		log.Printf("activity: settle abandoned QR attempts failed: %v", err)
	} else if settled > 0 {
		activity.Printf("closed %d QR scan attempt(s) a restart left open", settled)
	}

	if err := auth.Init(cfg.ClerkSecretKey); err != nil {
		fatalf("clerk configuration failed: %v", err)
	}

	agentsRepo := agents.NewRepository(pool)
	// Every new account starts with a paused starter voice agent, created in
	// the same transaction as the user.
	usersRepo := users.NewRepository(pool, agentsRepo.CreateDefault)
	phoneNumbersRepo := phonenumbers.NewRepository(pool)
	callsRepo := calls.NewRepository(pool)
	// Every saved call transcript gets a Gemini-written summary (calls.summary).
	callSummarizer := callsummary.New(callsRepo)
	callsRepo.OnTranscriptSaved(callSummarizer.AfterTranscript)
	if !callSummarizer.Enabled() {
		log.Printf("callsummary: GEMINI_API_KEY not set; call summaries are off")
	}
	knowledgeBasesRepo := knowledgebases.NewRepository(pool)
	toolsRepo := tools.NewRepository(pool)
	broadcastsRepo := broadcasts.NewRepository(pool)

	// Knowledge base indexing and the retrieval that reads it back. Both upstreams
	// are constructed unconditionally; missing credentials leave the indexer
	// disabled, which only the endpoints that index anything refuse over.
	//
	// The indexer and the retriever deliberately share one embedding client: a
	// query is only comparable to the chunks it searches when both were embedded
	// by the same model at the same width.
	knowledgeEmbedder := embeddings.New(embeddings.Config{
		APIKey:     cfg.OpenAIAPIKey,
		Model:      cfg.OpenAIEmbeddingModel,
		Dimensions: cfg.PineconeIndexDimension,
	})
	knowledgeVectors := pinecone.New(pinecone.Config{
		APIKey:    cfg.PineconeAPIKey,
		IndexHost: cfg.PineconeIndexHost,
		IndexName: cfg.PineconeIndexName,
		Dimension: cfg.PineconeIndexDimension,
	})
	knowledgeBaseIndexer := knowledgebases.NewIndexer(knowledgeBasesRepo, knowledgeEmbedder, knowledgeVectors)
	// Uploaded images are read by a vision model on the same key.
	knowledgebases.SetImageReader(knowledgebases.NewOpenAIImageReader(cfg.OpenAIAPIKey))
	knowledgeBaseRetriever := knowledgebases.NewRetriever(knowledgeEmbedder, knowledgeVectors)
	if knowledgeBaseIndexer.Enabled() {
		log.Printf("knowledge base indexing enabled: %s -> pinecone index %q (%d dimensions)",
			cfg.OpenAIEmbeddingModel, cfg.PineconeIndexName, cfg.PineconeIndexDimension)
	} else {
		log.Printf("knowledge base indexing disabled: set OPENAI_API_KEY, PINECONE_API_KEY and PINECONE_INDEX_HOST to enable it")
	}

	whatsAppLoginManager, err := whatsapplogin.NewManager(ctx, cfg.DatabaseURL, phoneNumbersRepo, agentsRepo, callsRepo, knowledgeBaseRetriever)
	if err != nil {
		fatalf("WhatsApp login manager failed: %v", err)
	}
	defer whatsAppLoginManager.Close()

	// Every account gets 10 free voice minutes; calls stop once they are used.
	voiceUsageRepo := voiceusage.NewRepository(pool)
	whatsAppLoginManager.UseVoiceUsage(voiceUsageRepo)

	// Reconnect already-paired numbers so they keep receiving messages after a
	// restart, instead of sitting "connected" in the DB with no live client.
	whatsAppLoginManager.ResumeSessions(ctx)

	// Unlink companions no number accounts for: each one holds one of the
	// phone's four linked-device slots, and a full phone refuses the next scan.
	whatsAppLoginManager.SweepOrphanCompanions(ctx)

	// Bring back any paired number a deploy's instance handover left with no
	// live session here.
	whatsAppLoginManager.KeepNumbersConnected(ctx)

	// Broadcast auto-dialer: calls queued broadcast contacts one after another
	// from each broadcast agent's WhatsApp number.
	go broadcasts.NewDialer(pool, whatsAppLoginManager).Run(ctx)

	// Build the router with all middleware and routes.
	router := routes.NewRouter(routes.Dependencies{
		UsersRepo:                 usersRepo,
		AgentsRepo:                agentsRepo,
		PhoneNumbersRepo:          phoneNumbersRepo,
		CallsRepo:                 callsRepo,
		KnowledgeBasesRepo:        knowledgeBasesRepo,
		KnowledgeBaseIndexer:      knowledgeBaseIndexer,
		ToolsRepo:                 toolsRepo,
		VoiceUsageRepo:            voiceUsageRepo,
		BroadcastsRepo:            broadcastsRepo,
		CallSummarizer:            callSummarizer,
		WhatsAppLoginManager:      whatsAppLoginManager,
		ClerkWebhookSigningSecret: cfg.ClerkWebhookSigningSecret,
		CORSAllowedOrigins:        cfg.CORSAllowedOrigins,
		VerboseLogs:               cfg.VerboseLogs,
	})

	addr := ":" + cfg.Port

	log.Printf("WhatsApp AI Caller server starting")
	log.Printf("Listening on   http://localhost%s", addr)
	log.Printf("Swagger UI at  http://localhost%s/swagger/index.html", addr)
	activity.Printf("server started")

	startPprof()

	// Header and idle limits only: knowledge base uploads can take longer than
	// any whole-request deadline that would still be useful.
	server := &http.Server{
		Addr:              addr,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		<-ctx.Done()
		// systemd waits 30 s (TimeoutStopSec) before SIGKILL.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Printf("server shutdown failed: %v", err)
		}
	}()

	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		activity.Printf("server failed to start: %v", err)
	}
}

// fatalf stops the server on a startup failure. It writes through the activity
// log, which is never silenced, so the reason shows up whatever VERBOSE_LOGS is.
func fatalf(format string, args ...any) {
	activity.Printf(format, args...)
	os.Exit(1)
}
