package storage

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
)

// What went wrong with a user's query, in words that are safe to send back.
// Match with errors.Is; the wrapped error has the detail for the log.
var (
	ErrQueryRejected    = errors.New("query rejected")
	ErrQueryNotSelect   = errors.New("only SELECT statements are allowed")
	ErrQuerySettings    = errors.New("SETTINGS is not allowed")
	ErrQueryType        = errors.New("a type must be a plain string, and not an AggregateFunction")
	ErrQueryTotals      = errors.New("WITH TOTALS is not supported, use ROLLUP")
	ErrQueryColumns     = errors.New("two columns have the same name, rename one with AS")
	ErrQueryTimeout     = errors.New("query timed out")
	ErrQueryBusy        = errors.New("too many queries are running, try again")
	ErrQueryTooLarge    = errors.New("query returned too many rows or too much data")
	ErrQueryMemory      = errors.New("query needs too much memory")
	ErrQueryUnavailable = errors.New("query endpoint unavailable")
)

// AbandonedError wraps the error of a query that Argus gave up on. ClickHouse may
// go on running it, even for minutes: it cannot stop in the middle of a function.
type AbandonedError struct {
	QueryID string // for ClickHouse.QueryRunning
	Err     error
}

func (e *AbandonedError) Error() string { return e.Err.Error() }
func (e *AbandonedError) Unwrap() error { return e.Err }

const (
	// maxQueryRows repeats the max_result_rows of argus_query, because
	// ClickHouse does not apply that limit to every form of SELECT.
	maxQueryRows = 10000
	// queryTimeout is a little over the user's max_execution_time, so that
	// ClickHouse normally ends a slow query itself.
	queryTimeout = 12 * time.Second

	// Server error codes, from ClickHouse's ErrorCodes.cpp
	codeTooManyRows          = 158
	codeTimeoutExceeded      = 159
	codeSocketTimeout        = 209
	codeNetworkError         = 210
	codeTooManyQueries       = 202
	codeMemoryLimitExceeded  = 241
	codeThrowIf              = 395
	codeTooManyRowsOrBytes   = 396
	codeAuthenticationFailed = 516
)

// QueryClient runs SQL written by users. It connects as argus_query, defined in
// deployments/clickhouse/users.d/argus.xml, whose grants and limits cover tables
// and resources. checkFormattedQuery covers functions, which need no grant.
type QueryClient struct {
	conn driver.Conn
}

// NewQueryClient takes the DSN of the restricted user, with its password. It does
// not connect: each query does so if needed, and checks that the user is read-only.
func NewQueryClient(dsn string) (*QueryClient, error) {
	opts, err := parseClickHouseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("invalid ClickHouse query DSN: %w", err)
	}
	if opts.Auth.Password == "" {
		return nil, errors.New("the ClickHouse query DSN has no password")
	}
	if opts.Protocol != clickhouse.Native {
		return nil, errors.New("the ClickHouse query DSN must use the native protocol")
	}
	limitResponses(opts)
	conn, err := clickhouse.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("invalid ClickHouse query DSN: %w", err)
	}
	return &QueryClient{conn: conn}, nil
}

// Close closes the connection.
func (c *QueryClient) Close() error { return c.conn.Close() }

// jsonRows makes ClickHouse send each row as one JSON object in a string. The
// driver decodes other types into far more memory than they take up on the wire,
// and allocates by the lengths that a block announces before it has read them.
// Here the only lengths are those of the rows, which ClickHouse checks first.
// The cast matters: formatRow returns a LowCardinality for such an argument, and
// then many rows can share one long string on the wire, but not in memory.
// The profile of argus_query has the settings for how values are written.
var jsonRows = fmt.Sprintf(`
	SELECT row FROM (SELECT CAST(formatRowNoNewline('JSONEachRow', *), 'String') AS row FROM (%%s))
	WHERE NOT throwIf(length(row) > %d)`, maxQueryBytes)

// Query runs one SELECT and returns its rows as JSON objects. Every error it
// returns matches one of the ErrQuery values or is a FunctionNotAllowedError. It
// is an AbandonedError too if ClickHouse may still be busy with the query.
func (c *QueryClient) Query(ctx context.Context, sql string) ([]json.RawMessage, error) {
	rows, _, err := c.QueryLimit(ctx, uuid.NewString(), sql, 0)
	return rows, err
}

