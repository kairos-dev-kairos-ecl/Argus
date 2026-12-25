package server

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// NewMetricsHandler serves /metrics and /metrics/ingest. It asks for no credentials,
// so it belongs on a listener of its own.
func NewMetricsHandler(server, ingest prometheus.Gatherer) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(server, promhttp.HandlerOpts{}))
	mux.Handle("GET /metrics/ingest", promhttp.HandlerFor(ingest, promhttp.HandlerOpts{}))
	return mux
}
