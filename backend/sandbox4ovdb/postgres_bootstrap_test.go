package sandbox4ovdb

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

type bootstrapRows struct {
	*executeRows
	scanErr error
}

func (r *bootstrapRows) Scan(dest ...any) error {
	if r.scanErr != nil {
		return r.scanErr
	}
	for i, d := range dest {
		reflect.ValueOf(d).Elem().Set(reflect.ValueOf(r.values[r.index-1][i]))
	}
	return nil
}

type bootstrapRow struct {
	values []any
	err    error
}

func (r bootstrapRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i, d := range dest {
		reflect.ValueOf(d).Elem().Set(reflect.ValueOf(r.values[i]))
	}
	return nil
}

type bootstrapConn struct {
	postgresConn
	marker                                string
	exists, membership, elevated          bool
	roles, schemas                        []string
	sizes                                 [][]any
	queries, statements                   []string
	execFailure, queryFailure, rowFailure string
	rowsScanErr, rowsFinalErr             error
	rowsFailureQuery                      string
}

func (c *bootstrapConn) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	c.statements = append(c.statements, sql)
	if c.execFailure != "" && strings.Contains(sql, c.execFailure) {
		return pgconn.CommandTag{}, errors.New("private-bootstrap-secret")
	}
	if strings.Contains(sql, inheritedRoleResetStarted) {
		c.marker = inheritedRoleResetStarted
	}
	if strings.Contains(sql, inheritedRoleResetComplete) {
		c.marker = inheritedRoleResetComplete
	}
	return pgconn.NewCommandTag("OK"), nil
}
func (c *bootstrapConn) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	if c.rowFailure != "" && strings.Contains(sql, c.rowFailure) {
		return bootstrapRow{err: errors.New("private-bootstrap-secret")}
	}
	switch {
	case strings.Contains(sql, "shobj_description"):
		return bootstrapRow{values: []any{pgtype.Text{String: c.marker, Valid: c.marker != ""}}}
	case strings.Contains(sql, "SELECT r.rolsuper"):
		return bootstrapRow{values: []any{c.elevated, false, false, false, false, c.membership}}
	case strings.Contains(sql, "FROM pg_auth_members"):
		return bootstrapRow{values: []any{c.membership}}
	case strings.Contains(sql, "SELECT EXISTS"):
		return bootstrapRow{values: []any{c.exists}}
	default:
		panic("unexpected bootstrap QueryRow")
	}
}
func (c *bootstrapConn) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	c.queries = append(c.queries, sql)
	if c.queryFailure != "" && strings.Contains(sql, c.queryFailure) {
		return nil, errors.New("private-bootstrap-secret")
	}
	var values [][]any
	switch {
	case strings.Contains(sql, "pg_database_size"):
		values = c.sizes
	case strings.Contains(sql, "pg_namespace"):
		for _, v := range c.schemas {
			values = append(values, []any{v})
		}
	case strings.Contains(sql, "pg_roles"):
		for _, v := range c.roles {
			values = append(values, []any{v})
		}
	default:
		panic("unexpected bootstrap Query")
	}
	var scanErr, finalErr error
	if c.rowsFailureQuery != "" && strings.Contains(sql, c.rowsFailureQuery) {
		scanErr, finalErr = c.rowsScanErr, c.rowsFinalErr
	}
	return &bootstrapRows{executeRows: &executeRows{values: values, finalErr: finalErr}, scanErr: scanErr}, nil
}
func (*bootstrapConn) Close(context.Context) error { return nil }

type bootstrapProvider struct {
	executeProvider
	conn       *bootstrapConn
	resetRoles []string
	resetErr   error
}

func (p *bootstrapProvider) ResetRolePassword(_ context.Context, project, branch, role string) error {
	if project != "project-1" || branch != "br-child" || p.conn.marker != inheritedRoleResetStarted {
		panic("reset escaped child identity or started marker")
	}
	p.resetRoles = append(p.resetRoles, role)
	return p.resetErr
}
func bootstrapFixture(t *testing.T) (BranchPostgres, NeonBranchResources, *bootstrapConn, *bootstrapProvider) {
	t.Helper()
	c := &bootstrapConn{schemas: []string{"sample", "quoted\"schema"}, roles: []string{"demo_reader"}}
	for _, db := range SampleDatabaseIDs {
		c.sizes = append(c.sizes, []any{db, int64(100)})
	}
	provider := &bootstrapProvider{conn: c}
	p := BranchPostgres{Provider: provider, AdminRole: "owner", WriterPasswordKey: []byte("01234567890123456789012345678901"), connectForTest: func(context.Context, string) (postgresConn, error) { return c, nil }}
	return p, NeonBranchResources{ProjectID: "project-1", BranchID: "br-child", LogicalSize: 0}, c, provider
}

