package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/argusxdr/argus/internal/auth"
	"github.com/argusxdr/argus/internal/storage"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// QueryRequest is the JSON body for POST /api/v1/query.
type QueryRequest struct {
	SQL   string `json:"sql"`
	Limit int    `json:"limit"` // default 1000, max 5000
}

const (
	// maxQueryBody is ClickHouse's own default limit on the length of a query
	maxQueryBody = 256 << 10
	// maxConcurrentQueries bounds the memory that results take up. One needs up
	// to about 100 MB (measured), since storage.QueryClient stops at 32 MB of
	// rows.
	maxConcurrentQueries = 3
	// maxUserQueries leaves room for others beside a user who sends many. It also
	// counts queries that ClickHouse still runs after Argus gave up on them, so
	// one user takes up 2 of the 4 that the profile of argus_query allows.
	maxUserQueries = 2
	// maxQueryWait is how long a request waits for its turn
	maxQueryWait = 5 * time.Second
	// queryPollInterval is how often to look whether an abandoned query has ended
	queryPollInterval = 500 * time.Millisecond
	// maxQueryUnknown is how long to go on if ClickHouse does not say. After that
	// only its own limit on the queries of argus_query is left.
	maxQueryUnknown = time.Minute
)

// queryRefusals are the reasons for which it is up to the user to change the query.
var queryRefusals = []error{
	storage.ErrQuerySettings, storage.ErrQueryType, storage.ErrQueryTotals, storage.ErrQueryColumns,
	storage.ErrQueryRejected, storage.ErrQueryNotSelect, storage.ErrQueryTooLarge, storage.ErrQueryMemory,
}

// queryRunner runs SQL written by users. *storage.QueryClient implements it.
type queryRunner interface {
	QueryLimit(ctx context.Context, id, sql string, limit int) (rows []json.RawMessage, truncated bool, err error)
}

// querySlots limits how many queries run at once, in all and per user.
type querySlots struct {
	all   chan struct{}
	users sync.Map // user ID to chan struct{}; one small channel per user, kept
}

// acquire waits for a slot until ctx ends. If ok, the caller must release both
// the common slot and the user's own.
func (s *querySlots) acquire(ctx context.Context, user uuid.UUID) (releaseCommon, releaseOwn func(), ok bool) {
	// The user's own slot comes first, so that nobody waits in the common queue
	// more often than they may run
	own, _ := s.users.LoadOrStore(user, make(chan struct{}, maxUserQueries))
	mine := own.(chan struct{})
	select {
	case mine <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, false
	}
	select {
	case s.all <- struct{}{}:
		return func() { <-s.all }, func() { <-mine }, true
	case <-ctx.Done():
		<-mine
		return nil, nil, false
	}
}

// waitForEnd returns when ClickHouse has ended a query that Argus gave up on.
func (h *QueryHandler) waitForEnd(queryID string) {
	for known := time.Now(); time.Since(known) < maxQueryUnknown; {
		time.Sleep(queryPollInterval)
		ctx, cancel := context.WithTimeout(context.Background(), maxQueryWait)
		running, err := h.queryRunning(ctx, queryID)
		cancel()
		if err == nil && !running {
			return
		}
		if err == nil {
			known = time.Now()
		}
	}
	h.log.Warn("cannot tell whether ClickHouse has ended a query", zap.String("query_id", queryID))
}

// SetQueryClient enables POST /api/v1/query. The main ClickHouse connection is
// never used in its place.
func (h *QueryHandler) SetQueryClient(c *storage.QueryClient) { h.query = c }

