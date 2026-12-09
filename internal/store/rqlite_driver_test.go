package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newMockRqliteServer(t *testing.T, queryHandler, execHandler http.HandlerFunc) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status":
			host := strings.TrimPrefix(srv.URL, "http://")
			_, _ = io.WriteString(w, `{"store":{"leader":{"node_id":"node1"},"metadata":{"node1":{"api_addr":"`+host+`"}}}}`)
		case "/db/query":
			if queryHandler != nil {
				queryHandler(w, r)
				return
			}
			_, _ = io.WriteString(w, `{"results":[{}]}`)
		case "/db/execute":
			if execHandler != nil {
				execHandler(w, r)
				return
			}
			_, _ = io.WriteString(w, `{"results":[{"last_insert_id":1,"rows_affected":1}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRqliteDriverPreservesExactInt64Timestamps(t *testing.T) {
	const exactNanos int64 = 1795071707391408053 // loses ~75ns if decoded via float64

	var (
		mu          sync.Mutex
		execPayload string
	)
	srv := newMockRqliteServer(t,
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"results":[{"columns":["ts","max_i64","min_i64","count","ratio","name","flag","empty"],"values":[[1795071707391408053,9223372036854775807,-9223372036854775808,42,1.5,"text",true,null]]}]}`)
		},
		func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			execPayload = string(body)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"results":[{"last_insert_id":7,"rows_affected":2}]}`)
		},
	)

	db, err := sql.Open(rqliteDriverName, srv.URL+"?timeout=5")
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()
	res, err := db.ExecContext(ctx, `INSERT INTO t (ts) VALUES (?)`, exactNanos)
	if err != nil {
		t.Fatalf("ExecContext() error = %v", err)
	}
	if id, err := res.LastInsertId(); err != nil || id != 7 {
		t.Fatalf("LastInsertId() = %d, %v; want 7", id, err)
	}
	if affected, err := res.RowsAffected(); err != nil || affected != 2 {
		t.Fatalf("RowsAffected() = %d, %v; want 2", affected, err)
	}
	mu.Lock()
	gotPayload := execPayload
	mu.Unlock()
	if !strings.Contains(gotPayload, "1795071707391408053") {
		t.Fatalf("exec payload = %s, want exact int64 argument", gotPayload)
	}

	var (
		ts     int64
		maxI64 int64
		minI64 int64
		count  int64
		ratio  float64
		name   string
		flag   bool
		empty  sql.NullString
	)
	err = db.QueryRowContext(ctx, `SELECT ts, max_i64, min_i64, count, ratio, name, flag, empty FROM t`).
		Scan(&ts, &maxI64, &minI64, &count, &ratio, &name, &flag, &empty)
	if err != nil {
		t.Fatalf("QueryRowContext().Scan() error = %v", err)
	}
	if ts != exactNanos {
		t.Fatalf("ts = %d, want exact %d (diff = %d)", ts, exactNanos, ts-exactNanos)
	}
	if maxI64 != math.MaxInt64 {
		t.Fatalf("max_i64 = %d, want %d", maxI64, int64(math.MaxInt64))
	}
	if minI64 != math.MinInt64 {
		t.Fatalf("min_i64 = %d, want %d", minI64, int64(math.MinInt64))
	}
	if count != 42 {
		t.Fatalf("count = %d, want 42", count)
	}
	if ratio != 1.5 {
		t.Fatalf("ratio = %v, want 1.5", ratio)
	}
	if name != "text" {
		t.Fatalf("name = %q, want text", name)
	}
	if !flag {
		t.Fatal("flag = false, want true")
	}
	if empty.Valid {
		t.Fatalf("empty = %#v, want NULL", empty)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx() error = %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	tx2, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx(rollback) error = %v", err)
	}
	if err := tx2.Rollback(); err != nil {
		t.Fatalf("Rollback() error = %v", err)
	}
}

func TestRqliteDriverLegacyStmtMethodsAndErrors(t *testing.T) {
	srv := newMockRqliteServer(t,
		func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "fail") {
				_, _ = io.WriteString(w, `{"results":[{"error":"no such table: fail"}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"results":[{"columns":["v"],"values":[[99]]}]}`)
		},
		func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "fail") {
				_, _ = io.WriteString(w, `{"results":[{"error":"write boom"}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"results":[{"rows_affected":1}]}`)
		},
	)

	d := &rqliteDriver{}
	conn, err := d.Open(srv.URL)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer func() { _ = conn.Close() }()

	stmt, err := conn.Prepare("SELECT ?")
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	if stmt.NumInput() != -1 {
		t.Fatalf("NumInput() = %d, want -1", stmt.NumInput())
	}
	rStmt := stmt.(*rqliteStmt)

	// Legacy non-context Exec/Query paths.
	if _, err := rStmt.Exec([]driver.Value{"ok"}); err != nil {
		t.Fatalf("Exec() error = %v", err)
	}
	rows, err := rStmt.Query([]driver.Value{"ok"})
	if err != nil {
		t.Fatalf("Query() error = %v", err)
	}
	if cols := rows.Columns(); len(cols) != 1 || cols[0] != "v" {
		t.Fatalf("Columns() = %v", cols)
	}
	dest := make([]driver.Value, 1)
	if err := rows.Next(dest); err != nil {
		t.Fatalf("Next() error = %v", err)
	}
	if v, ok := dest[0].(int64); !ok || v != 99 {
		t.Fatalf("dest[0] = %#v (%T), want int64(99)", dest[0], dest[0])
	}
	if err := rows.Next(dest); !errors.Is(err, io.EOF) {
		t.Fatalf("second Next() = %v, want io.EOF", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("rows.Close() error = %v", err)
	}

	// Statement errors from rqlite propagate from ExecContext and QueryContext.
	failStmt, err := conn.Prepare("SELECT fail")
	if err != nil {
		t.Fatalf("Prepare(fail) error = %v", err)
	}
	if _, err := failStmt.(*rqliteStmt).QueryContext(context.Background(), nil); err == nil {
		t.Fatal("QueryContext(fail) expected error")
	}
	if _, err := failStmt.(*rqliteStmt).ExecContext(context.Background(), nil); err == nil {
		t.Fatal("ExecContext(fail) expected error")
	}

	// Named parameters are rejected.
	if _, err := rStmt.ExecContext(context.Background(), []driver.NamedValue{{Name: "x", Ordinal: 1, Value: 1}}); err == nil {
		t.Fatal("ExecContext(named) expected error")
	}
	if _, err := rStmt.QueryContext(context.Background(), []driver.NamedValue{{Name: "x", Ordinal: 1, Value: 1}}); err == nil {
		t.Fatal("QueryContext(named) expected error")
	}
	if _, err := bindRqliteArgs("SELECT ?", []driver.NamedValue{{Ordinal: 0, Value: 1}}); err == nil {
		t.Fatal("bindRqliteArgs(ordinal 0) expected error")
	}
	if err := stmt.Close(); err != nil {
		t.Fatalf("stmt.Close() error = %v", err)
	}
}

func TestRqliteDriverOpenError(t *testing.T) {
	d := &rqliteDriver{
		transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, io.ErrClosedPipe
		}),
	}
	if _, err := d.Open("http://127.0.0.1:4001"); err == nil {
		t.Fatal("Open() expected transport error")
	}
}

func TestRqliteCaptureTransportEdgeCases(t *testing.T) {
	// Non-200 response leaves capture empty and returns response untouched.
	tr := &rqliteCaptureTransport{
		base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Body:       io.NopCloser(strings.NewReader("err")),
			}, nil
		}),
	}
	capture := &rqliteCapture{}
	req, err := http.NewRequestWithContext(context.WithValue(context.Background(), rqliteCaptureKey{}, capture), http.MethodPost, "http://example/db/query", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext() error = %v", err)
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip() error = %v", err)
	}
	_ = resp.Body.Close()
	if len(capture.body) != 0 {
		t.Fatalf("capture.body = %q, want empty on 500", capture.body)
	}

	// Read error on body propagates.
	trErr := &rqliteCaptureTransport{
		base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(errReader{}),
			}, nil
		}),
	}
	if _, err := trErr.RoundTrip(req); err == nil {
		t.Fatal("RoundTrip() expected body read error")
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestDecodeRqliteRowsAndValues(t *testing.T) {
	if _, err := decodeRqliteRows(nil); err == nil {
		t.Fatal("decodeRqliteRows(nil) expected error")
	}
	if _, err := decodeRqliteRows([]byte("{invalid")); err == nil {
		t.Fatal("decodeRqliteRows(invalid) expected error")
	}

	emptyRows, err := decodeRqliteRows([]byte(`{"results":[]}`))
	if err != nil {
		t.Fatalf("decodeRqliteRows(empty results) error = %v", err)
	}
	if err := emptyRows.Next(nil); !errors.Is(err, io.EOF) {
		t.Fatalf("Next(empty results) = %v, want io.EOF", err)
	}

	shortRows, err := decodeRqliteRows([]byte(`{"results":[{"columns":["a","b"],"values":[[1]]}]}`))
	if err != nil {
		t.Fatalf("decodeRqliteRows(short) error = %v", err)
	}
	if err := shortRows.Next(make([]driver.Value, 2)); err == nil {
		t.Fatal("Next(short row) expected error")
	}

	if v, err := decodeRqliteValue(json.Number("1e100")); err != nil || v != float64(1e100) {
		t.Fatalf("decodeRqliteValue(1e100) = %#v, %v", v, err)
	}
	if _, err := decodeRqliteValue(json.Number("not-a-number")); err == nil {
		t.Fatal("decodeRqliteValue(bad number) expected error")
	}
	if _, err := decodeRqliteValue(map[string]any{"x": 1}); err == nil {
		t.Fatal("decodeRqliteValue(map) expected error")
	}

	now := time.Now().UTC()
	if v, err := decodeRqliteValue(now); err != nil || v != now {
		t.Fatalf("decodeRqliteValue(time) = %#v, %v", v, err)
	}

	badValueRows := &rqliteRows{columns: []string{"a"}, values: [][]any{{map[string]any{}}}, row: -1}
	if err := badValueRows.Next(make([]driver.Value, 1)); err == nil {
		t.Fatal("Next(bad value) expected error")
	}
}
