package sandbox4ovdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// TestLiveNeonWritableSandbox is an opt-in integration proof for the real
// Neon role, SQL gateway, result codecs, and disposable child-branch cleanup.
// It requires a project-scoped provider key and creates only a random child
// branch; cleanup runs even when a later assertion fails.
func TestLiveNeonWritableSandbox(t *testing.T) {
	if os.Getenv("OVDB_SANDBOX_LIVE_TEST") != "true" {
		t.Skip("set OVDB_SANDBOX_LIVE_TEST=true to run the disposable Neon integration proof")
	}
	apiKey := os.Getenv("OVDB_SANDBOX_NEON_API_KEY")
	projectID := os.Getenv("OVDB_SANDBOX_NEON_PROJECT_ID")
	sourceBranchID := os.Getenv("OVDB_SANDBOX_NEON_SOURCE_BRANCH_ID")
	adminRole := os.Getenv("OVDB_SANDBOX_NEON_ADMIN_ROLE")
	passwordKey := os.Getenv("OVDB_SANDBOX_NEON_WRITER_PASSWORD_KEY")
	sourceReaderURLs := make(map[string]string, len(SampleDatabaseIDs))
	for _, database := range SampleDatabaseIDs {
		key := "OVDB_SANDBOX_LIVE_SOURCE_" + strings.ToUpper(database) + "_URL"
		sourceReaderURLs[database] = os.Getenv(key)
	}
	if apiKey == "" || projectID == "" || sourceBranchID == "" || adminRole == "" || len(passwordKey) < 32 {
		t.Fatal("live Neon integration test requires complete server-only sandbox configuration")
	}
	for _, database := range SampleDatabaseIDs {
		if sourceReaderURLs[database] == "" {
			t.Fatalf("live Neon integration test requires source reader URL for %s", database)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	provider, err := NewNeonClient(NeonConfig{APIKey: apiKey})
	if err != nil {
		t.Fatal("configure Neon provider client")
	}
	id, err := (randomIDGenerator{}).NewID()
	if err != nil {
		t.Fatal("create disposable branch identity")
	}
	branchName := "demodb-live-" + id
	resources, err := provider.CreateChildBranch(ctx, projectID, sourceBranchID, branchName, DefaultMinComputeUnits, DefaultMaxComputeUnits)
	if err != nil {
		// The request may have succeeded even if its response was lost. Reconcile
		// only by the unique, durable random name before attempting cleanup.
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanupCancel()
		branch, found, findErr := provider.FindBranchByName(cleanupCtx, projectID, branchName)
		if findErr == nil && found {
			if deleteErr := provider.DeleteBranch(cleanupCtx, projectID, branch.ID); deleteErr != nil {
				t.Errorf("cleanup reconciled temporary Neon branch failed")
			}
		}
		t.Fatal("create disposable Neon child branch")
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cleanupCancel()
		if deleteErr := provider.DeleteBranch(cleanupCtx, projectID, resources.BranchID); deleteErr != nil {
			t.Errorf("cleanup temporary Neon branch failed")
			return
		}
		cleanupDeadline := time.Now().Add(2 * time.Minute)
		for time.Now().Before(cleanupDeadline) {
			_, found, findErr := provider.FindBranchByName(cleanupCtx, projectID, branchName)
			if findErr == nil && !found {
				t.Log("temporary Neon child branch deletion confirmed")
				return
			}
			time.Sleep(time.Second)
		}
		t.Errorf("temporary Neon child branch deletion was not confirmed")
	}()
	deadline := time.Now().Add(5 * time.Minute)
	for {
		branch, getErr := provider.GetBranch(ctx, projectID, resources.BranchID)
		if getErr == nil && branch.State == "ready" {
			if branch.Name != branchName {
				t.Fatal("Neon returned an unexpected temporary branch name")
			}
			resources.LogicalSize = branch.LogicalSize
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatal("Neon temporary child branch did not become ready")
		}
		select {
		case <-ctx.Done():
			t.Fatal("waiting for Neon temporary branch readiness timed out")
		case <-time.After(time.Second):
		}
	}
	postgres := BranchPostgres{Provider: provider, AdminRole: adminRole, WriterPasswordKey: []byte(passwordKey)}
	snapshot, err := postgres.PrepareWriter(ctx, resources, WriterRoleName, SampleDatabaseIDs)
	if err != nil {
		t.Fatalf("prepare restricted writer on temporary branch: %v", err)
	}
	for _, database := range SampleDatabaseIDs {
		if err = assertInheritedCredentialRejected(ctx, sourceReaderURLs[database], resources.EndpointHost, database); err != nil {
			t.Fatalf("inherited source reader credential remains usable on child database %q: %v", database, err)
		}
		if err = assertSourceReaderStillWorks(ctx, sourceReaderURLs[database]); err != nil {
			t.Fatalf("source reader credential changed for %q: %v", database, err)
		}
	}
	if len(snapshot.Sizes) != len(SampleDatabaseIDs) {
		t.Fatalf("prepared %d sample databases, want %d", len(snapshot.Sizes), len(SampleDatabaseIDs))
	}
	sandbox := Sandbox{ProjectID: projectID, BranchID: resources.BranchID, BranchName: branchName, State: StateActive, SampleDatabaseBytes: sumSizes(snapshot.Sizes), SampleGrowthLimitBytes: mustGrowthLimit(sumSizes(snapshot.Sizes))}
	for _, database := range SampleDatabaseIDs {
		schema, table := firstUserTable(t, ctx, postgres, resources, database, adminRole)
		query := "SELECT COUNT(*)::bigint FROM " + pgx.Identifier{schema, table}.Sanitize()
		if _, err = postgres.Execute(ctx, sandbox, database, query, nil); err != nil {
			t.Fatalf("restricted writer cannot read a real table in %q: %v", database, err)
		}
	}
	adminInfo, err := postgres.connection(ctx, projectID, resources.BranchID, SampleDatabaseIDs[0], adminRole)
	if err != nil {
		t.Fatal("load private admin connection for role proof")
	}
	adminConn, err := postgres.connect(ctx, adminInfo, QueryTimeout)
	if err != nil {
		t.Fatal("connect to private branch for role proof")
	}
	var canLogin, superuser, createRole, createDB, inherit, bypassRLS, replication, member bool
	err = adminConn.QueryRow(ctx, `SELECT rolcanlogin, rolsuper, rolcreaterole, rolcreatedb, rolinherit, rolbypassrls, rolreplication, EXISTS (SELECT 1 FROM pg_auth_members WHERE member=pg_roles.oid) FROM pg_roles WHERE rolname=$1`, WriterRoleName).Scan(&canLogin, &superuser, &createRole, &createDB, &inherit, &bypassRLS, &replication, &member)
	var canExecuteCustomRoutine bool
	if err == nil {
		err = adminConn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname !~ '^pg_' AND n.nspname <> 'information_schema' AND has_function_privilege($1,p.oid,'EXECUTE'))`, WriterRoleName).Scan(&canExecuteCustomRoutine)
	}
	var unexpectedConnectRole string
	if err == nil {
		// Neon service principals are not user credentials: neon_service had its
		// child-branch password rotated above and discarded; cloud_admin is
		// provider-protected. All other copied login roles must lack CONNECT.
		err = adminConn.QueryRow(ctx, `SELECT rolname FROM pg_roles WHERE rolcanlogin AND rolname <> $1 AND rolname <> $2 AND rolname NOT IN ('cloud_admin','neon_service') AND has_database_privilege(rolname,$3,'CONNECT') ORDER BY rolname LIMIT 1`, adminRole, WriterRoleName, SampleDatabaseIDs[0]).Scan(&unexpectedConnectRole)
		if errors.Is(err, pgx.ErrNoRows) {
			err = nil
		}
	}
	var unexpectedSuperuser string
	if err == nil {
		err = adminConn.QueryRow(ctx, `SELECT rolname FROM pg_roles WHERE rolsuper AND rolname <> $1 AND rolname <> $2 AND rolname NOT IN ('cloud_admin','neon_service') ORDER BY rolname LIMIT 1`, adminRole, WriterRoleName).Scan(&unexpectedSuperuser)
		if errors.Is(err, pgx.ErrNoRows) {
			err = nil
		}
	}
	_ = adminConn.Close(context.Background())
	if err != nil || !canLogin || superuser || createRole || createDB || inherit || bypassRLS || replication || member || canExecuteCustomRoutine {
		t.Fatalf("writer role proof failed: login=%t superuser=%t createrole=%t createdb=%t inherit=%t bypassrls=%t replication=%t member=%t customRoutine=%t", canLogin, superuser, createRole, createDB, inherit, bypassRLS, replication, member, canExecuteCustomRoutine)
	}
	if unexpectedConnectRole != "" {
		t.Fatalf("unexpected inherited login role can connect to private database: %q", unexpectedConnectRole)
	}
	if unexpectedSuperuser != "" {
		t.Fatalf("unexpected inherited superuser role on private branch: %q", unexpectedSuperuser)
	}
	writerInfo, err := postgres.connection(ctx, projectID, resources.BranchID, "chinook", WriterRoleName)
	if err != nil {
		t.Fatal("load private restricted writer connection")
	}
	writerConn, err := postgres.connect(ctx, writerInfo, QueryTimeout)
	if err != nil {
		t.Fatal("connect directly as private restricted writer")
	}
	_, ddlErr := writerConn.Exec(ctx, `CREATE TABLE chinook."demodb_live_forbidden" (id integer)`)
	_ = writerConn.Close(context.Background())
	var ddlPGErr *pgconn.PgError
	if !errors.As(ddlErr, &ddlPGErr) || ddlPGErr.Code != "42501" {
		t.Fatalf("direct writer DDL error=%v; want permission denied SQLSTATE 42501", safePGError(ddlErr))
	}
	for _, database := range SampleDatabaseIDs {
		if _, err = postgres.Execute(ctx, sandbox, database, "SELECT 1", nil); err != nil {
			t.Fatalf("restricted writer cannot query sample database %q", database)
		}
	}
	typed, err := postgres.Execute(ctx, sandbox, "chinook", "SELECT $1::numeric AS amount, $2::numeric AS precise, $3::jsonb AS payload, decode('00ff', 'hex') AS raw, 9223372036854775807::bigint AS wide, '00010203-0405-0607-0809-0a0b0c0d0e0f'::uuid AS uuid", []any{"123.45", "12345678901234567890.1234567890", `{"ok":true,"n":9007199254740993,"fraction":0.1234567890123456789}`})
	if err != nil {
		t.Fatalf("query typed PostgreSQL result values: %v", err)
	}
	encoded, err := json.Marshal(typed.Rows)
	if err != nil {
		t.Fatal("encode typed PostgreSQL values")
	}
	if got, want := string(encoded), `[["123.45","12345678901234567890.1234567890",{"fraction":0.1234567890123456789,"n":9007199254740993,"ok":true},{"encoding":"base64","value":"AP8="},"9223372036854775807","00010203-0405-0607-0809-0a0b0c0d0e0f"]]`; got != want {
		t.Fatalf("typed query result=%s want %s", got, want)
	}
	dateProven := false
	for _, database := range SampleDatabaseIDs {
		schema, table, column, typeOID, found := firstTemporalColumn(t, ctx, postgres, resources, database, adminRole)
		if !found {
			continue
		}
		dateResult, queryErr := postgres.Execute(ctx, sandbox, database, "SELECT "+pgx.Identifier{column}.Sanitize()+" FROM "+pgx.Identifier{schema, table}.Sanitize()+" LIMIT 1", nil)
		if queryErr != nil || len(dateResult.Rows) != 1 || len(dateResult.Rows[0]) != 1 {
			t.Fatalf("restricted writer cannot read actual temporal column %s.%s.%s: err=%v", database, schema, table, queryErr)
		}
		if dateResult.Columns[0].TypeOID != typeOID {
			t.Fatalf("temporal column OID changed through gateway: got %d want %d", dateResult.Columns[0].TypeOID, typeOID)
		}
		dateText, ok := dateResult.Rows[0][0].(string)
		if !ok {
			t.Fatalf("temporal column returned %T, want string preserving PostgreSQL temporal value", dateResult.Rows[0][0])
		}
		switch typeOID {
		case 1082:
			if _, parseErr := time.Parse("2006-01-02", dateText); parseErr != nil {
				t.Fatalf("PostgreSQL DATE lost its date-only representation: %q", dateText)
			}
		case 1114:
			if _, parseErr := time.Parse("2006-01-02T15:04:05.999999999", dateText); parseErr != nil || strings.HasSuffix(dateText, "Z") {
				t.Fatalf("PostgreSQL TIMESTAMP representation changed timezone meaning: %q", dateText)
			}
		case 1184:
			if _, parseErr := time.Parse(time.RFC3339Nano, dateText); parseErr != nil {
				t.Fatalf("PostgreSQL TIMESTAMPTZ is not RFC3339: %q", dateText)
			}
		}
		dateProven = true
		break
	}
	if !dateProven {
		// The shipped SQLite-derived fixtures can encode date-looking values as
		// text. Exercise the exact date codec on a real fixture value while
		// preserving that source type for ordinary reads.
		dateResult, queryErr := postgres.Execute(ctx, sandbox, "chinook", `SELECT "InvoiceDate"::date FROM chinook."Invoice" LIMIT 1`, nil)
		if queryErr != nil || len(dateResult.Rows) != 1 || dateResult.Columns[0].TypeOID != 1082 {
			t.Fatalf("date codec query over fixture data failed: err=%v columns=%v", queryErr, dateResult.Columns)
		}
		dateText, ok := dateResult.Rows[0][0].(string)
		if !ok {
			t.Fatalf("date cast returned %T, want date-only string", dateResult.Rows[0][0])
		}
		if _, parseErr := time.Parse("2006-01-02", dateText); parseErr != nil {
			t.Fatalf("PostgreSQL DATE lost its date-only representation: %q", dateText)
		}
	}
	marker := "demodb-sandbox-live-" + id
	if err = assertSourceMarkerAbsent(ctx, sourceReaderURLs["chinook"], marker); err != nil {
		t.Fatalf("source is clean before sandbox write: %v", err)
	}
	if _, err = postgres.Execute(ctx, sandbox, "chinook", `INSERT INTO chinook."Artist"("ArtistId","Name") SELECT COALESCE(MAX("ArtistId"),0)+1,$1 FROM chinook."Artist"`, []any{marker}); err != nil {
		t.Fatalf("restricted writer DML insert: %v", err)
	}
	inserted, err := postgres.Execute(ctx, sandbox, "chinook", `SELECT count(*)::bigint FROM chinook."Artist" WHERE "Name"=$1`, []any{marker})
	if err != nil || len(inserted.Rows) != 1 || fmt.Sprint(inserted.Rows[0][0]) != "1" {
		t.Fatalf("restricted writer insert verification rows=%v err=%v", inserted.Rows, err)
	}
	if _, err = postgres.Execute(ctx, sandbox, "chinook", `DELETE FROM chinook."Artist" WHERE "Name"=$1`, []any{marker}); err != nil {
		t.Fatalf("restricted writer DML delete: %v", err)
	}
	if err = assertSourceMarkerAbsent(ctx, sourceReaderURLs["chinook"], marker); err != nil {
		t.Fatalf("source remains unchanged after sandbox write: %v", err)
	}
	for _, statement := range []string{
		"CREATE TABLE public.sandbox_forbidden (id integer)",
		`COPY chinook."Artist" TO STDOUT`,
		"SET statement_timeout = 0",
		"SELECT 1; SELECT 2",
		"WITH inserted AS (INSERT INTO public.artist (name) VALUES ('forbidden') RETURNING artist_id) SELECT * FROM inserted",
	} {
		if _, err = postgres.Execute(ctx, sandbox, "chinook", statement, nil); !errors.Is(err, ErrUnsupportedSandboxSQL) {
			t.Fatalf("unsafe statement %q returned %v, want ErrUnsupportedSandboxSQL", statement, err)
		}
	}
	t.Log("temporary branch verified: six database logins, restricted role, DML, blocked unsafe SQL, typed values")
}

func assertInheritedCredentialRejected(ctx context.Context, sourceURL, childHost, database string) error {
	source, err := url.Parse(sourceURL)
	if err != nil || source.User == nil {
		return errors.New("source reader connection is malformed")
	}
	password, hasPassword := source.User.Password()
	if !hasPassword || password == "" {
		return errors.New("source reader credential is unavailable")
	}
	role := source.User.Username()
	if !validRoleName(role) {
		return errors.New("source reader role is invalid")
	}
	conn, err := pgx.Connect(ctx, postgresDSN(childHost, database, role, password, QueryTimeout))
	if err == nil {
		_ = conn.Close(context.Background())
		return errors.New("source reader credential authenticated against private child")
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "28P01" {
		return errors.New("child rejected reader credential for an unexpected reason")
	}
	return nil
}

func assertSourceReaderStillWorks(ctx context.Context, sourceURL string) error {
	conn, err := pgx.Connect(ctx, sourceURL)
	if err != nil {
		return errors.New("source reader could not connect")
	}
	defer func() { _ = conn.Close(context.Background()) }()
	var one int
	if err = conn.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
		return errors.New("source reader query failed")
	}
	return nil
}

func sumSizes(sizes map[string]int64) int64 {
	var total int64
	for _, size := range sizes {
		total += size
	}
	return total
}

func mustGrowthLimit(size int64) int64 {
	limit, err := growthLimit(size, DefaultGrowthPercent)
	if err != nil {
		panic(err)
	}
	return limit
}

func firstUserTable(t *testing.T, ctx context.Context, postgres BranchPostgres, resources NeonBranchResources, database, adminRole string) (string, string) {
	t.Helper()
	admin, err := postgres.connection(ctx, resources.ProjectID, resources.BranchID, database, adminRole)
	if err != nil {
		t.Fatalf("load private admin connection for %q: %v", database, err)
	}
	conn, err := postgres.connect(ctx, admin, QueryTimeout)
	if err != nil {
		t.Fatalf("connect to cloned database %q: %v", database, safePGConnectionError(err))
	}
	defer func() { _ = conn.Close(context.Background()) }()
	var schema, table string
	err = conn.QueryRow(ctx, `SELECT n.nspname,c.relname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE c.relkind IN ('r','p') AND n.nspname !~ '^pg_' AND n.nspname <> 'information_schema' AND c.relname NOT IN ('_import_manifest','import_manifest') ORDER BY n.nspname,c.relname LIMIT 1`).Scan(&schema, &table)
	if err != nil {
		t.Fatalf("find sample table in %q: %v", database, safePGError(err))
	}
	return schema, table
}

func firstTemporalColumn(t *testing.T, ctx context.Context, postgres BranchPostgres, resources NeonBranchResources, database, adminRole string) (schema, table, column string, typeOID uint32, found bool) {
	t.Helper()
	admin, err := postgres.connection(ctx, resources.ProjectID, resources.BranchID, database, adminRole)
	if err != nil {
		t.Fatalf("load private admin connection for temporal metadata in %q", database)
	}
	conn, err := postgres.connect(ctx, admin, QueryTimeout)
	if err != nil {
		t.Fatalf("connect to private database for temporal metadata in %q", database)
	}
	defer func() { _ = safePGConnectionClose(conn) }()
	err = conn.QueryRow(ctx, `SELECT n.nspname,c.relname,a.attname,a.atttypid::oid FROM pg_attribute a JOIN pg_class c ON c.oid=a.attrelid JOIN pg_namespace n ON n.oid=c.relnamespace WHERE c.relkind='r' AND n.nspname !~ '^pg_' AND n.nspname <> 'information_schema' AND a.attnum>0 AND NOT a.attisdropped AND a.atttypid IN (1082,1114,1184) ORDER BY n.nspname,c.relname,a.attnum LIMIT 1`).Scan(&schema, &table, &column, &typeOID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", 0, false
	}
	if err != nil {
		t.Fatalf("inspect temporal columns in %q", database)
	}
	return schema, table, column, typeOID, true
}

func assertSourceMarkerAbsent(ctx context.Context, sourceURL, marker string) error {
	conn, err := pgx.Connect(ctx, sourceURL)
	if err != nil {
		return safePGConnectionError(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	var count int
	if err = conn.QueryRow(ctx, `SELECT count(*) FROM chinook."Artist" WHERE "Name"=$1`, marker).Scan(&count); err != nil {
		return safePGError(err)
	}
	if count != 0 {
		return errors.New("sandbox marker appeared in the public source database")
	}
	return nil
}