// handlePostQuery handles POST /api/v1/query. What the SQL may do is decided by
// storage.QueryClient.
func (h *QueryHandler) handlePostQuery(w http.ResponseWriter, r *http.Request) {
	if h.query == nil {
		h.writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: "query endpoint not configured"})
		return
	}

	var req QueryRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxQueryBody)).Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			h.writeJSON(w, http.StatusRequestEntityTooLarge, ErrorResponse{Error: "request body too large"})
			return
		}
		h.writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid JSON body"})
		return
	}
	if req.SQL == "" {
		h.writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "sql is required"})
		return
	}

	// A convenience, not a safeguard: shorten the result of an open-ended query
	limit := 0
	if !strings.Contains(strings.ToUpper(req.SQL), "LIMIT") {
		if limit = req.Limit; limit <= 0 || limit > 5000 {
			limit = 1000
		}
	}

	// The common slot is held until the response is sent, because the result is in
	// memory until then. The user's own is held until ClickHouse is done as well.
	userID, _ := auth.UserIDFromContext(r.Context())
	wait, cancel := context.WithTimeout(r.Context(), maxQueryWait)
	defer cancel()
	releaseCommon, releaseOwn, ok := h.querySlots.acquire(wait, userID)
	if !ok {
		w.Header().Set("Retry-After", "5")
		h.writeJSON(w, http.StatusServiceUnavailable, ErrorResponse{Error: storage.ErrQueryBusy.Error()})
		return
	}
	defer releaseCommon()

	handedOver := false
	defer func() {
		if !handedOver {
			releaseOwn()
		}
	}()

	start := time.Now()
	outcome := queryOutcome{id: uuid.NewString(), panicked: true}
	defer func() { h.logQuery(userID, req.SQL, outcome) }()
	rows, truncated, err := h.query.QueryLimit(r.Context(), outcome.id, req.SQL, limit)
	outcome = queryOutcome{id: outcome.id, took: time.Since(start), rows: len(rows), truncated: truncated, err: err}

	var abandoned *storage.AbandonedError
	if errors.As(err, &abandoned) {
		handedOver = true
		go func() {
			defer releaseOwn()
			h.waitForEnd(abandoned.QueryID)
		}()
	}
	if err != nil {
		status, reason := http.StatusServiceUnavailable, storage.ErrQueryUnavailable
		var notAllowed *storage.FunctionNotAllowedError
		switch {
		case errors.As(err, &notAllowed):
			status, reason = http.StatusBadRequest, notAllowed
		case errors.Is(err, storage.ErrQueryBusy):
			w.Header().Set("Retry-After", "5")
			reason = storage.ErrQueryBusy
		case errors.Is(err, storage.ErrQueryTimeout):
			status, reason = http.StatusGatewayTimeout, storage.ErrQueryTimeout
		default:
			for _, refusal := range queryRefusals {
				if errors.Is(err, refusal) {
					status, reason = http.StatusBadRequest, refusal
				}
			}
		}
		h.writeJSON(w, status, ErrorResponse{Error: reason.Error()})
		return
	}
	writeRows(w, rows, truncated, outcome.took)
}

// writeRows sends the rows, which are JSON already, without a second copy. The
// total is that of the rows sent; if truncated, the query has more.
func writeRows(w http.ResponseWriter, rows []json.RawMessage, truncated bool, took time.Duration) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"rows":[`)
	for i, row := range rows {
		if i > 0 {
			_, _ = io.WriteString(w, ",")
		}
		_, _ = w.Write(row)
	}
	_, _ = fmt.Fprintf(w, `],"total":%d,"truncated":%t,"execution_time_ms":%d}`, len(rows), truncated, took.Milliseconds())
}

// queryOutcome is what the log says about a query, besides the SQL.
type queryOutcome struct {
	id        string
	took      time.Duration
	rows      int
	truncated bool
	err       error
	panicked  bool
}

func (o queryOutcome) class() string {
	switch {
	case o.panicked:
		return "panic"
	case o.err == nil:
		return "ok"
	case errors.Is(o.err, storage.ErrQueryTimeout):
		return "timed out"
	case errors.Is(o.err, storage.ErrQueryBusy):
		return "busy"
	case errors.Is(o.err, storage.ErrQueryTooLarge), errors.Is(o.err, storage.ErrQueryMemory):
		return "too much data"
	case errors.Is(o.err, storage.ErrQueryUnavailable):
		return "unavailable"
	default:
		return "rejected"
	}
}

// logQuery writes the only record of who ran a query: ClickHouse keeps none for
// argus_query. It leaves out the SQL, which can hold personal data or a password,
// and the text of errors that may quote it.
func (h *QueryHandler) logQuery(userID uuid.UUID, sql string, o queryOutcome) {
	hash := sha256.Sum256([]byte(sql))
	fields := []zap.Field{
		zap.String("result", o.class()),
		zap.Stringer("user_id", userID),
		zap.String("query_id", o.id),
		zap.Int("sql_length", len(sql)),
		zap.String("sql_hash", hex.EncodeToString(hash[:6])),
		zap.Int("rows", o.rows),
		zap.Bool("truncated", o.truncated),
		zap.Duration("duration", o.took),
	}
	var exception *clickhouse.Exception
	if errors.As(o.err, &exception) {
		fields = append(fields, zap.Int32("clickhouse_code", exception.Code))
	} else if errors.Is(o.err, storage.ErrQueryUnavailable) {
		fields = append(fields, zap.Error(o.err)) // a network error
	}
	h.log.Info("user query", fields...)
}

// writeJSON encodes before it sends the status, because a query can return
// values that JSON cannot hold, such as NaN.
func (h *QueryHandler) writeJSON(w http.ResponseWriter, status int, body any) {
	data, err := json.Marshal(body)
	if err != nil {
		h.log.Warn("response cannot be encoded as JSON", zap.Error(err))
		status, data = http.StatusInternalServerError, []byte(`{"error":"result cannot be encoded"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
