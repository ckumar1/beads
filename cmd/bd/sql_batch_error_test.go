package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
)

// batchResult is what the server answers for one statement of a batch: an
// error, an OK (no columns), or a result set.
type batchResult struct {
	cols   []string
	rows   [][]driver.Value
	err    error // the statement failed: an error packet in place of a result
	rowErr error // the statement failed after its rows had started
}

// batchConn answers every query with a scripted batch, as go-sql-driver/mysql
// does: QueryContext stops at the first statement that has a result set and
// skips OK results before it. An error further on comes from NextResultSet, or
// from Close, which reads whatever the caller left unread.
type batchConn struct{ results []batchResult }

func (c *batchConn) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *batchConn) Driver() driver.Driver                        { return nil }
func (c *batchConn) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("not scripted") }
func (c *batchConn) Close() error                                 { return nil }
func (c *batchConn) Begin() (driver.Tx, error)                    { return nil, errors.New("not scripted") }

func (c *batchConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	r := &batchRows{pending: c.results}
	if err := r.NextResultSet(); err != nil && err != io.EOF {
		return nil, err
	}
	return r, nil
}

type batchRows struct {
	current batchResult
	pending []batchResult
}

func (r *batchRows) Columns() []string      { return r.current.cols }
func (r *batchRows) HasNextResultSet() bool { return len(r.pending) > 0 }

// fail ends the stream: a server sends nothing after an error packet.
func (r *batchRows) fail(err error) error {
	r.current, r.pending = batchResult{cols: r.current.cols}, nil
	return err
}

func (r *batchRows) Next(d []driver.Value) error {
	if len(r.current.rows) > 0 {
		copy(d, r.current.rows[0])
		r.current.rows = r.current.rows[1:]
		return nil
	}
	if r.current.rowErr != nil {
		return r.fail(r.current.rowErr)
	}
	return io.EOF
}

func (r *batchRows) NextResultSet() error {
	for {
		if r.current.rowErr != nil {
			return r.fail(r.current.rowErr)
		}
		if len(r.pending) == 0 {
			return io.EOF
		}
		r.current, r.pending = r.pending[0], r.pending[1:]
		if r.current.err != nil {
			return r.fail(r.current.err)
		}
		if len(r.current.cols) > 0 {
			return nil
		}
	}
}

func (r *batchRows) Close() error {
	for {
		if err := r.NextResultSet(); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
	}
}

type batchStore struct {
	storage.DoltStorage
	db *sql.DB
}

func (s batchStore) DB() *sql.DB           { return s.db }
func (s batchStore) UnderlyingDB() *sql.DB { return s.db }

// runSQLBatch runs `bd sql <query>` against a server that answers with results.
func runSQLBatch(t *testing.T, asJSON bool, query string, results []batchResult) (stdout, stderr string, err error) {
	t.Helper()
	db := sql.OpenDB(&batchConn{results: results})
	t.Cleanup(func() { _ = db.Close() })

	oldStore, oldCtx, oldJSON, oldMode, oldCmdCtx := store, rootCtx, jsonOutput, serverMode, cmdCtx
	t.Cleanup(func() {
		store, rootCtx, jsonOutput, serverMode, cmdCtx = oldStore, oldCtx, oldJSON, oldMode, oldCmdCtx
	})
	store, rootCtx, jsonOutput, serverMode, cmdCtx = batchStore{db: db}, context.Background(), asJSON, true, nil

	stderr = captureStderrDuring(t, func() {
		stdout = captureStdout(t, func() error {
			err = sqlCmd.RunE(sqlCmd, []string{query})
			return nil
		})
	})
	return stdout, stderr, err
}

func exitCodeOf(err error) int {
	var exit *exitError
	if errors.As(err, &exit) {
		return exit.Code
	}
	if err != nil {
		return -1
	}
	return 0
}