// QueryLimit is like Query, but returns only the first limit rows of a longer
// result, and whether it was longer. A limit of 0 means none: a result over
// maxQueryRows is an error. ClickHouse knows the query by id, which must be new.
func (c *QueryClient) QueryLimit(ctx context.Context, id, sql string, limit int) (result []json.RawMessage, truncated bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	sql, err = c.format(ctx, id, sql)
	if err != nil {
		return nil, false, err
	}
	if limit > 0 {
		// Inside jsonRows, so that ClickHouse does not read and format more rows than
		// needed. The one more shows that there are more.
		sql = fmt.Sprintf("SELECT * FROM (%s) LIMIT %d", sql, limit+1)
	}

	rows, err := c.conn.Query(clickhouse.Context(ctx, clickhouse.WithQueryID(id)), fmt.Sprintf(jsonRows, sql))
	if err != nil {
		return nil, false, classifyQueryError(ctx, id, err)
	}
	defer func() {
		cancel() // otherwise Close reads whatever is left of the result
		_ = rows.Close()
	}()

	if t := rows.ColumnTypes(); len(t) != 1 || t[0].DatabaseTypeName() != "String" {
		return nil, false, &AbandonedError{id, fmt.Errorf("%w: rows did not arrive as strings", ErrQueryUnavailable)}
	}

	result = []json.RawMessage{}
	size := 0
	for rows.Next() {
		if limit > 0 && len(result) == limit {
			truncated = true
			continue // to the end, so that the query is not abandoned
		}
		if len(result) == maxQueryRows || size > maxQueryBytes {
			return nil, false, &AbandonedError{id, ErrQueryTooLarge}
		}
		var row json.RawMessage
		if err := rows.Scan((*[]byte)(&row)); err != nil {
			return nil, false, classifyQueryError(ctx, id, err)
		}
		// ClickHouse gives columns of the same name the same value, a wrong one
		if len(result) == 0 && hasDuplicateKey(row) {
			return nil, false, &AbandonedError{id, ErrQueryColumns}
		}
		size += len(row)
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, false, classifyQueryError(ctx, id, err)
	}
	return result, truncated, nil
}

// hasDuplicateKey tells whether a key comes twice in the JSON object itself, not
// counting objects inside it. The object is as ClickHouse writes it: no spaces,
// and the same text always escaped in the same way.
func hasDuplicateKey(object []byte) bool {
	keys := map[string]bool{}
	depth := 0
	for i := 0; i < len(object); i++ {
		switch object[i] {
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		case '"':
			start := i
			for i++; object[i] != '"'; i++ {
				if object[i] == '\\' {
					i++
				}
			}
			if depth == 1 && object[i+1] == ':' {
				key := string(object[start:i])
				if keys[key] {
					return true
				}
				keys[key] = true
			}
		}
	}
	return false
}

// format returns sql as ClickHouse itself writes it, after checking that it may
// run. Only the returned text may be sent: the check says nothing about sql.
func (c *QueryClient) format(ctx context.Context, id, sql string) (string, error) {
	params := clickhouse.Context(ctx,
		// ClickHouse refuses an ID while a query with the same one is ending
		clickhouse.WithQueryID(id+"-format"),
		// In hex, so that no quoting on the way can change it
		clickhouse.WithParameters(clickhouse.Parameters{"sql": hex.EncodeToString([]byte(sql))}))
	var formatted, readonly string
	var stable bool
	err := c.conn.QueryRow(params, `
		WITH formatQuerySingleLine(unhex({sql:String})) AS formatted
		SELECT formatted, formatQuerySingleLine(formatted) = formatted, toString(getSetting('readonly'))`).
		Scan(&formatted, &stable, &readonly)
	if err != nil {
		return "", classifyQueryError(ctx, id, err)
	}
	if readonly != "1" {
		return "", fmt.Errorf("%w: its user is not restricted, readonly is %s, not 1", ErrQueryUnavailable, readonly)
	}
	if !stable {
		// ClickHouse would read it differently from what the user wrote
		return "", fmt.Errorf("%w: its formatted text does not format to itself", ErrQueryRejected)
	}
	err = checkFormattedQuery(formatted)
	if errors.Is(err, errUnreadable) {
		err = fmt.Errorf("%w: %w", ErrQueryRejected, err)
	}
	return formatted, err
}

func classifyQueryError(ctx context.Context, id string, err error) error {
	kind := ErrQueryRejected
	var exception *clickhouse.Exception
	var netErr net.Error
	var opErr *net.OpError
	ended := false // or never started
	deadline, hasDeadline := ctx.Deadline()
	ctxErr := ctx.Err() // once: the timer can run at any moment
	switch {
	case errors.As(err, &exception):
		// Only the code: the text can quote megabytes of the user's data
		ended, err = true, &clickhouse.Exception{Code: exception.Code}
		switch exception.Code {
		case codeTimeoutExceeded:
			kind = ErrQueryTimeout
		case codeTooManyQueries:
			kind = ErrQueryBusy
		case codeTooManyRows, codeTooManyRowsOrBytes, codeThrowIf: // users cannot call throwIf
			kind = ErrQueryTooLarge
		case codeMemoryLimitExceeded:
			kind = ErrQueryMemory
		case codeAuthenticationFailed:
			kind = ErrQueryUnavailable
		}
	case errors.Is(err, errQueryWireBytes):
		kind = ErrQueryTooLarge
	case errors.Is(ctxErr, context.DeadlineExceeded), ctxErr == nil && hasDeadline && !time.Now().Before(deadline):
		// The connection has the same deadline, and its timer can be first
		kind = ErrQueryTimeout
	case errors.As(err, &opErr) && opErr.Op == "dial", errors.Is(err, clickhouse.ErrAcquireConnTimeout):
		kind, ended = ErrQueryUnavailable, true
	case ctxErr != nil, errors.As(err, &netErr), errors.Is(err, io.EOF):
		kind = ErrQueryUnavailable
	}
	err = fmt.Errorf("%w: %w", kind, err)
	if !ended {
		err = &AbandonedError{id, err}
	}
	return err
}
