package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/argusxdr/argus/gen/go/argus/v1"
	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/ingest"
	"github.com/argusxdr/argus/internal/metrics"
	httpserver "github.com/argusxdr/argus/internal/server"
	"github.com/argusxdr/argus/internal/storage"
	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"
)

// ingestCmd represents the ingest subcommand (PLATFORM-02).
// Starts only ingest subsystems (gRPC receiver, HTTP receiver, OTLP bridge, queue, batch writer).
// Does NOT start the query API (GET /v1/signals).
var ingestCmd = &cobra.Command{
	Use:   "ingest",
	Short: "Start the Argus ingest subsystem only",
	Long:  `Start the Argus ingest receiver (gRPC, HTTP, OTLP) without the query API.`,
}

// ingestFlags maps settings to the flags of argus ingest. See bindFlags.
var ingestFlags = map[string]string{
	"server.grpc.addr":        "grpc-addr",
	"server.http.addr":        "http-addr",
	"database.postgres.dsn":   "postgres-dsn",
	"database.clickhouse.dsn": "clickhouse-dsn",
	"ingest.queue.capacity":   "queue-capacity",
	"storage.batch.size":      "batch-size",
	"storage.batch.interval":  "batch-interval",
	"logging.dev":             "dev",
}

func init() {
	// Not in the declaration: runIngest refers to the command
	ingestCmd.RunE = runIngest
	rootCmd.AddCommand(ingestCmd)

	// gRPC server flags
	ingestCmd.Flags().String("grpc-addr", "localhost:5001", "gRPC server address")

	// HTTP server flags (for receivers and metrics only)
	ingestCmd.Flags().String("http-addr", "localhost:8080", "HTTP server address")
	viper.BindEnv("server.http.addr", "ARGUS_SERVER_HTTP_ADDR")

	// Database flags
	ingestCmd.Flags().String("postgres-dsn", "postgres://postgres:password@localhost:5432/argus", "PostgreSQL DSN")

	ingestCmd.Flags().String("clickhouse-dsn", "localhost:9000", "ClickHouse address (host:port)")
	viper.BindEnv("database.clickhouse.dsn", "ARGUS_DATABASE_CLICKHOUSE_DSN")

	// Queue flags
	ingestCmd.Flags().Int("queue-capacity", 100000, "Ingest queue capacity")

	// Batch writer flags
	ingestCmd.Flags().Int("batch-size", 500, "ClickHouse batch writer size")

	ingestCmd.Flags().Duration("batch-interval", 2*time.Second, "ClickHouse batch flush interval")

	// Logging flags
	ingestCmd.Flags().Bool("dev", false, "Enable development logging (more verbose)")
}

