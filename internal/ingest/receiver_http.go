package ingest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/argusxdr/argus/gen/go/argus/v1"
	"github.com/argusxdr/argus/internal/metrics"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// HTTPReceiver implements HTTP handlers for signal ingestion.
type HTTPReceiver struct {
	queue       *Queue
	metrics     *metrics.Ingest
	log         *zap.Logger
	broadcaster *SignalBroadcaster
}

// NewHTTPReceiver creates a new HTTP ingest receiver. The broadcaster may be nil.
func NewHTTPReceiver(queue *Queue, metrics *metrics.Ingest, broadcaster *SignalBroadcaster, log *zap.Logger) *HTTPReceiver {
	if log == nil {
		log = zap.NewNop()
	}
	return &HTTPReceiver{
		queue:       queue,
		metrics:     metrics,
		broadcaster: broadcaster,
		log:         log,
	}
}

// maxBatch is how many signals one request can have. The body limit alone allows
// millions of tiny items, each of which would take memory and a line in the answer.
const maxBatch = 10_000

var errBatchTooLong = fmt.Errorf("too many signals in one request, the limit is %d", maxBatch)

// splitBatch returns the items of a JSON array. It stops at the first above maxBatch.
func splitBatch(body []byte) ([]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	if _, err := decoder.Token(); err != nil { // the opening bracket
		return nil, err
	}
	var items []json.RawMessage
	for decoder.More() {
		if len(items) == maxBatch {
			return nil, errBatchTooLong
		}
		var item json.RawMessage
		if err := decoder.Decode(&item); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	_, err := decoder.Token() // the closing bracket
	return items, err
}

// refuse answers a request with a signal that BindApp has refused.
func (r *HTTPReceiver) refuse(w http.ResponseWriter, appID string, err error) {
	r.log.Warn("signals refused", zap.String("app_id", appID), zap.Error(err))
	jsonError(w, err.Error(), http.StatusForbidden)
}

// HandlePostSignals handles POST /v1/signals and accepts signal ingestion requests.
//
// Request body (Content-Type: application/json):
//
//	Single signal:  { "signal_id": "...", "layer": "L5_OUTPUT_DECODING", ... }
//	Array:          [{ "signal_id": "..." }, { "signal_id": "..." }]
//
// Response (201 Created):
//
//	{ "accepted": 2, "rejected": 0 }
//
// Response (207 Multi-Status) if partial acceptance:
//
//	{ "accepted": 1, "rejected": 1, "errors": [{"index": 1, "error": "queue full"}] }
//
// The indexes are those of the batch as it was sent.
//
// Response (403 Forbidden) if any signal names another app than the API key is for.
// Nothing is accepted then:
//
//	{ "error": "a signal names another app: this API key belongs to app \"my-app\"" }
//
// Signals that name no app get the app of the key. The key must be in the context, as
// auth.APIKeyMiddleware puts it there. A signal of a batch that cannot be parsed is
// rejected by itself, whatever app it may name: nothing is known about it.
//
// A signal is not valid either if its timestamp or size is not acceptable: see ErrTimestamp
// and ErrTooLarge.
//
// Response (400 Bad Request) if no signal of a batch is valid, with errors as in 207.
//
// Response (429 Too Many Requests) if there was no room for any valid signal, so that
// all can be sent again:
//
//	{ "error": "ingest queue full", "retry_after": 1 }
//
// Limits: 10,000 signals and 4MB of body, otherwise 413 (chi middleware r.Body = http.MaxBytesReader(w, r.Body, 4<<20))
func (r *HTTPReceiver) HandlePostSignals(w http.ResponseWriter, req *http.Request) {
	startTime := time.Now()

	appID, ok := keyApp(w, req)
	if !ok {
		return
	}

	// Enforce 4MB body size limit
	req.Body = http.MaxBytesReader(w, req.Body, 4<<20) // 4MB

	// Read request body
	bodyBytes, err := io.ReadAll(req.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			r.log.Warn("request body too large", zap.String("app_id", appID))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusRequestEntityTooLarge) // 413
			fmt.Fprintf(w, `{"error":"request body too large"}`)
			return
		}
		r.log.Error("failed to read request body", zap.String("app_id", appID), zap.Error(err))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"error":"failed to read request body"}`)
		return
	}

	// Peek at first byte to detect array vs single object
	trimmed := bytes.TrimSpace(bodyBytes)
	if len(trimmed) == 0 {
		r.log.Warn("empty request body", zap.String("app_id", appID))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, `{"error":"empty request body"}`)
		return
	}

	var signals []*v1.ArgusSignal
	var indexes []int // of the signals in the batch
	submitted := 1
	var acceptedCount, rejectedCount int
	var rejections []map[string]interface{}

	isBatch := trimmed[0] == '['

	if isBatch {
		// Parse as array
		rawSignals, err := splitBatch(bodyBytes)
		if errors.Is(err, errBatchTooLong) {
			r.log.Warn("too many signals in a batch", zap.String("app_id", appID))
			jsonError(w, err.Error(), http.StatusRequestEntityTooLarge)
			return
		}
		if err != nil {
			r.log.Warn("malformed JSON array", zap.String("app_id", appID), zap.Error(err))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"error":"invalid request body"}`)
			return
		}

		submitted = len(rawSignals)
		signals = make([]*v1.ArgusSignal, 0, submitted)
		for i, raw := range rawSignals {
			sig := &v1.ArgusSignal{}
			if err := protojson.Unmarshal(raw, sig); err != nil {
				r.log.Warn("failed to unmarshal signal", zap.Int("index", i), zap.String("app_id", appID), zap.Error(err))
				rejectedCount++
				rejections = append(rejections, map[string]interface{}{
					"index": i,
					"error": "invalid signal JSON",
				})
				continue
			}

			// One signal for another app refuses the batch. Nothing is queued yet
			if err := BindApp(sig, appID); err != nil {
				r.refuse(w, appID, err)
				return
			}

			// Validate required fields
			if sig.SignalId == "" || sig.TraceId == "" {
				r.log.Warn("missing required fields", zap.Int("index", i), zap.String("app_id", appID))
				rejectedCount++
				rejections = append(rejections, map[string]interface{}{
					"index": i,
					"error": "missing required fields (signal_id, trace_id)",
				})
				continue
			}

			// Ensure ingested_at is set
			if sig.IngestedAt == nil {
				sig.IngestedAt = timestamppb.Now()
			}

			signals = append(signals, sig)
			indexes = append(indexes, i)
		}
	} else {
		// Parse as single object
		sig := &v1.ArgusSignal{}
		if err := protojson.Unmarshal(bodyBytes, sig); err != nil {
			r.log.Warn("malformed JSON object", zap.String("app_id", appID), zap.Error(err))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"error":"invalid request body"}`)
			return
		}

		if err := BindApp(sig, appID); err != nil {
			r.refuse(w, appID, err)
			return
		}

		// Validate required fields
		if sig.SignalId == "" || sig.TraceId == "" {
			r.log.Warn("missing required fields", zap.String("app_id", appID))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"error":"missing required fields (signal_id, trace_id)"}`)
			return
		}

		// Ensure ingested_at is set
		if sig.IngestedAt == nil {
			sig.IngestedAt = timestamppb.Now()
		}

		signals = append(signals, sig)
	}

	// Enqueue signals
	queueFull := false
	for i, sig := range signals {
		err := r.queue.Enqueue(sig)
		if err != nil {
			if err == ErrQueueFull {
				r.log.Warn("queue full, signal rejected", zap.String("signal_id", sig.SignalId), zap.String("app_id", appID))
				rejectedCount++
				queueFull = true
				if isBatch {
					rejections = append(rejections, map[string]interface{}{
						"index": indexes[i],
						"error": "queue full",
					})
				}
			} else if isInvalid(err) {
				r.log.Warn("signal refused", zap.String("signal_id", sig.SignalId), zap.String("app_id", appID), zap.Error(err))
				if !isBatch {
					jsonError(w, err.Error(), http.StatusBadRequest)
					return
				}
				rejectedCount++
				rejections = append(rejections, map[string]interface{}{
					"index": indexes[i],
					"error": err.Error(),
				})
			} else {
				r.log.Error("enqueue error", zap.String("signal_id", sig.SignalId), zap.String("app_id", appID), zap.Error(err))
				rejectedCount++
				if isBatch {
					rejections = append(rejections, map[string]interface{}{
						"index": indexes[i],
						"error": fmt.Sprintf("enqueue error: %v", err),
					})
				}
			}
		} else {
			acceptedCount++
			if r.metrics != nil && r.metrics.SignalsReceived != nil {
				r.metrics.SignalsReceived.WithLabelValues("http").Inc()
			}
			// Publish signal to WebSocket broadcaster for real-time streaming
			if r.broadcaster != nil {
				r.broadcaster.Publish(sig)
			}
		}
	}

	// Build response
	w.Header().Set("Content-Type", "application/json")

	switch {
	case acceptedCount == submitted:
		w.WriteHeader(http.StatusCreated) // 201
		fmt.Fprintf(w, `{"accepted":%d,"rejected":%d}`, acceptedCount, rejectedCount)
	case acceptedCount == 0 && queueFull:
		// Nothing is queued, so the sender can send all of it again
		w.WriteHeader(http.StatusTooManyRequests) // 429
		fmt.Fprintf(w, `{"error":"ingest queue full","retry_after":1}`)
	default:
		slices.SortFunc(rejections, func(a, b map[string]interface{}) int { return a["index"].(int) - b["index"].(int) })
		respBody := map[string]interface{}{
			"accepted": acceptedCount,
			"rejected": rejectedCount,
			"errors":   rejections,
		}
		status := http.StatusMultiStatus // 207
		if acceptedCount == 0 {
			status = http.StatusBadRequest
			respBody["error"] = "no valid signals"
		}
		w.WriteHeader(status)
		respJSON, _ := json.Marshal(respBody)
		w.Write(respJSON)
	}

	// Record metrics
	duration := time.Since(startTime).Seconds()
	if r.metrics != nil && r.metrics.RequestDuration != nil {
		status := "ok"
		if rejectedCount > 0 {
			status = "partial"
		}
		if rejectedCount == submitted && submitted > 0 {
			status = "error"
		}
		r.metrics.RequestDuration.WithLabelValues("http", status).Observe(duration)
	}

	r.log.Debug("http signal ingestion",
		zap.String("app_id", appID),
		zap.Int("accepted", acceptedCount),
		zap.Int("rejected", rejectedCount),
		zap.Float64("duration_seconds", duration),
	)
}
