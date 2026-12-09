package store

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/rqlite/gorqlite"
)

// rqliteDriverName is the database/sql driver name registered below. It uses
// gorqlite for cluster discovery, retries, and SQLite-over-HTTP execution while
// decoding query responses with json.Decoder.UseNumber so 64-bit integers keep
// full precision.
const rqliteDriverName = "rqlite-int"

// rqliteDriver opens gorqlite connections with an HTTP transport that captures
// raw /db/query JSON bodies before gorqlite's internal json.Unmarshal converts
// numbers to float64.
//
// Upstream gorqlite hardcodes json.Unmarshal into [][]interface{}, which rounds
// 64-bit Unix nanosecond timestamps (~1.8e18) to IEEE 754 float64's 53-bit
// significand (losing ~256ns of precision and breaking int64 scanning). Using
// gorqlite.OpenWithClient preserves cluster discovery, leader failover, auth,
// and error parsing while letting this driver decode query rows with UseNumber.
type rqliteDriver struct {
	transport http.RoundTripper
}

func init() {
	sql.Register(rqliteDriverName, &rqliteDriver{})
}

func (d *rqliteDriver) Open(name string) (driver.Conn, error) {
	conn, err := gorqlite.OpenWithClient(name, rqliteHTTPClient(name, d.transport))
	if err != nil {
		return nil, err
	}
	return &rqliteConn{conn: conn}, nil
}

// rqliteHTTPClient mirrors gorqlite's default HTTP client behavior (including
// the URL ?timeout=<seconds> option) while installing the query body capture
// transport.
func rqliteHTTPClient(dsn string, transport http.RoundTripper) *http.Client {
	timeout := gorqlite.DefaultHTTPClient.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if u, err := url.Parse(dsn); err == nil {
		if raw := u.Query().Get("timeout"); raw != "" {
			if secs, err := strconv.Atoi(raw); err == nil && secs >= 0 {
				timeout = time.Duration(secs) * time.Second
			}
		}
	}
	base := transport
	if base == nil {
		base = gorqlite.DefaultHTTPClient.Transport
	}
	if base == nil {
		base = http.DefaultTransport
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: &rqliteCaptureTransport{base: base},
	}
}

type rqliteCaptureKey struct{}

type rqliteCapture struct {
	body []byte
}

// rqliteCaptureTransport copies the raw 200 OK /db/query response body into
// the per-query capture slot on the request context before handing the unread
// body back to gorqlite.
type rqliteCaptureTransport struct {
	base http.RoundTripper
}

func (t *rqliteCaptureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	capture, ok := req.Context().Value(rqliteCaptureKey{}).(*rqliteCapture)
	if !ok || capture == nil || resp.StatusCode != http.StatusOK || req.URL == nil || req.URL.Path != "/db/query" {
		return resp, nil
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}
	capture.body = body
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

type rqliteConn struct {
	conn *gorqlite.Connection
}

func (c *rqliteConn) Prepare(query string) (driver.Stmt, error) {
	return &rqliteStmt{query: query, conn: c.conn}, nil
}

func (c *rqliteConn) Close() error {
	c.conn.Close()
	return nil
}

func (c *rqliteConn) Begin() (driver.Tx, error) {
	return rqliteTx{}, nil
}

type rqliteTx struct{}

func (rqliteTx) Commit() error   { return nil }
func (rqliteTx) Rollback() error { return nil }

type rqliteStmt struct {
	query string
	conn  *gorqlite.Connection
}

func (s *rqliteStmt) Close() error { return nil }

func (s *rqliteStmt) NumInput() int { return -1 }

func (s *rqliteStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), positionalNamedValues(args))
}

func (s *rqliteStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	stmt, err := bindRqliteArgs(s.query, args)
	if err != nil {
		return nil, err
	}
	wr, err := s.conn.WriteOneParameterizedContext(ctx, stmt)
	if err != nil {
		return nil, err
	}
	return rqliteResult{wr: wr}, nil
}

func (s *rqliteStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), positionalNamedValues(args))
}