// runIngest starts the Argus ingest subsystem only.
func runIngest(cmd *cobra.Command, args []string) error {
	bindFlags(ingestCmd, ingestFlags)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Initialize logging
	log, err := newLogger(viper.GetBool("logging.dev"))
	if err != nil {
		return fmt.Errorf("failed to create logger: %w", err)
	}
	defer log.Sync()

	log.Info("starting Argus ingest subsystem")
	metricsAddr, err := ingestMetricsAddr()
	if err != nil {
		return err
	}

	// Connect to PostgreSQL
	pgDSN := viper.GetString("database.postgres.dsn")
	log.Info("connecting to PostgreSQL", zap.String("dsn", maskDSN(pgDSN)))
	pg, err := storage.NewPostgres(ctx, pgDSN)
	if err != nil {
		return fmt.Errorf("failed to connect to postgresql: %w", err)
	}
	defer pg.Close()
	log.Info("postgresql connected")

	// Connect to ClickHouse
	chDSN := viper.GetString("database.clickhouse.dsn")
	log.Info("connecting to ClickHouse", zap.String("dsn", maskDSN(chDSN)))
	ch, err := storage.NewClickHouse(ctx, chDSN, log)
	if err != nil {
		return fmt.Errorf("failed to connect to clickhouse: %w", err)
	}
	defer ch.Close()
	log.Info("clickhouse connected")

	// Register metrics
	reg := prometheus.NewRegistry()
	ingestMetrics := metrics.NewIngest(reg)

	// Create ingest queue
	queueCapacity := viper.GetInt("ingest.queue.capacity")
	queue := ingest.NewQueue(queueCapacity, ingestMetrics)
	log.Info("ingest queue created", zap.Int("capacity", queueCapacity))

	// Create batch writer
	batchSize := viper.GetInt("storage.batch.size")
	batchInterval := viper.GetDuration("storage.batch.interval")
	storageMetrics := metrics.NewStorage(reg)
	batchWriter, err := storage.NewBatchWriter(ctx, ch, batchSize, batchInterval, storageMetrics, log)
	if err != nil {
		return fmt.Errorf("failed to create batch writer: %w", err)
	}
	log.Info("batch writer created", zap.Int("batch_size", batchSize), zap.Duration("flush_interval", batchInterval))

	// Start drain worker (pulls from queue, writes to ClickHouse)
	go storage.DrainWorker(ctx, queue, batchWriter, log)
	log.Info("drain worker started")

	keys := auth.NewPgAPIKeyStore(pg.Pool)

	// Create gRPC receiver
	grpcReceiver := ingest.NewGRPCReceiver(queue, ingestMetrics, log)

	// Create and start gRPC server
	grpcAddr := viper.GetString("server.grpc.addr")
	grpcServer := grpc.NewServer(
		grpc.MaxRecvMsgSize(10*1024*1024),
		grpc.MaxSendMsgSize(10*1024*1024),
		grpc.StreamInterceptor(ingest.GRPCKeyInterceptor(keys, log)),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			MaxConnectionIdle: 15 * time.Minute,
			Time:              5 * time.Minute,
			Timeout:           1 * time.Minute,
		}),
	)
	v1.RegisterIngestServiceServer(grpcServer, grpcReceiver)

	grpcLn, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		return fmt.Errorf("failed to listen on gRPC address %s: %w", grpcAddr, err)
	}
	log.Info("gRPC server listening", zap.String("addr", grpcAddr))

	go func() {
		if err := grpcServer.Serve(grpcLn); err != nil {
			log.Error("grpc server error", zap.Error(err))
		}
	}()

	// Create and start HTTP server (receivers only, NO query API)
	httpAddr := viper.GetString("server.http.addr")
	handler := newIngestHandler(keys, ingest.NewHTTPReceiver(queue, ingestMetrics, nil, log), // no live stream here
		ingest.NewOTLPReceiver(queue, ingestMetrics, log))

	httpServer := &http.Server{
		Addr:         httpAddr,
		Handler:      handler,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second, // longer than Postgres may take, or the 503 would not arrive
		IdleTimeout:  120 * time.Second,
	}

	// Metrics need no key, so they have a listener that is local by default
	metricsLn, err := net.Listen("tcp", metricsAddr)
	if err != nil {
		return fmt.Errorf("server.metrics.addr: %w", err)
	}
	metricsServer := &http.Server{
		Handler:      httpserver.NewMetricsHandler(reg, reg),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  120 * time.Second,
	}
	log.Info("metrics listening", zap.String("addr", metricsLn.Addr().String()))
	go func() {
		if err := metricsServer.Serve(metricsLn); err != nil && err != http.ErrServerClosed {
			log.Error("metrics server error", zap.Error(err))
		}
	}()

	log.Info("HTTP server listening", zap.String("addr", httpAddr))

	go func() {
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("http server error", zap.Error(err))
		}
	}()

	// Wait for shutdown signal
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	<-sigCh
	log.Info("shutdown signal received, gracefully stopping")

	// Shutdown with timeout
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	// Both receivers at once: a slow HTTP request must not keep gRPC accepting signals
	time.AfterFunc(3*time.Second, grpcServer.Stop) // a stream can stay open for days
	grpcStopped := make(chan struct{})
	go func() {
		grpcServer.GracefulStop()
		close(grpcStopped)
	}()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Error("http server did not stop in time", zap.Error(err))
	}
	_ = metricsServer.Shutdown(shutdownCtx)
	<-grpcStopped
	closeIngest(queue, batchWriter, log)

	log.Info("ingest subsystem stopped")
	return nil
}

// closeIngest stores what was accepted, after the receivers have stopped, and logs what
// is lost.
func closeIngest(queue *ingest.Queue, writer *storage.BatchWriter, log *zap.Logger) {
	for end := time.Now().Add(time.Second); queue.Depth() > 0 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	_ = writer.Close() // it logs what it loses
	if n := queue.Depth(); n > 0 {
		log.Error("signals lost, they were still in the queue", zap.Int("signals", n))
	}
}

// newIngestHandler returns the HTTP routes of argus ingest. Everything but the
// health check needs an API key that may send signals.
func newIngestHandler(keys auth.ApiKeyStore, signals *ingest.HTTPReceiver, otlp *ingest.OTLPReceiver) *chi.Mux {
	r := chi.NewRouter()
	r.Group(func(r chi.Router) {
		r.Use(auth.APIKeyMiddleware(keys, auth.ScopeSignalsWrite))
		r.Post("/v1/signals", signals.HandlePostSignals)
		r.Post("/v1/traces", otlp.HandleTraces)
		r.Post("/v1/metrics", otlp.HandleMetrics)
	})
	r.Get("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	return r
}

// ingestMetricsAddr returns the checked setting server.metrics.addr. Its default
// here is another than that of argus api, so that both can run on one machine.
func ingestMetricsAddr() (string, error) {
	viper.SetDefault("server.metrics.addr", "127.0.0.1:9092")
	addr := strings.TrimSpace(viper.GetString("server.metrics.addr"))
	if _, port, err := net.SplitHostPort(addr); err != nil || port == "" {
		return "", errors.New("server.metrics.addr must be a host and a port, such as 127.0.0.1:9092")
	}
	return addr, nil
}
