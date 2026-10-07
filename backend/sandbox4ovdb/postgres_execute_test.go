package sandbox4ovdb

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

type executeProvider struct {
	resourcesErr, monitorErr error
}

func (p *executeProvider) BranchResources(_ context.Context, project, branch string) (NeonBranchResources, error) {
	return NeonBranchResources{ProjectID: project, BranchID: branch, EndpointHost: "ep-test.us-east-2.aws.neon.tech"}, p.resourcesErr
}
func (p *executeProvider) ConnectionInfo(_ context.Context, project, branch, database, role string) (NeonConnection, error) {
	return NeonConnection{ProjectID: project, BranchID: branch, Endpoint: "ep-test.us-east-2.aws.neon.tech", Database: database, Role: role, Password: "private-test-password"}, p.monitorErr
}
func (*executeProvider) RevealRolePassword(context.Context, string, string, string) (string, error) {
	return "private-test-password", nil
}

type executeRows struct {
	pgx.Rows
	fields              []pgconn.FieldDescription
	values              [][]any
	raw                 [][][]byte
	index               int
	valuesErr, finalErr error
	command             string
	closed              bool
}

func (r *executeRows) FieldDescriptions() []pgconn.FieldDescription { return r.fields }
func (r *executeRows) Next() bool                                   { r.index++; return r.index <= len(r.values) }
func (r *executeRows) Values() ([]any, error) {
	return append([]any(nil), r.values[r.index-1]...), r.valuesErr
}
func (r *executeRows) RawValues() [][]byte {
	if r.raw == nil {
		return make([][]byte, len(r.fields))
	}
	return r.raw[r.index-1]
}
func (r *executeRows) Err() error                    { return r.finalErr }
func (r *executeRows) CommandTag() pgconn.CommandTag { return pgconn.NewCommandTag(r.command) }
func (r *executeRows) Close()                        { r.closed = true }

type executeTx struct {
	pgx.Tx
	rows                  *executeRows
	queryErr, commitErr   error
	committed, rolledBack bool
	rollbackDeadline      time.Time
}

func (tx *executeTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return tx.rows, tx.queryErr
}
func (tx *executeTx) Commit(context.Context) error {
	tx.committed = tx.commitErr == nil
	return tx.commitErr
}
func (tx *executeTx) Rollback(ctx context.Context) error {
	tx.rolledBack = true
	tx.rollbackDeadline, _ = ctx.Deadline()
	return nil
}

type executeRow struct {
	plan []byte
	size int64
	err  error
}

func (r executeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	switch p := dest[0].(type) {
	case *[]byte:
		*p = append([]byte(nil), r.plan...)
	case *int64:
		*p = r.size
	default:
		panic("unexpected scan destination")
	}
	return nil
}

type executeConn struct {
	postgresConn
	tx                            *executeTx
	plan                          []byte
	size                          int64
	planErr, measureErr, beginErr error
	access                        pgx.TxAccessMode
	began, closed                 bool
	closeDeadline                 time.Time
}

func (c *executeConn) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	if strings.HasPrefix(sql, "EXPLAIN") {
		return executeRow{plan: c.plan, err: c.planErr}
	}
	return executeRow{size: c.size, err: c.measureErr}
}
func (c *executeConn) BeginTx(_ context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	c.began = true
	c.access = opts.AccessMode
	return c.tx, c.beginErr
}
func (c *executeConn) Close(ctx context.Context) error {
	c.closed = true
	c.closeDeadline, _ = ctx.Deadline()
	return nil
}