func (s *rqliteStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	stmt, err := bindRqliteArgs(s.query, args)
	if err != nil {
		return nil, err
	}
	capture := &rqliteCapture{}
	qctx := context.WithValue(ctx, rqliteCaptureKey{}, capture)
	qr, err := s.conn.QueryOneParameterizedContext(qctx, stmt)
	if err != nil {
		return nil, err
	}
	if qr.Err != nil {
		return nil, qr.Err
	}
	return decodeRqliteRows(capture.body)
}

func positionalNamedValues(args []driver.Value) []driver.NamedValue {
	named := make([]driver.NamedValue, len(args))
	for i, arg := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: arg}
	}
	return named
}

func bindRqliteArgs(query string, args []driver.NamedValue) (gorqlite.ParameterizedStatement, error) {
	bound := make([]any, len(args))
	for _, arg := range args {
		if arg.Name != "" {
			return gorqlite.ParameterizedStatement{}, fmt.Errorf("store: rqlite does not support named parameter %q", arg.Name)
		}
		if arg.Ordinal < 1 || arg.Ordinal > len(args) {
			return gorqlite.ParameterizedStatement{}, fmt.Errorf("store: rqlite parameter ordinal %d out of range", arg.Ordinal)
		}
		bound[arg.Ordinal-1] = arg.Value
	}
	return gorqlite.ParameterizedStatement{Query: query, Arguments: bound}, nil
}

type rqliteResult struct {
	wr gorqlite.WriteResult
}

func (r rqliteResult) LastInsertId() (int64, error) { //nolint:revive // database/sql/driver.Result method name
	return r.wr.LastInsertID, r.wr.Err
}

func (r rqliteResult) RowsAffected() (int64, error) {
	return r.wr.RowsAffected, r.wr.Err
}

type rqliteQueryResponse struct {
	Results []struct {
		Columns []string `json:"columns"`
		Values  [][]any  `json:"values"`
	} `json:"results"`
}

func decodeRqliteRows(body []byte) (*rqliteRows, error) {
	if len(body) == 0 {
		return nil, errors.New("store: rqlite query returned empty response")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()

	var resp rqliteQueryResponse
	if err := dec.Decode(&resp); err != nil {
		return nil, fmt.Errorf("store: decode rqlite query response: %w", err)
	}
	if len(resp.Results) == 0 {
		return &rqliteRows{row: -1}, nil
	}
	first := resp.Results[0]
	return &rqliteRows{
		columns: first.Columns,
		values:  first.Values,
		row:     -1,
	}, nil
}

// rqliteRows iterates over rows decoded with json.Decoder.UseNumber so integer
// values are returned as exact int64 without passing through float64.
type rqliteRows struct {
	columns []string
	values  [][]any
	row     int
}

func (r *rqliteRows) Columns() []string {
	return r.columns
}

func (r *rqliteRows) Close() error {
	return nil
}

func (r *rqliteRows) Next(dest []driver.Value) error {
	r.row++
	if r.row >= len(r.values) {
		return io.EOF
	}
	row := r.values[r.row]
	if len(row) < len(dest) {
		return fmt.Errorf("store: rqlite row has %d values, want at least %d", len(row), len(dest))
	}
	for i := range dest {
		val, err := decodeRqliteValue(row[i])
		if err != nil {
			return err
		}
		dest[i] = val
	}
	return nil
}

func decodeRqliteValue(v any) (driver.Value, error) {
	if v == nil {
		return nil, nil
	}
	switch val := v.(type) {
	case json.Number:
		if i, err := val.Int64(); err == nil {
			return i, nil
		}
		f, err := val.Float64()
		if err != nil {
			return nil, fmt.Errorf("store: decode rqlite number %q: %w", val, err)
		}
		return f, nil
	case string, bool, []byte, int64, float64, time.Time:
		return val, nil
	default:
		return nil, fmt.Errorf("store: unsupported rqlite value type %T", v)
	}
}

var (
	_ driver.Driver           = (*rqliteDriver)(nil)
	_ driver.Conn             = (*rqliteConn)(nil)
	_ driver.Stmt             = (*rqliteStmt)(nil)
	_ driver.StmtExecContext  = (*rqliteStmt)(nil)
	_ driver.StmtQueryContext = (*rqliteStmt)(nil)
)
