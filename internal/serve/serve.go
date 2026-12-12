// Package serve is the Cairn server: it serves the web app, the /v1 REST/JSON
// API, the SSE streams, and the MCP server over one core package (ADR-0012).
// Run wires configuration, the Postgres pool, embedded schema migrations, and
// the object store, then serves HTTP.
//
// It is reached as `cairn serve` — the server is a subcommand of the one
// cairn binary, not a separate one (ADR-0031). Everything it does, including
// the CAIRN_* environment contract and the exit behaviour, is byte-for-byte
// what the former `cairnd` entry point did; only the invocation changed.
//
// The /v1 artifact routes land in SPEC-0002 story #10; this scaffold stands up
// the process, health check, and dependency wiring the rest of the API hangs on.
package serve

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/stump-wtf/cairn/internal/annotation"
	"github.com/stump-wtf/cairn/internal/config"
	"github.com/stump-wtf/cairn/internal/db"
	"github.com/stump-wtf/cairn/internal/event"
	"github.com/stump-wtf/cairn/internal/httpapi"
	"github.com/stump-wtf/cairn/internal/metrics"
	"github.com/stump-wtf/cairn/internal/objectstore"
	"github.com/stump-wtf/cairn/internal/operator"
	"github.com/stump-wtf/cairn/internal/outboundhook"
	"github.com/stump-wtf/cairn/internal/redact"
	"github.com/stump-wtf/cairn/internal/search"
	"github.com/stump-wtf/cairn/internal/sharetype"
	"github.com/stump-wtf/cairn/internal/store"
	"github.com/stump-wtf/cairn/internal/subscription"
)

// newSubscriptions builds the owned outbound subscription core (ADR-0029
// section 6, SPEC-0023 REQ "Owned Outbound Subscriptions"). A malformed
// CAIRN_ENCRYPTION_KEY fails boot; an unset one leaves subscriptions
// uncreatable and says so, and the server runs normally. The risky
// CAIRN_OUTBOUND_ALLOW_HTTP is loud when on (REQ "Subscription Target
// Safety"). Neither the key nor any target is logged.
func newSubscriptions(cfg *config.Config, pool *pgxpool.Pool, logger *slog.Logger) (*subscription.Service, error) {
	sealer, err := subscription.ParseKey(cfg.EncryptionKeyRaw)
	if err != nil {
		return nil, err
	}
	if sealer == nil {
		logger.Info("outbound subscriptions unavailable: " + subscription.KeyEnv + " is unset, so no subscription can be created or rotated")
	}
	if cfg.OutboundAllowHTTP {
		logger.Warn(subscription.AllowHTTPEnv + " is enabled: subscriptions may deliver signed events and capability URLs over plaintext http — never enable this in production")
	}
	return subscription.NewService(pool, subscription.Options{
		Sealer:  sealer,
		Policy:  newSubscriptionPolicy(cfg),
		PerUser: cfg.SubscriptionsPerUser,
		PerTeam: cfg.SubscriptionsPerTeam,
	}), nil
}

// newSubscriptionPolicy is the production target policy: https only unless
// CAIRN_OUTBOUND_ALLOW_HTTP, public addresses only, the system resolver. It
// never sets Policy.PermitAddr, which exists for tests; a test pins that.
func newSubscriptionPolicy(cfg *config.Config) *subscription.Policy {
	return &subscription.Policy{AllowHTTP: cfg.OutboundAllowHTTP}
}

// newOutboundEmitter builds the outbound emitter over the subscription core.
// There is no instance-wide target list, so it always exists: with no
// subscriptions it looks up nothing to deliver to.
//
// It returns the CONCRETE *outboundhook.Emitter rather than the
// store.CreationEmitter interface, deliberately: the delivery worker in Run
// calls Run(ctx), which the interface does not declare. The typed-nil hazard
// that caused cairn#201 is handled where it actually arises — at the
// store.Options boundary, where the concrete pointer enters an interface field.
func newOutboundEmitter(cfg *config.Config, subs *subscription.Service, logger *slog.Logger) *outboundhook.Emitter {
	return outboundhook.New(subs, subs.Policy(), cfg.BaseURL, logger)
}