func executeFixture(t *testing.T) (BranchPostgres, Sandbox, *executeProvider, *executeConn) {
	t.Helper()
	provider := &executeProvider{}
	rows := &executeRows{fields: []pgconn.FieldDescription{{Name: "id", DataTypeOID: 20}}, values: [][]any{{int64(1)}}, command: "SELECT 1"}
	conn := &executeConn{tx: &executeTx{rows: rows}, plan: []byte(`[{"Plan":{"Node Type":"Result"}}]`)}
	p := BranchPostgres{Provider: provider, AdminRole: "owner", WriterPasswordKey: []byte("01234567890123456789012345678901"), connectForTest: func(ctx context.Context, dsn string) (postgresConn, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("query connection has no bounded deadline")
		}
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		if u.Query().Get("sslmode") != "verify-full" {
			t.Error("TLS verification was disabled")
		}
		return conn, nil
	}}
	s := Sandbox{State: StateActive, ProjectID: "project-1", BranchID: "br-1", SampleGrowthLimitBytes: 110}
	return p, s, provider, conn
}

func TestBranchPostgresSelectCommitsReadOnlyAndPreservesExactTypes(t *testing.T) {
	p, s, _, conn := executeFixture(t)
	var decimal pgtype.Numeric
	if err := decimal.Scan("12345678901234567890.123456789"); err != nil {
		t.Fatal(err)
	}
	conn.tx.rows.fields = []pgconn.FieldDescription{{Name: "money", DataTypeOID: 1700}, {Name: "json", DataTypeOID: 3802, Format: 1}, {Name: "bytes", DataTypeOID: 17}, {Name: "id", DataTypeOID: 20}, {Name: "nullable", DataTypeOID: 3802}}
	conn.tx.rows.values = [][]any{{decimal, map[string]any{"rounded": float64(9007199254740993)}, []byte{0, 255}, int64(9223372036854775807), nil}}
	conn.tx.rows.raw = [][][]byte{{nil, append([]byte{1}, []byte(`{"id":9007199254740993,"money":1.234567890123456789}`)...), nil, nil, nil}}
	got, err := p.Execute(context.Background(), s, "chinook", "SELECT 1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !conn.tx.committed || conn.tx.rolledBack || conn.access != pgx.ReadOnly || !conn.closed || !conn.tx.rows.closed {
		t.Fatalf("transaction lifecycle: conn=%+v tx=%+v", conn, conn.tx)
	}
	if conn.closeDeadline.IsZero() || conn.closeDeadline.After(time.Now().Add(2*time.Second)) {
		t.Fatalf("connection cleanup is unbounded: %v", conn.closeDeadline)
	}
	if got.Rows[0][0] != "12345678901234567890.123456789" || got.Rows[0][3] != "9223372036854775807" || got.Rows[0][4] != nil {
		t.Fatalf("exact values=%#v", got.Rows)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{`"id":9007199254740993`, `"money":1.234567890123456789`, `AP8=`} {
		if !strings.Contains(string(encoded), expected) {
			t.Fatalf("missing %s in %s", expected, encoded)
		}
	}
}

func TestBranchPostgresQueryFailuresRollbackAndHideConnectionSecrets(t *testing.T) {
	for _, failure := range []string{"writer lookup", "connect", "explain", "begin", "query", "values", "rows", "unsupported type", "invalid JSON", "row limit", "byte limit", "commit"} {
		t.Run(failure, func(t *testing.T) {
			p, s, provider, conn := executeFixture(t)
			private := errors.New("private-test-password")
			wantBegin := true
			switch failure {
			case "writer lookup":
				provider.resourcesErr = private
				wantBegin = false
			case "connect":
				p.connectForTest = func(context.Context, string) (postgresConn, error) { return nil, private }
				wantBegin = false
			case "explain":
				conn.planErr = private
				wantBegin = false
			case "begin":
				conn.beginErr = private
			case "query":
				conn.tx.queryErr = private
			case "values":
				conn.tx.rows.valuesErr = private
			case "rows":
				conn.tx.rows.finalErr = private
			case "unsupported type":
				conn.tx.rows.values = [][]any{{make(chan int)}}
			case "invalid JSON":
				conn.tx.rows.fields[0].DataTypeOID = 3802
				conn.tx.rows.raw = [][][]byte{{[]byte("bad JSON")}}
			case "row limit":
				p.MaxRows = 1
				conn.tx.rows.values = [][]any{{int64(1)}, {int64(2)}}
			case "byte limit":
				p.MaxBytes = 1
			case "commit":
				conn.tx.commitErr = private
			}
			_, err := p.Execute(context.Background(), s, "chinook", "SELECT 1", nil)
			if err == nil || strings.Contains(err.Error(), "private-test-password") {
				t.Fatalf("unsafe failure=%v", err)
			}
			if conn.began != wantBegin || conn.tx.committed {
				t.Fatalf("began=%v committed=%v", conn.began, conn.tx.committed)
			}
			if wantBegin && failure != "begin" && !conn.tx.rolledBack {
				t.Fatal("failed SQL transaction was not rolled back")
			}
			if conn.tx.rolledBack && (conn.tx.rollbackDeadline.IsZero() || conn.tx.rollbackDeadline.After(time.Now().Add(2*time.Second))) {
				t.Fatalf("rollback cleanup is unbounded: %v", conn.tx.rollbackDeadline)
			}
		})
	}
}

func TestBranchPostgresGrowthAdmissionAndPostwriteRollback(t *testing.T) {
	for _, phase := range []string{"before", "after", "allowed", "measurement failure", "monitor lookup failure", "monitor connect failure"} {
		t.Run(phase, func(t *testing.T) {
			p, s, provider, conn := executeFixture(t)
			conn.plan = []byte(`[{"Plan":{"Node Type":"ModifyTable","Operation":"Insert"}}]`)
			conn.tx.rows.command = "INSERT 0 1"
			before, after := &executeConn{size: 100}, &executeConn{size: 100}
			switch phase {
			case "before":
				before.size = 110
			case "after":
				after.size = 111
			case "measurement failure":
				before.measureErr = errors.New("measure failed")
			case "monitor lookup failure":
				provider.monitorErr = errors.New("private-test-password")
			}
			monitorCount := 0
			p.connectForTest = func(_ context.Context, dsn string) (postgresConn, error) {
				u, err := url.Parse(dsn)
				if err != nil {
					t.Fatal(err)
				}
				if u.User.Username() == WriterRoleName {
					return conn, nil
				}
				monitorCount++
				if phase == "monitor connect failure" {
					return nil, errors.New("private-test-password")
				}
				if monitorCount == 1 {
					return before, nil
				}
				return after, nil
			}
			_, err := p.Execute(context.Background(), s, "chinook", "INSERT INTO sample VALUES (1)", nil)
			if phase == "allowed" {
				if err != nil || !conn.tx.committed || monitorCount != 2 {
					t.Fatalf("err=%v committed=%v monitors=%d", err, conn.tx.committed, monitorCount)
				}
				return
			}
			if err == nil || conn.tx.committed || strings.Contains(err.Error(), "private-test-password") {
				t.Fatalf("err=%v committed=%v", err, conn.tx.committed)
			}
			if phase == "after" && !conn.tx.rolledBack {
				t.Fatal("post-write growth rejection did not roll back")
			}
			if phase != "after" && conn.began {
				t.Fatal("write started despite failed admission")
			}
		})
	}
}

func TestBranchPostgresDeleteRemainsAvailableAtGrowthLimit(t *testing.T) {
	p, s, _, conn := executeFixture(t)
	s.SampleGrowthLimitBytes = 1
	conn.plan = []byte(`[{"Plan":{"Node Type":"ModifyTable","Operation":"Delete"}}]`)
	conn.tx.rows.command = "DELETE 1"
	got, err := p.Execute(context.Background(), s, "chinook", "DELETE FROM sample WHERE id=1", nil)
	if err != nil || got.Command != "DELETE 1" || !conn.tx.committed || conn.access == pgx.ReadOnly {
		t.Fatalf("result=%+v err=%v", got, err)
	}
}