func TestSQLBatchReportsALaterStatementsError(t *testing.T) {
	one := batchResult{cols: []string{"n"}, rows: [][]driver.Value{{int64(1)}}}
	status := batchResult{cols: []string{"status"}, rows: [][]driver.Value{{int64(0)}}}
	ok := batchResult{}
	duplicate := batchResult{err: errors.New("duplicate primary key given: [1]")}
	noTable := batchResult{err: errors.New("table not found: no_such_table")}

	cases := []struct {
		name    string
		query   string
		results []batchResult
		want    string
	}{
		{"select then a failing insert", "SELECT 1 AS n; INSERT INTO t VALUES (1)", []batchResult{one, duplicate}, "duplicate primary key"},
		{"call then a failing call", "CALL DOLT_ADD('t'); CALL DOLT_ADD('no_such_table')", []batchResult{status, noTable}, "table not found"},
		{"insert, select, then a failing insert", "INSERT INTO t VALUES (2); SELECT 1 AS n; INSERT INTO t VALUES (1)", []batchResult{ok, one, duplicate}, "duplicate primary key"},
		{"failure behind a second result set", "SELECT 1 AS n; SELECT 1 AS n; INSERT INTO t VALUES (1)", []batchResult{one, one, duplicate}, "duplicate primary key"},
		{"failure while a later result set is read", "SELECT 1 AS n; SELECT 1 AS n", []batchResult{one, {cols: one.cols, rows: one.rows, rowErr: errors.New("row read failed")}}, "row read failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, err := runSQLBatch(t, false, tc.query, tc.results)
			if code := exitCodeOf(err); code != 1 {
				t.Fatalf("bd sql exit code = %d for a batch that failed, want 1\nstdout: %s", code, stdout)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Errorf("stderr = %q, want it to hold %q", stderr, tc.want)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing from a failed batch", stdout)
			}
		})
		t.Run(tc.name+" as json", func(t *testing.T) {
			stdout, _, err := runSQLBatch(t, true, tc.query, tc.results)
			if code := exitCodeOf(err); code != 1 {
				t.Fatalf("bd sql --json exit code = %d for a batch that failed, want 1\nstdout: %s", code, stdout)
			}
			var got struct {
				Error string `json:"error"`
			}
			if jsonErr := json.Unmarshal([]byte(stdout), &got); jsonErr != nil {
				t.Fatalf("stdout is not one JSON object: %v\n%s", jsonErr, stdout)
			}
			if !strings.Contains(got.Error, tc.want) {
				t.Errorf("error = %q, want it to hold %q", got.Error, tc.want)
			}
		})
	}
}

// On the direct path, a batch in which nothing fails prints its first result
// set, or OK when no statement returned one.
func TestSQLBatchWithoutAFailurePrintsTheFirstResultSetOrOK(t *testing.T) {
	first := batchResult{cols: []string{"n"}, rows: [][]driver.Value{{int64(1)}}}
	second := batchResult{cols: []string{"m"}, rows: [][]driver.Value{{int64(2)}}}
	cases := []struct {
		name    string
		query   string
		results []batchResult
		want    string
	}{
		{"one select", "SELECT 1 AS n", []batchResult{first}, "n\n-\n1\n(1 rows)\n"},
		{"two selects", "SELECT 1 AS n; SELECT 2 AS m", []batchResult{first, second}, "n\n-\n1\n(1 rows)\n"},
		{"select then an insert", "SELECT 1 AS n; INSERT INTO t VALUES (2)", []batchResult{first, {}}, "n\n-\n1\n(1 rows)\n"},
		{"no result set at all", "INSERT INTO t VALUES (2); INSERT INTO t VALUES (3)", []batchResult{{}, {}}, "OK\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, err := runSQLBatch(t, false, tc.query, tc.results)
			if err != nil {
				t.Fatalf("bd sql failed: %v\nstderr: %s", err, stderr)
			}
			if stdout != tc.want {
				t.Errorf("stdout = %q, want %q", stdout, tc.want)
			}
		})
	}
}