func TestBranchPostgresBootstrapRotatesChildCredentialsAndGrantsOnlyDataAccess(t *testing.T) {
	p, r, c, provider := bootstrapFixture(t)
	got, err := p.PrepareWriter(context.Background(), r, WriterRoleName, SampleDatabaseIDs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Sizes) != 6 || got.BranchLogical != 0 || len(provider.resetRoles) != 1 || provider.resetRoles[0] != "demo_reader" || c.marker != inheritedRoleResetComplete {
		t.Fatalf("snapshot=%+v reset=%v marker=%q", got, provider.resetRoles, c.marker)
	}
	joined := strings.Join(c.statements, "\n")
	for _, expected := range []string{"NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOBYPASSRLS NOREPLICATION", `REVOKE ALL ON SCHEMA "quoted""schema" FROM PUBLIC`, `REVOKE EXECUTE ON ALL ROUTINES`, "GRANT SELECT, INSERT, UPDATE, DELETE"} {
		if !strings.Contains(joined, expected) {
			t.Fatalf("missing security statement %q", expected)
		}
	}
	for _, db := range SampleDatabaseIDs {
		for _, expected := range []string{`REVOKE CONNECT, TEMPORARY ON DATABASE "` + db + `" FROM PUBLIC`, `REVOKE CONNECT ON DATABASE "` + db + `" FROM "demo_reader"`} {
			if !strings.Contains(joined, expected) {
				t.Fatalf("missing isolated database ACL %q", expected)
			}
		}
	}
	if strings.Contains(joined, "GRANT ALL") || strings.Contains(joined, "GRANT CREATE") {
		t.Fatal("writer received DDL permissions")
	}
}

func TestBranchPostgresBootstrapRefusesUnsafeOrIncompletePreparation(t *testing.T) {
	for _, failure := range []string{"missing config", "admin lookup", "connect", "role lookup", "role creation", "reset marker", "uncertain marker", "reset roles query", "invalid inherited role", "reset failure", "role membership", "schema query", "no schemas", "database revoke", "schema grant", "elevated writer", "size query", "size scan", "size rows", "invalid size", "missing database"} {
		t.Run(failure, func(t *testing.T) {
			p, r, c, provider := bootstrapFixture(t)
			switch failure {
			case "missing config":
				p.WriterPasswordKey = nil
			case "admin lookup":
				provider.monitorErr = errors.New("private-bootstrap-secret")
			case "connect":
				p.connectForTest = func(context.Context, string) (postgresConn, error) {
					return nil, errors.New("private-bootstrap-secret")
				}
			case "role lookup":
				c.rowFailure = "SELECT EXISTS"
			case "role creation":
				c.execFailure = "CREATE ROLE"
			case "reset marker":
				c.execFailure = "COMMENT ON ROLE"
			case "uncertain marker":
				c.marker = inheritedRoleResetStarted
			case "reset roles query":
				c.queryFailure = "pg_roles"
			case "invalid inherited role":
				c.roles = []string{"reader;DROP"}
			case "reset failure":
				provider.resetErr = errors.New("rotation failed")
			case "role membership":
				c.membership = true
			case "schema query":
				c.queryFailure = "pg_namespace"
			case "no schemas":
				c.schemas = nil
			case "database revoke":
				c.execFailure = "REVOKE CONNECT, TEMPORARY"
			case "schema grant":
				c.execFailure = "GRANT SELECT, INSERT"
			case "elevated writer":
				c.elevated = true
			case "size query":
				c.queryFailure = "pg_database_size"
			case "size scan":
				c.rowsScanErr = errors.New("scan failure")
				c.rowsFailureQuery = "pg_database_size"
			case "size rows":
				c.rowsFinalErr = errors.New("stream failed")
				c.rowsFailureQuery = "pg_database_size"
			case "invalid size":
				c.sizes[0][1] = int64(0)
			case "missing database":
				c.sizes = c.sizes[:5]
			}
			_, err := p.PrepareWriter(context.Background(), r, WriterRoleName, SampleDatabaseIDs)
			if err == nil {
				t.Fatal("unsafe preparation became available")
			}
			if failure != "reset failure" && strings.Contains(err.Error(), "private-bootstrap-secret") {
				t.Fatalf("credential detail leaked: %v", err)
			}
		})
	}
}

func TestBranchPostgresCredentialResetReplayAndProtectedRoleException(t *testing.T) {
	p, r, c, provider := bootstrapFixture(t)
	c.marker = inheritedRoleResetComplete
	if err := p.resetInheritedLoginPasswords(context.Background(), r, WriterRoleName); err != nil || len(provider.resetRoles) != 0 {
		t.Fatalf("completed rotation replay: %v %v", err, provider.resetRoles)
	}
	c.marker = ""
	c.roles = []string{"cloud_admin"}
	provider.resetErr = ErrNeonProtectedRole
	if err := p.resetInheritedLoginPasswords(context.Background(), r, WriterRoleName); err != nil || c.marker != inheritedRoleResetComplete {
		t.Fatalf("exact provider role exception: %v", err)
	}
	c.marker = ""
	c.roles = []string{"application_reader"}
	if err := p.resetInheritedLoginPasswords(context.Background(), r, WriterRoleName); err == nil || c.marker != inheritedRoleResetStarted {
		t.Fatal("protected-role response bypassed application credential isolation")
	}
}
