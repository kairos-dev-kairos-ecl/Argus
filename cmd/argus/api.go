package main

import (
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/detection/breaker"
	"github.com/argusxdr/argus/internal/detection/engine"
	"github.com/argusxdr/argus/internal/detection/loader"
	"github.com/argusxdr/argus/internal/detection/worker"
	"github.com/argusxdr/argus/internal/httpx"
	"github.com/argusxdr/argus/internal/ingest"
	"github.com/argusxdr/argus/internal/kairos"
	"github.com/argusxdr/argus/internal/metrics"
	"github.com/argusxdr/argus/internal/notify"
	"github.com/argusxdr/argus/internal/resilience"
	"github.com/argusxdr/argus/internal/secrets"
	httpserver "github.com/argusxdr/argus/internal/server"
	"github.com/argusxdr/argus/internal/storage"
	webui "github.com/argusxdr/argus/web"
	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.uber.org/zap"
)

// apiCmd represents the api subcommand (PLATFORM-02).
// Starts only the query API (GET /v1/signals) without gRPC, HTTP receivers, or OTLP bridge.
var apiCmd = &cobra.Command{
	Use:   "api",
	Short: "Start the Argus query API only",
	Long:  `Start the Argus query API (GET /v1/signals) without ingest receivers.`,
}

// apiFlags maps settings to the flags of argus api. See bindFlags.
var apiFlags = map[string]string{
	"server.http.addr":        "http-addr",
	"database.clickhouse.dsn": "clickhouse-dsn",
	"database.postgres.dsn":   "postgres-dsn",
	"detection.rules_dir":     "rules-dir",
	"redis.addr":              "redis-addr",
	"logging.dev":             "dev",
	"kairos.endpoint":         "kairos-endpoint",
	"kairos.timeout":          "kairos-timeout",
}

func init() {
	// Not in the declaration: runAPI refers to the command
	apiCmd.RunE = runAPI
	rootCmd.AddCommand(apiCmd)

	// HTTP server flags
	apiCmd.Flags().String("http-addr", "localhost:8080", "HTTP server address")
	viper.BindEnv("server.http.addr", "ARGUS_SERVER_HTTP_ADDR")

	// The address that users open, and the proxies that may tell who the client is
	viper.BindEnv("server.public_url", "ARGUS_SERVER_PUBLIC_URL")
	viper.BindEnv("server.trusted_proxies", "ARGUS_SERVER_TRUSTED_PROXIES")

	// Where metrics are served, to anybody who can reach it
	viper.BindEnv("server.metrics.addr", "ARGUS_SERVER_METRICS_ADDR")
	viper.SetDefault("server.metrics.addr", "127.0.0.1:9091")

	// Database flags
	apiCmd.Flags().String("clickhouse-dsn", "localhost:9000", "ClickHouse address (host:port)")
	viper.BindEnv("database.clickhouse.dsn", "ARGUS_DATABASE_CLICKHOUSE_DSN")
	// No flag: it holds a password, and other users can see a process's arguments
	viper.BindEnv("database.clickhouse.query_dsn", "ARGUS_DATABASE_CLICKHOUSE_QUERY_DSN")
	apiCmd.Flags().String("postgres-dsn", "", "PostgreSQL DSN (required)")
	viper.BindEnv("database.postgres.dsn", "ARGUS_DATABASE_POSTGRES_DSN")
	viper.BindEnv("database.postgres.retry_for", "ARGUS_DATABASE_POSTGRES_RETRY_FOR")
	viper.SetDefault("database.postgres.retry_for", time.Minute)

	// Where the server keeps the keys it creates. Without a default here the
	// user's home directory is used: see defaultDataDir.
	viper.BindEnv("server.data_dir", "ARGUS_SERVER_DATA_DIR")

	// Limits of a login
	viper.BindEnv("auth.session.idle_timeout", "ARGUS_AUTH_SESSION_IDLE_TIMEOUT")
	viper.SetDefault("auth.session.idle_timeout", auth.DefaultSessionIdle)
	viper.BindEnv("auth.session.max_lifetime", "ARGUS_AUTH_SESSION_MAX_LIFETIME")
	viper.SetDefault("auth.session.max_lifetime", auth.DefaultSessionLifetime)

	// Asked about new passwords. Can be a mirror, where the service is out of reach
	viper.BindEnv("auth.breach_check.url", "ARGUS_AUTH_BREACH_CHECK_URL")
	viper.SetDefault("auth.breach_check.url", auth.DefaultBreachCheckURL)

	apiCmd.Flags().String("rules-dir", "internal/rules/built-in", "Directory containing built-in YAML rules")
	viper.BindEnv("detection.rules_dir", "ARGUS_DETECTION_RULES_DIR")
	apiCmd.Flags().String("redis-addr", "localhost:6379", "Redis address (host:port)")
	viper.BindEnv("redis.addr", "ARGUS_REDIS_ADDR")
	viper.BindEnv("redis.password", "ARGUS_REDIS_PASSWORD") // no flag: other users can see command lines

	// Logging flags
	apiCmd.Flags().Bool("dev", false, "Development mode: more verbose logging, and requests from the Vite server on localhost:5173 are allowed")

	// Kairos flags (optional — leave empty to disable)
	apiCmd.Flags().String("kairos-endpoint", "", "Kairos policy engine endpoint (empty = disabled)")
	viper.BindEnv("kairos.endpoint", "ARGUS_KAIROS_ENDPOINT")
	apiCmd.Flags().Duration("kairos-timeout", 500*time.Millisecond, "Kairos evaluation timeout")
	viper.BindEnv("kairos.timeout", "ARGUS_KAIROS_TIMEOUT")
}