// newStoreOptions assembles the store options, assigning the Emitter interface
// field ONLY when an emitter actually exists.
//
// This is the seam cairn#201 lived in. It previously read `Emitter: emitter`
// unconditionally, and store.Options.Emitter is an INTERFACE
// (store.CreationEmitter) while emitter is a *outboundhook.Emitter. An
// unconfigured deployment therefore handed over a non-nil interface wrapping a
// nil pointer: store's `s.emitter == nil` guard read false and every artifact
// create dispatched to a nil receiver. The panic landed AFTER the commit, so
// the row and blob were written and the caller still got a 500.
//
// Note the asymmetry with the `emitter != nil` check in the delivery worker:
// that one compares a concrete pointer and means what it looks like. This one
// would not, because the destination is an interface. Do not "unify" them.
//
// Extracted from run() so the decision is reachable from a test. Inline, it was
// not, which is why reverting the fix left cmd/cairnd's tests green.
func newStoreOptions(cfg *config.Config, emitter *outboundhook.Emitter) store.Options {
	opts := store.Options{
		MaxUploadBytes:  cfg.MaxUploadBytes,
		PreviewMaxBytes: cfg.PreviewMaxBytes,
	}
	if emitter != nil {
		opts.Emitter = emitter
	}
	return opts
}

// newRedactionScanner builds the ingest secret scanner (ADR-0023, SPEC-0017)
// from configuration. A build failure, such as an allowlist file that does not
// parse or names paths, is returned so cairnd stops before serving anything
// (RD-2): Cairn never runs with scanning silently disabled. store_unscanned is
// a risky opt-in, so it is announced at startup by name (RD-7).
//
// @joestump 09/25/2026 - Added for cairn#289. The wiring stories pass it to
// store, annotation, trajectory and webhook.
// @joestump 09/26/2026 - cairn#291 passes it to the comment and trace write
// paths through httpapi.Config.
// @joestump 09/26/2026 - The store consumes it (cairn#292; withRedaction).
func newRedactionScanner(cfg *config.Config, logger *slog.Logger) (*redact.Scanner, error) {
	s, err := redact.New(redact.Config{
		MaxScanBytes:  cfg.RedactionMaxScanBytes,
		Oversize:      redact.OversizePolicy(cfg.RedactionOversize),
		AllowlistFile: cfg.RedactionAllowlistFile,
	})
	if err != nil {
		return nil, fmt.Errorf("ingest redaction: %w", err)
	}
	if s.Oversize() == redact.OversizeStoreUnscanned {
		logger.Warn("CAIRN_REDACTION_OVERSIZE=store_unscanned: text fields over the scan cap are stored WITHOUT a credential scan (status not_scanned_oversize); unset it to reject them",
			"max_scan_bytes", s.MaxScanBytes())
	}
	return s, nil
}

// withRedaction wires the ingest secret scan into the artifact store
// (ADR-0023, SPEC-0017): the scanner every create runs, the share types that
// reject rather than mask (CAIRN_REDACTION_REJECT_TYPES), the metric each scan
// is counted in, and the logger the per-field store_unscanned WARN goes to.
//
// @joestump 09/26/2026 - Added for cairn#292.
func withRedaction(opts store.Options, cfg *config.Config, scanner *redact.Scanner, reg *metrics.Registry, logger *slog.Logger) store.Options {
	opts.Scanner = scanner
	opts.RedactionRejectTypes = cfg.RedactionRejectTypes
	opts.Metrics = reg
	opts.Logger = logger
	return opts
}

