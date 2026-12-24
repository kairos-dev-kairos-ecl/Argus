package ingest

import (
	"context"
	"math"
	"net/http"
	"time"

	"go.uber.org/zap"
)

const overviewTimeout = 20 * time.Second

// OverviewResponse is the JSON response for GET /api/v1/overview, the data of
// the dashboard's topology view.
type OverviewResponse struct {
	AppLayers    []AppLayerCount `json:"app_layers"`    // last 24 hours
	SignalCounts []CountPoint    `json:"signal_counts"` // 5-minute buckets, last 150 minutes
	Latency      []LatencyPoint  `json:"latency"`       // same buckets
	KPIs         OverviewKPIs    `json:"kpis"`
	P99          *float64        `json:"p99"`           // last hour; null without data
	BusiestLayer *LayerCount     `json:"busiest_layer"` // last hour; null without data
}

// AppLayerCount is the number of signals of one app in one layer.
type AppLayerCount struct {
	AppID string `ch:"app_id" json:"app_id"`
	Layer uint8  `ch:"layer" json:"layer"`
	Count uint64 `ch:"cnt" json:"cnt"`
}

// CountPoint is the number of signals in the bucket starting at T.
type CountPoint struct {
	T     time.Time `ch:"t" json:"t"`
	Count uint64    `ch:"cnt" json:"cnt"`
}

// LatencyPoint is the p99 latency in milliseconds in the bucket starting at T.
type LatencyPoint struct {
	T   time.Time `ch:"t" json:"t"`
	P99 *float64  `ch:"p99" json:"p99"`
}

// LayerCount is the number of signals in one layer.
type LayerCount struct {
	Layer uint8  `ch:"layer" json:"layer"`
	Count uint64 `ch:"cnt" json:"cnt"`
}

// OverviewKPIs holds the headline numbers.
type OverviewKPIs struct {
	LastHour     uint64 `ch:"hr" json:"hr"`
	PreviousHour uint64 `ch:"prev_hr" json:"prev_hr"`
	Apps         uint64 `ch:"apps" json:"apps"` // last 24 hours
}

// The topology view asked for signal counts twice, for two of its charts; here
// one query serves both.
const (
	overviewAppLayers = `
		SELECT app_id, layer, count() AS cnt
		FROM signals
		WHERE timestamp >= now() - INTERVAL 24 HOUR
		GROUP BY app_id, layer
		ORDER BY app_id, layer`

	overviewSignalCounts = `
		SELECT toStartOfInterval(timestamp, INTERVAL 5 MINUTE) AS t, count() AS cnt
		FROM signals
		WHERE timestamp >= now() - INTERVAL 150 MINUTE
		GROUP BY t ORDER BY t ASC`

	overviewLatency = `
		SELECT toStartOfInterval(timestamp, INTERVAL 5 MINUTE) AS t,
		       toFloat64(quantile(0.99)(duration_ms)) AS p99
		FROM signals
		WHERE timestamp >= now() - INTERVAL 150 MINUTE AND duration_ms IS NOT NULL
		GROUP BY t ORDER BY t ASC`

	overviewKPIs = `
		SELECT
		  countIf(timestamp >= now() - INTERVAL 1 HOUR) AS hr,
		  countIf(timestamp >= now() - INTERVAL 2 HOUR
		          AND timestamp < now() - INTERVAL 1 HOUR) AS prev_hr,
		  countDistinctIf(app_id, timestamp >= now() - INTERVAL 24 HOUR) AS apps
		FROM signals`

	overviewP99 = `
		SELECT toFloat64(quantile(0.99)(duration_ms)) AS p99
		FROM signals
		WHERE timestamp >= now() - INTERVAL 1 HOUR AND duration_ms IS NOT NULL`

	overviewBusiestLayer = `
		SELECT layer, count() AS cnt
		FROM signals
		WHERE timestamp >= now() - INTERVAL 1 HOUR
		GROUP BY layer ORDER BY cnt DESC LIMIT 1`
)

// handleGetOverview handles GET /api/v1/overview. Its SQL is fixed, so it runs
// on the main connection.
func (h *QueryHandler) handleGetOverview(w http.ResponseWriter, r *http.Request) {
	if h.ch == nil {
		h.writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "storage unavailable"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), overviewTimeout)
	defer cancel()

	overview, err := h.loadOverview(ctx)
	if err != nil {
		h.log.Error("overview query failed", zap.Error(err))
		h.writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "query failed"})
		return
	}
	h.writeJSON(w, http.StatusOK, overview)
}

func (h *QueryHandler) loadOverview(ctx context.Context) (*OverviewResponse, error) {
	conn := h.ch.Conn()
	overview := OverviewResponse{
		AppLayers:    []AppLayerCount{},
		SignalCounts: []CountPoint{},
		Latency:      []LatencyPoint{},
	}
	var busiest []LayerCount

	for _, q := range []struct {
		sql  string
		dest any
	}{
		{overviewAppLayers, &overview.AppLayers},
		{overviewSignalCounts, &overview.SignalCounts},
		{overviewLatency, &overview.Latency},
		{overviewBusiestLayer, &busiest},
	} {
		if err := conn.Select(ctx, q.dest, q.sql); err != nil {
			return nil, err
		}
	}
	if err := conn.QueryRow(ctx, overviewKPIs).ScanStruct(&overview.KPIs); err != nil {
		return nil, err
	}
	if err := conn.QueryRow(ctx, overviewP99).Scan(&overview.P99); err != nil {
		return nil, err
	}

	if len(busiest) > 0 {
		overview.BusiestLayer = &busiest[0]
	}
	// One signal with an infinite duration must not break the page for everyone
	overview.P99 = finite(overview.P99)
	for i := range overview.Latency {
		overview.Latency[i].P99 = finite(overview.Latency[i].P99)
	}
	return &overview, nil
}

// finite returns nil for the values that JSON cannot hold.
func finite(v *float64) *float64 {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return nil
	}
	return v
}