// defaultDataDir returns "" if the user has no home directory.
func defaultDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".argus", "data")
}

// loadKeys returns the keys that sign tokens and encrypt MFA secrets. The server
// must not run without them, or with others than last time.
func loadKeys(log *zap.Logger) (*rsa.PrivateKey, string, error) {
	// ARGUS_SECRETS_FILE, or ./argus.key if it is there
	secretsFile := os.Getenv("ARGUS_SECRETS_FILE")
	if secretsFile == "" {
		if _, err := os.Stat("./argus.key"); err == nil {
			secretsFile = "./argus.key"
		}
	}
	if secretsFile != "" {
		if _, err := os.Stat(secretsFile); err != nil {
			return nil, "", fmt.Errorf("secrets file: %w", err)
		}
		store, err := secrets.NewStore(secretsFile, nil)
		if err != nil {
			return nil, "", fmt.Errorf("secrets file %s: %w", secretsFile, err)
		}
		secrets.SetStore(store)
		log.Info("secrets store initialized", zap.String("file", secretsFile))
	}

	dataDir := viper.GetString("server.data_dir")
	if dataDir == "" {
		dataDir = defaultDataDir()
	}
	keys, err := secrets.Bootstrap(dataDir)
	if err != nil {
		return nil, "", err
	}
	log.Info("keys loaded; those not configured are kept in the data directory, include it in backups",
		zap.String("data_dir", dataDir))
	for _, path := range keys.Created {
		log.Warn("created a new key. If this server had one before, its data directory was lost: "+
			"everybody has to log in again, and users with MFA cannot log in without the old key",
			zap.String("file", path))
	}
	private, err := secrets.ParseRSAPrivateKey(keys.JWTPrivatePEM)
	return private, keys.MFAKey, err
}

// newBreachChecker returns the configured checker for new passwords.
func newBreachChecker(log *zap.Logger) (auth.BreachChecker, error) {
	rangeURL := viper.GetString("auth.breach_check.url")
	checker, err := auth.NewPwnedPasswords(rangeURL, log)
	if err != nil {
		return nil, fmt.Errorf("auth.breach_check.url: %w", err)
	}
	// Only the host: the rest of the URL can have a password in it
	if u, err := url.Parse(rangeURL); err == nil && rangeURL != auth.DefaultBreachCheckURL {
		log.Info("new passwords are checked by another breach service than the default", zap.String("host", u.Host))
	}
	return checker, nil
}