// newEventEmitter returns the lifecycle-event emitter the core services beyond
// the store receive (ADR-0022, SPEC-0016 EV-2), as a nil INTERFACE when no
// outbound emitter exists. The same typed-nil hazard as newStoreOptions
// (cairn#201) applies: httpapi.Config.Events and trajectory.Options.Emitter are
// event.Emitter interfaces, so assigning a nil *outboundhook.Emitter would make
// every "is an emitter installed?" guard read true.
func newEventEmitter(emitter *outboundhook.Emitter) event.Emitter {
	if emitter == nil {
		return nil
	}
	return emitter
}

// Run serves until ctx is cancelled (or the server fails), with the
// configuration the CAIRN_* environment carries. The caller owns signal
// handling: the `cairn serve` command passes the context cmd/cairn's main
// already binds to SIGINT/SIGTERM, and a startup error is returned rather
// than exited — the CLI's exit-code mapping (SPEC-0008) owns the process
// exit, not this package.
func Run(ctx context.Context, logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	// Build the ingest secret scanner before anything else starts, so a bad
	// redaction config stops startup (SPEC-0017 RD-2).
	scanner, err := newRedactionScanner(cfg, logger)
	if err != nil {
		return err
	}
	// One metrics registry for the process (ADR-0021). Not served until #256;
	// the services count into it from the start.
	metricsReg := metrics.New()

	approvalClass, err := annotation.NewApprovalClass(cfg.ApprovalReactions)
	if err != nil {
		return fmt.Errorf("config CAIRN_APPROVAL_REACTIONS: %w", err)
	}

	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	if err := db.Migrate(ctx, pool); err != nil {
		return err
	}

	obj, err := objectstore.NewMinIO(ctx, objectstore.MinIOConfig{
		Endpoint:  cfg.S3Endpoint,
		AccessKey: cfg.S3AccessKey,
		SecretKey: cfg.S3SecretKey,
		Bucket:    cfg.S3Bucket,
		Region:    cfg.S3Region,
		UseSSL:    cfg.S3UseSSL,
	})
	if err != nil {
		return err
	}

	// The lexical search index (ADR-0028, SPEC-0022 REQ-2). The write paths
	// enqueue into search_queue after their commits; this bounded pool drains it
	// into search_documents. It is not optional and it is not on a create's
	// path: with the workers stopped (or still catching up) creates keep
	// succeeding, and the backlog is indexed when they run again.
	indexer := search.New(pool, obj, search.Config{
		Workers:      cfg.SearchIndexWorkers,
		Language:     cfg.SearchLanguage,
		MaxBodyBytes: cfg.SearchMaxBodyBytes,
		Logger:       logger,
	})
	indexDone := make(chan struct{})
	go func() {
		defer close(indexDone)
		indexer.Run(ctx)
	}()

	// Outbound delivery (ADR-0017, SPEC-0012, ADR-0029 section 6): events go
	// to the owned subscriptions of the workspace that owns the artifact. One
	// hook at the store choke point covers every creation surface
	// (REST/web/CLI/MCP), and the annotation and trace services emit their
	// kinds through the same emitter (SPEC-0016 EV-2); delivery runs on its own
	// workers, reaper-style, and stops cleanly on shutdown.
	// Kept as the concrete *outboundhook.Emitter, not store.CreationEmitter:
	// the delivery worker below calls Run, which the interface does not declare.
	subs, err := newSubscriptions(cfg, pool, logger)
	if err != nil {
		return err
	}
	emitter := newOutboundEmitter(cfg, subs, logger)

	// The core service the transport adapters (REST/MCP/CLI) project. The
	// share-type registry (previewability, anchor affordances) defaults to the
	// process-wide sharetype.Default().
	// Artifact and bundle creates are scanned for credentials before anything
	// is stored (SPEC-0017 RD-1).
	storeOpts := withRedaction(newStoreOptions(cfg, emitter), cfg, scanner, metricsReg, logger)
	// Every creation surface shares one index seam, the same choke point the
	// lifecycle events use (SPEC-0022 REQ-2).
	storeOpts.Index = indexer
	svc := store.New(pool, obj, storeOpts)

	// The rest of what GET /metrics serves (SPEC-0014 REQ-1, REQ-2): the Go and
	// process collectors, and the storage/expiry collector that reads the two
	// aggregate queries at scrape time. Registered here, once, because
	// registering a collector twice panics — never in the request path.
	metricsReg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	metricsReg.RegisterStorage(svc, sharetype.Default().KeyedTypes())

	// Install the staging/ debris lifecycle rule (best-effort defense-in-depth;
	// scoped to staging/ ONLY — never the committed blobs/ prefix, issue #93 §1).
	// A failure here is logged, not fatal: the ingest paths already reclaim their
	// staging objects, so this rule only mops up crash debris.
	if err := obj.EnsureStagingLifecycle(ctx, cfg.StagingLifecycleTTL); err != nil {
		logger.Warn("could not install staging lifecycle rule (non-fatal)", "error", err)
	}

	// The background retention reaper (SPEC-0009): hard-deletes expired artifacts
	// and reference-count-GCs their orphaned content-addressed blobs, with an
	// object-storage orphan-scan backstop. It runs for the life of the process
	// and stops cleanly when ctx is cancelled (graceful shutdown).
	reaperDone := make(chan struct{})
	go func() {
		defer close(reaperDone)
		svc.RunReaper(ctx, cfg.ReapInterval, store.ReaperConfig{
			Batch:       cfg.ReapBatch,
			ObjectGrace: cfg.ReapObjectGrace,
		}, logger)
	}()

	// Outbound webhook delivery worker: same lifecycle contract as the reaper
	// (SPEC-0012 REQ "Graceful Lifecycle").
	hookDone := make(chan struct{})
	go func() {
		defer close(hookDone)
		if emitter != nil {
			emitter.Run(ctx)
		}
	}()

	// Parse the static API bearer credentials (ADR-0004 MVP token seam) at
	// startup so a malformed or legacy CAIRN_API_TOKENS entry fails the process
	// rather than silently dropping a credential. A raw bearer token is only
	// ever trusted when it verifies against this set once ResolveAPITokens has
	// bound it below (or, in dev, when the insecure shortcut is on).
	apiTokens, err := httpapi.ParseAPITokens(cfg.APITokensRaw)
	if err != nil {
		return err
	}
	if cfg.DevInsecureBearerAuth {
		logger.Warn("CAIRN_DEV_INSECURE_BEARER_AUTH is enabled: raw bearer tokens are trusted as actor ids without verification — never enable this in production")
	} else if len(apiTokens) == 0 && cfg.DevLoginPassword == "" && !cfg.OIDCConfigured() {
		logger.Warn("no API tokens (CAIRN_API_TOKENS), no OIDC (CAIRN_OIDC_ISSUER), and no dev web login (CAIRN_DEV_LOGIN_PASSWORD) configured: all authenticated endpoints will reject every caller")
	}
	// The operator profile (SPEC-0023 REQ "Operator and User Profiles"). A
	// malformed CAIRN_OPERATORS entry fails boot rather than silently
	// dropping an operator. The identities themselves are not logged.
	operators, err := operator.Parse(cfg.OperatorsRaw, cfg.OperatorGroup)
	if err != nil {
		return err
	}
	if operators.Enabled() {
		logger.Info("operator profile enabled", "operators", operators.Len(), "operator_group_set", operators.Group() != "")
		if operators.Group() != "" && !cfg.OIDCConfigured() {
			logger.Warn("CAIRN_OPERATOR_GROUP is set but OIDC is not configured: the group is read from the OIDC groups claim, so no session can match it")
		}
	}
	if cfg.OIDCConfigured() && cfg.DevLoginPassword != "" {
		logger.Warn("CAIRN_OIDC_ISSUER and CAIRN_DEV_LOGIN_PASSWORD are both set: OIDC wins — the dev-password login is disabled while OIDC is configured (ADR-0013)")
	}

	// The /v1 REST/JSON adapter over the core service (ADR-0012).
	api := httpapi.New(svc, nil, nil, httpapi.Config{
		BaseURL:               cfg.BaseURL,
		Events:                newEventEmitter(emitter),
		ApprovalClass:         approvalClass,
		MaxUploadBytes:        cfg.MaxUploadBytes,
		DefaultTTL:            cfg.DefaultTTL,
		RatePerSecond:         cfg.RatePerSecond,
		RateBurst:             cfg.RateBurst,
		DevLoginPassword:      cfg.DevLoginPassword,
		SessionTTL:            cfg.SessionTTL,
		OIDCIssuer:            cfg.OIDCIssuer,
		OIDCClientID:          cfg.OIDCClientID,
		OIDCClientSecret:      cfg.OIDCClientSecret,
		OIDCTrustEmail:        cfg.OIDCTrustEmail,
		GitHubClientID:        cfg.GitHubClientID,
		GitHubClientSecret:    cfg.GitHubClientSecret,
		APITokens:             apiTokens,
		DevInsecureBearerAuth: cfg.DevInsecureBearerAuth,
		Operators:             operators,
		Subscriptions:         subs,
		AccessTokenTTL:        cfg.OAuthAccessTokenTTL,
		RefreshTokenTTL:       cfg.OAuthRefreshTokenTTL,
		OAuthRatePerSecond:    cfg.OAuthRatePerSecond,
		OAuthRateBurst:        cfg.OAuthRateBurst,

		HookIngressRatePerSecond:  cfg.HookIngressRatePerSecond,
		HookIngressRateBurst:      cfg.HookIngressRateBurst,
		HookEndpointRatePerSecond: cfg.HookEndpointRatePerSecond,
		HookEndpointRateBurst:     cfg.HookEndpointRateBurst,
		HookRequestCapMax:         cfg.HookRequestCapMax,

		// Comments, traces and webhook captures are masked before they are
		// stored (SPEC-0017).
		Redaction: scanner,
		Metrics:   metricsReg,

		// Comment writes re-index the artifact they annotate (SPEC-0022 REQ-2).
		Index: indexer,
	}, logger)

	// Bind each CAIRN_API_TOKENS entry to the operator's user it names
	// (SPEC-0023 REQ "Static API Tokens Act as an Operator's User"). An entry
	// naming anyone else, or no one yet, fails boot; the error names the
	// entry's position, never its secret.
	if err := api.ResolveAPITokens(ctx); err != nil {
		return err
	}
	if len(apiTokens) > 0 {
		logger.Info("static API tokens resolved to operator users", "tokens", len(apiTokens))
	}

	// Discover the OIDC issuer and wire the "Sign in with Pocket ID" relying
	// party (ADR-0013). A no-op when CAIRN_OIDC_ISSUER is unset; a discovery
	// failure is fatal — never start serving with human login silently broken.
	if err := api.EnableOIDC(ctx); err != nil {
		return err
	}
	// Wire the GitHub provider (SPEC-0012): a no-op unless
	// CAIRN_GITHUB_CLIENT_ID/SECRET are both set. Nothing here can fail —
	// GitHub needs no issuer discovery — so misconfiguration surfaces as a
	// 404 at the routes, not a startup error.
	api.EnableGitHub()
	if cfg.OIDCConfigured() {
		logger.Info("OIDC login enabled", "issuer", cfg.OIDCIssuer, "client_id", cfg.OIDCClientID)
	}
	if cfg.GitHubConfigured() {
		logger.Info("GitHub login enabled", "client_id", cfg.GitHubClientID)
	}

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)
	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	r.Mount("/", api.Handler())

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("cairn serve listening", "addr", cfg.HTTPAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := srv.Shutdown(shutdownCtx)
		// ctx is already cancelled (that is what woke us); wait for the reaper to
		// unwind its current sweep so shutdown is clean (SPEC-0009 REQ "Concurrency
		// Safety (Expiry Reaper)": graceful shutdown, no orphaned goroutine).
		<-reaperDone
		<-hookDone
		<-indexDone
		return err
	case err := <-errCh:
		return err
	}
}