// sessionLimits returns the configured limits of a login.
func sessionLimits() (idle, lifetime time.Duration, err error) {
	idle = viper.GetDuration("auth.session.idle_timeout")
	lifetime = viper.GetDuration("auth.session.max_lifetime")
	// The time of last use is recorded with a delay of up to 90 seconds
	if idle < 5*time.Minute {
		return 0, 0, fmt.Errorf("auth.session.idle_timeout must be a duration of at least 5m, such as 12h")
	}
	if lifetime < idle {
		return 0, 0, fmt.Errorf("auth.session.max_lifetime must be a duration of at least auth.session.idle_timeout, such as 168h")
	}
	return idle, lifetime, nil
}

// addressSettings returns the checked settings server.public_url and
// server.trusted_proxies.
func addressSettings() (publicURL string, trustedProxies []string, err error) {
	publicURL, err = httpx.ParsePublicURL(strings.TrimSpace(viper.GetString("server.public_url")))
	if err != nil {
		return "", nil, fmt.Errorf("server.public_url %w", err)
	}
	var entries []string
	switch value := viper.Get("server.trusted_proxies").(type) {
	case nil:
	case string:
		entries = []string{value}
	case []string:
		entries = value
	case []any:
		for _, v := range value {
			entries = append(entries, fmt.Sprint(v))
		}
	default:
		return "", nil, errors.New("server.trusted_proxies must be a list of IP addresses and ranges")
	}
	trustedProxies, err = httpx.ParseTrustedProxies(entries)
	if err != nil {
		return "", nil, fmt.Errorf("server.trusted_proxies: %w", err)
	}
	return publicURL, trustedProxies, nil
}

// setupAddress returns where to open the setup page: at the public URL if there is
// one, or else where the server listens.
func setupAddress(publicURL, httpAddr string) string {
	if publicURL == "" {
		publicURL = httpx.LocalURL(httpAddr)
	}
	return publicURL + "/setup"
}

// runAPI starts the Argus query API subsystem only.
// It does not start without its keys and PostgreSQL, which authentication needs.
// Per P3 (Graceful Degradation): starts even when ClickHouse is unavailable.
// Queries return 503 when storage is down; health endpoint reports degraded state.
func runAPI(cmd *cobra.Command, args []string) error {
	cmd.SilenceUsage = true     // an error from here on is not about the arguments
	bindFlags(apiCmd, apiFlags) // cmd can be another that runs this, without the flags
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Initialize logging
	dev := viper.GetBool("logging.dev")
	log, err := newLogger(dev)
	if err != nil {
		return fmt.Errorf("failed to create logger: %w", err)
	}
	defer log.Sync()

	log.Info("starting Argus query API subsystem")

	// First what the server cannot run without. No port is open yet, so it never
	// answers a request that it cannot authenticate.
	jwtKey, mfaKey, err := loadKeys(log)
	if err != nil {
		return err
	}
	idle, lifetime, err := sessionLimits()
	if err != nil {
		return err
	}
	publicURL, trustedProxies, err := addressSettings()
	if err != nil {
		return err
	}
	if publicURL == "" {
		log.Warn("server.public_url (ARGUS_SERVER_PUBLIC_URL) is not set, so cookies are also sent over " +
			"plain http. If users open Argus over https, for example through a proxy, set it to that address, " +
			"such as https://argus.example.com")
	}
	if broad := httpx.BroadRanges(trustedProxies); len(broad) > 0 {
		log.Warn("server.trusted_proxies has large ranges. Everybody in them can forge their address, and so "+
			"avoid the rate limits: list only the addresses of the proxies", zap.Strings("ranges", broad))
	}
	if dev {
		log.Warn("--dev is on: pages from the Vite development server on localhost:5173 may call the API. " +
			"Do not use it for a server that others can reach")
	}
	metricsAddr := strings.TrimSpace(viper.GetString("server.metrics.addr"))
	if _, port, err := net.SplitHostPort(metricsAddr); err != nil || port == "" {
		return errors.New("server.metrics.addr must be a host and a port, such as 127.0.0.1:9091")
	}
	breached, err := newBreachChecker(log)
	if err != nil {
		return err
	}
	pgDSN := viper.GetString("database.postgres.dsn")
	if pgDSN == "" {
		return errors.New("database.postgres.dsn (ARGUS_DATABASE_POSTGRES_DSN) is not set")
	}
	retryFor := viper.GetDuration("database.postgres.retry_for")
	if retryFor < time.Second {
		return errors.New("database.postgres.retry_for must be a duration of at least 1s, such as 60s")
	}
	pg, err := storage.ConnectPostgres(ctx, pgDSN, retryFor, log)
	if err != nil {
		return err
	}
	defer pg.Close()
	pgPool := pg.Pool
	log.Info("PostgreSQL connected, migrations up to date")

	userStore := auth.NewPgUserStore(pgPool)
	userSvc := auth.NewUserService(userStore, breached)
	mfaSvc, err := auth.NewMFAService(auth.NewPgMFAStore(pgPool), userSvc, mfaKey)
	if err != nil {
		return fmt.Errorf("MFA: %w", err)
	}
	apiKeyStore := auth.NewPgAPIKeyStore(pgPool)
	sessionStore := auth.NewPgSessionStore(pgPool, idle)
	sessions := auth.NewSessionChecker(sessionStore, userStore, auth.SessionCacheTTL)
	setupStore, setupCode := auth.NewPgSetupStore(pgPool), ""
	hasUsers, err := setupStore.HasUsers(ctx)
	if err != nil {
		return fmt.Errorf("cannot tell whether setup is done: %w", err)
	}
	if !hasUsers {
		if setupCode, err = auth.NewSetupCode(); err != nil {
			return err
		}
	}
	authSvc := &ingest.AuthService{
		UserSvc:     userSvc,
		UserStore:   userStore,
		MFA:         mfaSvc,
		SessionMgr:  auth.NewSessionManager(sessionStore, sessions, lifetime),
		Sessions:    sessions,
		TokenMgr:    auth.NewTokenManager(auth.TokenConfig{PrivateKey: jwtKey, PublicKey: &jwtKey.PublicKey}),
		AuditLog:    auth.NewAuditLogger(auth.NewPgAuditStore(pgPool)),
		APIKeyStore: apiKeyStore,
		Setup:       auth.NewSetupManager(userSvc, setupStore, setupCode),
	}

	// Connect to ClickHouse — non-fatal (P3: graceful degradation)
	chDSN := viper.GetString("database.clickhouse.dsn")
	log.Info("connecting to ClickHouse", zap.String("dsn", maskDSN(chDSN)))

	var ch *storage.ClickHouse
	var chErr error
	ch, chErr = storage.NewClickHouse(ctx, chDSN, log)
	if chErr != nil {
		log.Warn("ClickHouse unavailable — starting in degraded mode; queries will return 503",
			zap.Error(chErr))
	} else {
		defer ch.Close()
		log.Info("ClickHouse connected")
	}

	// Register metrics
	reg := prometheus.NewRegistry()
	httpMetrics := metrics.NewHTTP(reg)

	// Create query handler
	queryHandler := ingest.NewQueryHandler(ch, httpMetrics, log)
	if queryDSN := viper.GetString("database.clickhouse.query_dsn"); queryDSN == "" {
		log.Info("database.clickhouse.query_dsn not set; POST /api/v1/query will return 503")
	} else if queryClient, err := storage.NewQueryClient(queryDSN); err != nil {
		log.Warn("SQL query endpoint disabled", zap.Error(err))
	} else {
		defer queryClient.Close()
		queryHandler.SetQueryClient(queryClient)
		if _, err := queryClient.Query(ctx, "SELECT 1"); err != nil {
			log.Warn("SQL query endpoint does not work yet; every request tries again", zap.Error(err))
		} else {
			log.Info("SQL query endpoint enabled")
		}
	}
	ruleStore := engine.NewRuleStore()
	rulesDir := viper.GetString("detection.rules_dir")
	if rulesDir == "" {
		rulesDir = "internal/rules/built-in"
	}
	if builtInRules, loadErr := engine.LoadRulesFromDirectory(rulesDir); loadErr != nil {
		log.Warn("could not load built-in rules directory", zap.String("dir", rulesDir), zap.Error(loadErr))
	} else {
		for _, r := range builtInRules {
			ruleStore.Add(r)
		}
		log.Info("built-in rules loaded", zap.Int("count", ruleStore.Count()))
	}
	queryHandler.SetRuleStore(ruleStore)

	queryHandler.SetAuthService(authSvc)

	// Notification adapter registry
	adapterRegistry := notify.NewAdapterRegistry(log)
	logAdapter := notify.NewLogAdapter(log)
	cbAdapter := notify.NewCircuitBreakerAdapter(logAdapter, notify.NewCircuitBreaker(nil))
	if regErr := adapterRegistry.Register(cbAdapter); regErr != nil {
		log.Warn("failed to register log adapter", zap.Error(regErr))
	}

	// Alert dispatcher (fixed worker pool)
	dispatcherCfg := notify.DefaultDispatcherConfig()
	dispatcherCfg.WorkerCount = 2
	alertDispatcher, dispErr := notify.NewAlertDispatcher(dispatcherCfg, adapterRegistry, log)
	if dispErr != nil {
		log.Warn("alert dispatcher unavailable", zap.Error(dispErr))
	} else {
		defer func() {
			shutdownCtx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel2()
			alertDispatcher.Shutdown(shutdownCtx2)
		}()
	}

	routingEngine, err := notify.NewRoutingEngine(pgPool, log)
	if err != nil {
		log.Warn("routing engine unavailable", zap.Error(err)) // non-fatal
	} else {
		routingEngine.Start()
		defer routingEngine.Stop()
	}

	// Redis client for dedup + incident correlation
	redisAddr, redisPassword := viper.GetString("redis.addr"), viper.GetString("redis.password")
	var redisClient *redis.Client
	if redisAddr != "" {
		redisClient = redis.NewClient(&redis.Options{Addr: redisAddr, Password: redisPassword, ContextTimeoutEnabled: true})
		if pingErr := redisClient.Ping(ctx).Err(); pingErr != nil {
			log.Warn("Redis unavailable — dedup and incident correlation disabled", zap.Error(pingErr))
			redisClient = nil
		} else {
			defer redisClient.Close()
			log.Info("Redis connected", zap.String("addr", redisAddr))
		}
	}

	// Alert router: replaces PgAlertWriter — owns dedup, persist, route, dispatch
	alertRouter := ingest.NewAlertRouter(pgPool, redisClient, routingEngine, alertDispatcher, log)
	queryHandler.SetAlertRouter(alertRouter)
	queryHandler.SetPool(pgPool)

	// ── Detection engine wiring ──────────────────────────────────────────────
	// Construct the detection engine from the already-seeded ruleStore.
	detectionEngine := engine.New(ruleStore, nil)

	// Detection metrics — registered on the shared Prometheus registry.
	detMetrics := metrics.NewDetection(reg)

	// Circuit breaker (30s half-open cooldown).
	detBreaker := breaker.New(30 * time.Second)

	// Kairos evaluator — optional; nil when endpoint is not configured.
	var kairosEval worker.KairosEvaluator
	if kairosEndpoint := viper.GetString("kairos.endpoint"); kairosEndpoint != "" {
		kairosTimeout := viper.GetDuration("kairos.timeout")
		if kairosTimeout <= 0 {
			kairosTimeout = 500 * time.Millisecond
		}
		kairosClient := kairos.NewClient(kairosEndpoint, kairosTimeout, log)
		kairosEval = kairos.NewEvaluator(kairosClient, nil, log)
		log.Info("Kairos evaluator enabled", zap.String("endpoint", kairosEndpoint))
	}

	// Async detection worker — queue depth 10000, workers = GOMAXPROCS*2.
	asyncWorker := worker.New(
		detectionEngine,
		alertRouter,
		detBreaker,
		detMetrics,
		log,
		10000,
		runtime.GOMAXPROCS(0)*2,
	)
	if kairosEval != nil {
		asyncWorker.WithKairos(kairosEval)
	}
	asyncWorker.Start(ctx)
	defer asyncWorker.Shutdown()

	// DB-backed rule hot-reload (polls every 45s, short-circuits on unchanged version).
	ruleReloader := loader.New(pgPool, ruleStore, 45*time.Second, log)
	go ruleReloader.Run(ctx)

	// Circuit breaker evaluation loop (5s cadence per D-19).
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				detBreaker.Evaluate(
					asyncWorker.QueueDepth(), 10000,
					asyncWorker.P99LatencyMs(), 500.0,
				)
			}
		}
	}()
	// ── End detection engine wiring ──────────────────────────────────────────

	// Without Redis the handler counts by itself
	if redisAddr != "" {
		limiter := resilience.NewFallbackLimiter(redisAddr, redisPassword, log)
		defer limiter.Close()
		queryHandler.SetRateLimiter(limiter)
	}
	queryHandler.SetCookies(httpx.CookiePolicy{PublicURL: publicURL})

	checks := map[string]func(context.Context) error{"clickhouse": nil, "postgres": pgPool.Ping, "redis": nil}
	if ch != nil {
		checks["clickhouse"] = ch.Ping
	}
	if redisClient != nil {
		checks["redis"] = func(ctx context.Context) error { return redisClient.Ping(ctx).Err() }
	}

	routerCfg := httpserver.Config{
		Tokens:         authSvc.TokenMgr,
		Sessions:       authSvc.Sessions,
		APIKeys:        apiKeyStore,
		TrustedProxies: trustedProxies,
		PublicURL:      publicURL,
		Dev:            dev,
		Log:            log,
	}

	// Live stream of signals
	broadcaster := ingest.NewSignalBroadcaster()
	go broadcaster.Run(ctx)
	wsHandler := ingest.NewWebSocketHandler(ctx, broadcaster, ingest.StreamConfig{
		Tokens: authSvc.TokenMgr,
		// Not the one of the router: its cache would add to how long a session that
		// another process ends can stream
		Sessions:     auth.NewSessionChecker(sessionStore, userStore, 0),
		PublicURL:    routerCfg.PublicURL,
		ExtraOrigins: routerCfg.TrustedOrigins(),
		Metrics:      metrics.NewStream(reg),
	}, log)

	// Signal ingest. The route is there without ClickHouse too, and answers 503
	ingestReg := prometheus.NewRegistry()
	ingestMetrics := metrics.NewIngest(ingestReg)
	storageMetrics := metrics.NewStorage(ingestReg)
	postSignals := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"storage unavailable"}`))
	}
	stopIngest := func() {}
	if ch != nil {
		// Create ingest queue for signal batching
		queueCapacity := viper.GetInt("ingest.queue.capacity")
		if queueCapacity <= 0 {
			queueCapacity = 100000
		}
		queue := ingest.NewQueue(queueCapacity, ingestMetrics)

		// Create batch writer for ClickHouse persistence
		batchSize := viper.GetInt("storage.batch.size")
		if batchSize <= 0 {
			batchSize = 500
		}
		batchInterval := viper.GetDuration("storage.batch.interval")
		if batchInterval <= 0 {
			batchInterval = 2 * time.Second
		}
		batchWriter, err := storage.NewBatchWriter(ctx, ch, batchSize, batchInterval, storageMetrics, log)
		if err != nil {
			log.Warn("failed to create batch writer for HTTP ingest", zap.Error(err))
		} else {
			// Start drain worker to process queued signals
			go storage.DrainWorker(ctx, queue, batchWriter, log)
			stopIngest = func() { closeIngest(queue, batchWriter, log) }
			postSignals = ingest.NewHTTPReceiver(queue, ingestMetrics, broadcaster, log).HandlePostSignals
		}
	}

	dashboard, err := httpserver.NewDashboard(webui.Files())
	if err != nil {
		return err
	}
	if !dashboard.Built() {
		log.Warn("this program was built without the dashboard, so there is only the API")
	}
	handler, err := newRouter(routerCfg, queryHandler, wsHandler, postSignals, httpserver.NewHealth(checks, log), dashboard).Build()
	if err != nil {
		return err
	}

	// Bind listener first so we know the port is available before logging
	httpAddr := viper.GetString("server.http.addr")
	ln, err := net.Listen("tcp", httpAddr)
	if err != nil {
		return fmt.Errorf("failed to bind %s: %w", httpAddr, err)
	}

	// Metrics need no login, so they have a listener that is local by default
	metricsLn, err := net.Listen("tcp", metricsAddr)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("server.metrics.addr: %w", err)
	}
	metricsServer := &http.Server{
		Handler:      httpserver.NewMetricsHandler(reg, ingestReg),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	httpServer := &http.Server{
		Handler:      handler,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	// Shutdown does not wait for the live streams, so end them and wait below
	httpServer.RegisterOnShutdown(wsHandler.Stop)

	// Log AFTER bind succeeds — no more "listening" before the port is actually held
	log.Info("HTTP server listening", zap.String("addr", httpAddr))
	log.Info("metrics listening", zap.String("addr", metricsLn.Addr().String()))
	if setupCode != "" {
		// The only place where the code ever goes. Whoever reads it can become the admin
		log.Info("there are no users yet: open the address and enter the setup code to create the first admin. "+
			"The code is for this server only, until its next start",
			zap.String("address", setupAddress(publicURL, httpAddr)), zap.String("setup_code", setupCode))
	}

	go func() {
		if err := metricsServer.Serve(metricsLn); err != nil && err != http.ErrServerClosed {
			log.Error("metrics server error", zap.Error(err))
		}
	}()
	go func() {
		if err := httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Error("http server error", zap.Error(err))
		}
	}()

	// Wait for shutdown signal
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	<-sigCh

	log.Info("shutdown signal received, gracefully stopping")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()
	httpServer.Shutdown(shutdownCtx)
	wsHandler.Stop() // it may have only just started to run
	wsHandler.Wait(2 * time.Second)
	stopIngest()
	metricsServer.Shutdown(shutdownCtx)
	log.Info("query API subsystem stopped")
	return nil
}

// newRouter returns every route of the server. There is no other way to add one.
func newRouter(cfg httpserver.Config, query *ingest.QueryHandler, ws *ingest.WebSocketHandler,
	postSignals http.HandlerFunc, health *httpserver.Health, dashboard *httpserver.Dashboard) *httpserver.Router {
	router := httpserver.New(cfg)
	query.RegisterRoutes(router)

	router.Handle("GET", "/health", httpserver.Public(), http.HandlerFunc(health.ServeStatus))
	router.Handle("GET", "/api/v1/health/details", httpserver.Permission(auth.PermConfigRead), http.HandlerFunc(health.ServeDetails))

	// A browser cannot send a header with a WebSocket, so checking who is there is up
	// to the handler
	stream := chi.NewRouter()
	ws.RegisterRoutes(stream)
	router.Handle("GET", "/v1/signals/stream", httpserver.HandlerAuthenticates(), stream)

	// Token bucket per API key
	limit := resilience.NewAPIKeyTokenBucketLimiter(10000, 100).Middleware()
	router.Handle("POST", "/v1/signals", httpserver.APIKey("signals:write"), limit(postSignals))

	router.Handle("GET", httpserver.Fallback, httpserver.Public(), dashboard)
	router.Handle("HEAD", httpserver.Fallback, httpserver.Public(), dashboard)
	return router
}
