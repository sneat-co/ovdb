package sandbox4ovdb

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	WriterRoleName    = "demodb_writer"
	QueryTimeout      = 10 * time.Second
	MaxQueryRows      = 1000
	MaxQueryBodyBytes = 1 << 20
)

var ErrUnsupportedSandboxSQL = errors.New("sandbox SQL supports one SELECT, INSERT, UPDATE, or DELETE statement")

type QueryResponse struct {
	Columns []QueryColumn `json:"columns"`
	Rows    [][]any       `json:"rows"`
	Command string        `json:"command"`
}

type QueryColumn struct {
	Name    string `json:"name"`
	TypeOID uint32 `json:"typeOid"`
}

type sandboxStatement string

const (
	sandboxSelect sandboxStatement = "SELECT"
	sandboxInsert sandboxStatement = "INSERT"
	sandboxUpdate sandboxStatement = "UPDATE"
	sandboxDelete sandboxStatement = "DELETE"
)

// classifyExplainPlan accepts only PostgreSQL plans for SELECT/INSERT/UPDATE/
// DELETE. The server parses the actual PostgreSQL syntax with EXPLAIN (which
// does not execute DML); pgx extended protocol rejects multiple statements.
// Every nested plan is inspected to reject data-modifying CTEs under SELECT.
func classifyExplainPlan(raw []byte) (sandboxStatement, error) {
	var explain []map[string]any
	if err := json.Unmarshal(raw, &explain); err != nil || len(explain) != 1 {
		return "", ErrUnsupportedSandboxSQL
	}
	root, ok := explain[0]["Plan"].(map[string]any)
	if !ok {
		return "", ErrUnsupportedSandboxSQL
	}
	var rootOperation sandboxStatement
	nestedOperation := false
	var walk func(map[string]any, int)
	walk = func(node map[string]any, depth int) {
		if operation, ok := node["Operation"].(string); ok {
			parsedOperation := sandboxStatement(strings.ToUpper(operation))
			switch strings.ToUpper(operation) {
			case "INSERT":
				parsedOperation = sandboxInsert
			case "UPDATE":
				parsedOperation = sandboxUpdate
			case "DELETE":
				parsedOperation = sandboxDelete
			}
			if depth == 0 {
				rootOperation = parsedOperation
			} else {
				nestedOperation = true
			}
		}
		if children, ok := node["Plans"].([]any); ok {
			for _, child := range children {
				if childMap, ok := child.(map[string]any); ok {
					walk(childMap, depth+1)
				}
			}
		}
	}
	walk(root, 0)
	if rootOperation == "" && nestedOperation {
		return "", ErrUnsupportedSandboxSQL
	}
	if rootOperation == "" {
		return sandboxSelect, nil
	}
	if nestedOperation || rootOperation != sandboxInsert && rootOperation != sandboxUpdate && rootOperation != sandboxDelete {
		return "", ErrUnsupportedSandboxSQL
	}
	return rootOperation, nil
}

func ValidateSandboxStatement(sql string) error {
	if strings.TrimSpace(sql) == "" || len(sql) > MaxQueryBodyBytes {
		return errors.New("invalid or unavailable sandbox query")
	}
	return nil // PostgreSQL EXPLAIN performs the authoritative syntax and statement check.
}

// BranchPostgres prepares a newly cloned branch and executes its routed SQL.
// AdminRole is a server-only Neon owner role, never sent to the client.
type BranchPostgresProvider interface {
	BranchConnectionProvider
	BranchResources(context.Context, string, string) (NeonBranchResources, error)
}

type postgresConn interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
	Close(context.Context) error
}

type postgresConnectFunc func(context.Context, string) (postgresConn, error)

type BranchPostgres struct {
	Provider          BranchPostgresProvider
	AdminRole         string
	WriterPasswordKey []byte
	Timeout           time.Duration
	MaxRows           int
	MaxBytes          int
	connectForTest    postgresConnectFunc
}

func (p BranchPostgres) PrepareWriter(ctx context.Context, resources NeonBranchResources, writerRole string, databases []string) (databaseSizeSnapshot, error) {
	if p.Provider == nil || p.AdminRole == "" || len(p.WriterPasswordKey) < 32 || writerRole != WriterRoleName || len(databases) != len(SampleDatabaseIDs) || !validNeonID(resources.ProjectID) || !validNeonID(resources.BranchID) {
		return databaseSizeSnapshot{}, errors.New("branch PostgreSQL bootstrap configuration is incomplete")
	}
	if err := p.ensureWriterRole(ctx, resources.ProjectID, resources.BranchID, writerRole); err != nil {
		return databaseSizeSnapshot{}, err
	}
	if err := p.resetInheritedLoginPasswords(ctx, resources, writerRole); err != nil {
		return databaseSizeSnapshot{}, err
	}
	if err := p.hardenWriterRole(ctx, resources.ProjectID, resources.BranchID, databases[0], writerRole); err != nil {
		return databaseSizeSnapshot{}, err
	}
	for _, db := range databases {
		if !containsSampleDatabase(db) {
			return databaseSizeSnapshot{}, errors.New("unexpected sample database in bootstrap request")
		}
		owner, err := p.connection(ctx, resources.ProjectID, resources.BranchID, db, p.AdminRole)
		if err != nil {
			return databaseSizeSnapshot{}, err
		}
		if err = p.restrictDatabase(ctx, owner, db, writerRole); err != nil {
			return databaseSizeSnapshot{}, err
		}
	}
	owner, err := p.connection(ctx, resources.ProjectID, resources.BranchID, databases[0], p.AdminRole)
	if err != nil {
		return databaseSizeSnapshot{}, err
	}
	conn, err := p.connect(ctx, owner, QueryTimeout)
	if err != nil {
		return databaseSizeSnapshot{}, err
	}
	defer func() { _ = safePGConnectionClose(conn) }()
	rows, err := conn.Query(ctx, `SELECT datname, pg_database_size(datname) FROM pg_database WHERE datname = ANY($1::text[])`, databases)
	if err != nil {
		return databaseSizeSnapshot{}, safePGError(err)
	}
	sizes := make(map[string]int64, len(databases))
	for rows.Next() {
		var name string
		var size int64
		if err = rows.Scan(&name, &size); err != nil {
			rows.Close()
			return databaseSizeSnapshot{}, safePGError(err)
		}
		if !containsSampleDatabase(name) || size <= 0 {
			rows.Close()
			return databaseSizeSnapshot{}, errors.New("invalid sample database size measurement")
		}
		sizes[name] = size
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return databaseSizeSnapshot{}, safePGError(err)
	}
	rows.Close()
	if len(sizes) != len(databases) {
		return databaseSizeSnapshot{}, errors.New("neon branch is missing one or more expected sample databases")
	}
	return databaseSizeSnapshot{Sizes: sizes, BranchLogical: resources.LogicalSize}, nil
}

const (
	inheritedRoleResetStarted  = "demodb-sandbox-role-reset-v1:started"
	inheritedRoleResetComplete = "demodb-sandbox-role-reset-v1:complete"
)

func (p BranchPostgres) resetInheritedLoginPasswords(ctx context.Context, resources NeonBranchResources, writer string) error {
	resetter, ok := p.Provider.(interface {
		ResetRolePassword(context.Context, string, string, string) error
	})
	if !ok {
		return errors.New("neon provider cannot isolate inherited sample credentials")
	}
	admin, err := p.connection(ctx, resources.ProjectID, resources.BranchID, SampleDatabaseIDs[0], p.AdminRole)
	if err != nil {
		return errors.New("load private branch administrator connection")
	}
	conn, err := p.connect(ctx, admin, QueryTimeout)
	if err != nil {
		return fmt.Errorf("connect to private branch administrator: %w", safePGConnectionError(err))
	}
	var marker pgtype.Text
	if err = conn.QueryRow(ctx, `SELECT shobj_description(oid,'pg_authid') FROM pg_roles WHERE rolname=$1`, writer).Scan(&marker); err != nil {
		_ = safePGConnectionClose(conn)
		return safePGError(err)
	}
	if marker.Valid && marker.String == inheritedRoleResetComplete {
		return safePGConnectionClose(conn)
	}
	if marker.Valid && marker.String != "" {
		_ = safePGConnectionClose(conn)
		return errors.New("inherited sample credential reset outcome is uncertain; branch remains unavailable")
	}
	quotedWriter := pgx.Identifier{writer}.Sanitize()
	if _, err = conn.Exec(ctx, "COMMENT ON ROLE "+quotedWriter+" IS '"+inheritedRoleResetStarted+"'"); err != nil {
		_ = safePGConnectionClose(conn)
		return fmt.Errorf("mark inherited credential reset state: %w", safePGError(err))
	}
	rows, err := conn.Query(ctx, `SELECT rolname FROM pg_roles WHERE rolcanlogin AND rolname <> $1 AND rolname <> $2 ORDER BY rolname`, p.AdminRole, writer)
	if err != nil {
		_ = safePGConnectionClose(conn)
		return safePGError(err)
	}
	var inherited []string
	for rows.Next() {
		var role string
		if err = rows.Scan(&role); err != nil {
			rows.Close()
			_ = safePGConnectionClose(conn)
			return safePGError(err)
		}
		if !validRoleName(role) || role == p.AdminRole || role == writer {
			rows.Close()
			_ = safePGConnectionClose(conn)
			return errors.New("invalid inherited PostgreSQL login role")
		}
		inherited = append(inherited, role)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		_ = safePGConnectionClose(conn)
		return safePGError(err)
	}
	rows.Close()
	if err = safePGConnectionClose(conn); err != nil {
		return safePGError(err)
	}
	for _, role := range inherited {
		if err = resetter.ResetRolePassword(ctx, resources.ProjectID, resources.BranchID, role); err != nil {
			// Neon reserves cloud_admin as a protected management principal. It
			// is provider-controlled and no password is issued to sandbox users.
			if role == "cloud_admin" && errors.Is(err, ErrNeonProtectedRole) {
				continue
			}
			return fmt.Errorf("inherited sample credential rotation did not complete for role %q; branch remains unavailable: %w", role, err)
		}
	}
	admin, err = p.connection(ctx, resources.ProjectID, resources.BranchID, SampleDatabaseIDs[0], p.AdminRole)
	if err != nil {
		return errors.New("reload private branch administrator connection")
	}
	conn, err = p.connect(ctx, admin, QueryTimeout)
	if err != nil {
		return fmt.Errorf("reconnect to private branch administrator: %w", safePGConnectionError(err))
	}
	if _, err = conn.Exec(ctx, "COMMENT ON ROLE "+quotedWriter+" IS '"+inheritedRoleResetComplete+"'"); err != nil {
		_ = safePGConnectionClose(conn)
		return fmt.Errorf("complete inherited credential reset: %w", safePGError(err))
	}
	return safePGConnectionClose(conn)
}

func safePGConnectionClose(conn postgresConn) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Close(ctx); err != nil {
		return safePGError(err)
	}
	return nil
}

func safePGRollback(tx pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = tx.Rollback(ctx)
}

func (p BranchPostgres) ensureWriterRole(ctx context.Context, projectID, branchID, role string) error {
	admin, err := p.connection(ctx, projectID, branchID, SampleDatabaseIDs[0], p.AdminRole)
	if err != nil {
		return errors.New("load private branch administrator connection")
	}
	conn, err := p.connect(ctx, admin, QueryTimeout)
	if err != nil {
		return fmt.Errorf("connect to private branch administrator: %w", safePGConnectionError(err))
	}
	var exists bool
	err = conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname=$1)`, role).Scan(&exists)
	if err != nil {
		_ = safePGConnectionClose(conn)
		return safePGError(err)
	}
	quotedRole := pgx.Identifier{role}.Sanitize()
	if !exists {
		_, err = conn.Exec(ctx, "CREATE ROLE "+quotedRole+" LOGIN NOINHERIT NOSUPERUSER NOCREATEROLE NOCREATEDB NOBYPASSRLS NOREPLICATION")
	}
	password, passwordErr := p.writerPassword(projectID, branchID, role)
	if err == nil && passwordErr == nil {
		// The password is a server-only HMAC of the private branch identity.
		// Its base64url encoding is restricted to SQL-literal-safe characters.
		_, err = conn.Exec(ctx, "ALTER ROLE "+quotedRole+" PASSWORD '"+password+"'")
	}
	if closeErr := safePGConnectionClose(conn); err == nil && closeErr != nil {
		err = closeErr
	}
	if passwordErr != nil {
		return passwordErr
	}
	if err != nil {
		return fmt.Errorf("create restricted branch writer role: %w", safePGError(err))
	}
	return nil
}

func (p BranchPostgres) writerPassword(projectID, branchID, role string) (string, error) {
	if len(p.WriterPasswordKey) < 32 || !validNeonID(projectID) || !validNeonID(branchID) || !validRoleName(role) {
		return "", errors.New("restricted writer password configuration is unavailable")
	}
	mac := hmac.New(sha256.New, p.WriterPasswordKey)
	_, _ = mac.Write([]byte("demodb-writer-v1\x00" + projectID + "\x00" + branchID + "\x00" + role))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func (p BranchPostgres) hardenWriterRole(ctx context.Context, projectID, branchID, database, role string) error {
	admin, err := p.connection(ctx, projectID, branchID, database, p.AdminRole)
	if err != nil {
		return errors.New("load private branch administrator connection")
	}
	conn, err := p.connect(ctx, admin, QueryTimeout)
	if err != nil {
		return fmt.Errorf("connect to private branch administrator: %w", safePGConnectionError(err))
	}
	defer func() { _ = safePGConnectionClose(conn) }()
	// The role is created with SQL instead of Neon's role API because that API
	// grants neon_superuser membership to every created role. CREATE ROLE sets
	// the full restrictive attribute set; only verify it here because Neon can
	// prohibit ALTER ROLE even for the owner that created this user role.
	var inherited bool
	if err = conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_auth_members m JOIN pg_roles r ON r.oid=m.roleid JOIN pg_roles u ON u.oid=m.member WHERE u.rolname=$1)`, role).Scan(&inherited); err != nil {
		return safePGError(err)
	}
	if inherited {
		return errors.New("neon writer role still inherits another PostgreSQL role")
	}
	return nil
}

func (p BranchPostgres) restrictDatabase(ctx context.Context, owner NeonConnection, database, writer string) error {
	conn, err := p.connect(ctx, owner, QueryTimeout)
	if err != nil {
		return err
	}
	defer func() { _ = safePGConnectionClose(conn) }()
	quotedDB, quotedWriter := pgx.Identifier{database}.Sanitize(), pgx.Identifier{writer}.Sanitize()
	statements := []string{"REVOKE CONNECT, TEMPORARY ON DATABASE " + quotedDB + " FROM PUBLIC", "GRANT CONNECT ON DATABASE " + quotedDB + " TO " + quotedWriter}
	for _, q := range statements {
		if _, err = conn.Exec(ctx, q); err != nil {
			return fmt.Errorf("restrict cloned PostgreSQL database: %w", safePGError(err))
		}
	}
	schemaRows, err := conn.Query(ctx, `SELECT nspname FROM pg_namespace WHERE nspname !~ '^pg_' AND nspname <> 'information_schema'`)
	if err != nil {
		return safePGError(err)
	}
	var schemas []string
	for schemaRows.Next() {
		var schema string
		if err = schemaRows.Scan(&schema); err != nil {
			schemaRows.Close()
			return safePGError(err)
		}
		schemas = append(schemas, schema)
	}
	if err = schemaRows.Err(); err != nil {
		schemaRows.Close()
		return safePGError(err)
	}
	schemaRows.Close()
	if len(schemas) == 0 {
		return errors.New("cloned PostgreSQL database has no usable schemas")
	}
	for _, schema := range schemas {
		quotedSchema := pgx.Identifier{schema}.Sanitize()
		for _, q := range []string{
			"REVOKE ALL ON SCHEMA " + quotedSchema + " FROM PUBLIC",
			"REVOKE CREATE ON SCHEMA " + quotedSchema + " FROM PUBLIC",
			"GRANT USAGE ON SCHEMA " + quotedSchema + " TO " + quotedWriter,
			"GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA " + quotedSchema + " TO " + quotedWriter,
			"GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA " + quotedSchema + " TO " + quotedWriter,
			"REVOKE EXECUTE ON ALL ROUTINES IN SCHEMA " + quotedSchema + " FROM PUBLIC",
		} {
			if _, err = conn.Exec(ctx, q); err != nil {
				return fmt.Errorf("restrict cloned PostgreSQL schema: %w", safePGError(err))
			}
		}
	}
	// The original public sample login roles are copied by Neon branch cloning.
	// Their passwords are reset through the branch-scoped Neon API before any
	// database is opened to the private writer. Remove their database access too.
	rows, err := conn.Query(ctx, `SELECT rolname FROM pg_roles WHERE rolcanlogin AND rolname <> $1 AND rolname <> $2`, p.AdminRole, writer)
	if err != nil {
		return safePGError(err)
	}
	var readers []string
	for rows.Next() {
		var roleName string
		if err = rows.Scan(&roleName); err != nil {
			rows.Close()
			return safePGError(err)
		}
		if !validRoleName(roleName) || roleName == p.AdminRole || roleName == writer {
			rows.Close()
			return errors.New("invalid inherited PostgreSQL login role")
		}
		readers = append(readers, roleName)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return safePGError(err)
	}
	rows.Close()
	for _, reader := range readers {
		quoted := pgx.Identifier{reader}.Sanitize()
		if _, err = conn.Exec(ctx, "REVOKE CONNECT ON DATABASE "+quotedDB+" FROM "+quoted); err != nil {
			return fmt.Errorf("revoke inherited login role: %w", safePGError(err))
		}
	}
	// Verify the generated login cannot receive administrative attributes.
	var superuser, createRole, createDB, bypassRLS, replication, hasMembership bool
	if err = conn.QueryRow(ctx, `SELECT r.rolsuper, r.rolcreaterole, r.rolcreatedb, r.rolbypassrls, r.rolreplication,
EXISTS (SELECT 1 FROM pg_auth_members WHERE member=r.oid) FROM pg_roles r WHERE r.rolname=$1`, writer).Scan(&superuser, &createRole, &createDB, &bypassRLS, &replication, &hasMembership); err != nil {
		return safePGError(err)
	}
	if superuser || createRole || createDB || bypassRLS || replication || hasMembership {
		return errors.New("neon writer role is not safely restricted")
	}
	return nil
}

func (p BranchPostgres) Execute(ctx context.Context, sandbox Sandbox, database, query string, args []any) (QueryResponse, error) {
	if p.Provider == nil || !containsSampleDatabase(database) || sandbox.State != StateActive || sandbox.ProjectID == "" || sandbox.BranchID == "" || len(args) > 100 {
		return QueryResponse{}, errors.New("invalid or unavailable sandbox query")
	}
	if err := ValidateSandboxStatement(query); err != nil {
		return QueryResponse{}, err
	}
	timeout, maxRows, maxBytes := p.limits()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	user, err := p.connection(ctx, sandbox.ProjectID, sandbox.BranchID, database, WriterRoleName)
	if err != nil {
		return QueryResponse{}, errors.New("load private branch writer connection")
	}
	conn, err := p.connect(ctx, user, timeout)
	if err != nil {
		return QueryResponse{}, errors.New("connect to private branch")
	}
	defer func() { _ = safePGConnectionClose(conn) }()
	statement, err := p.explain(ctx, conn, query, args)
	if err != nil {
		return QueryResponse{}, err
	}
	if statement == sandboxInsert || statement == sandboxUpdate {
		admin, e := p.connection(ctx, sandbox.ProjectID, sandbox.BranchID, database, p.AdminRole)
		if e != nil {
			return QueryResponse{}, errors.New("load private branch monitor connection")
		}
		monitor, e := p.connect(ctx, admin, timeout)
		if e != nil {
			return QueryResponse{}, errors.New("connect to private branch monitor")
		}
		current, measureErr := measureSampleBytes(ctx, monitor)
		_ = safePGConnectionClose(monitor)
		if measureErr != nil {
			return QueryResponse{}, measureErr
		}
		if current >= sandbox.SampleGrowthLimitBytes {
			return QueryResponse{}, errors.New("sandbox sample databases reached their best-effort growth threshold; only reducing writes are allowed")
		}
	}
	txOptions := pgx.TxOptions{}
	if statement == sandboxSelect {
		txOptions.AccessMode = pgx.ReadOnly
	}
	tx, err := conn.BeginTx(ctx, txOptions)
	if err != nil {
		return QueryResponse{}, safePGError(err)
	}
	committed := false
	defer func() {
		if !committed {
			safePGRollback(tx)
		}
	}()
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return QueryResponse{}, safePGError(err)
	}
	defer rows.Close()
	response := QueryResponse{Rows: make([][]any, 0)}
	columnOIDs := make([]uint32, 0)
	columnFormats := make([]int16, 0)
	for _, field := range rows.FieldDescriptions() {
		response.Columns = append(response.Columns, QueryColumn{Name: string(field.Name), TypeOID: field.DataTypeOID})
		columnOIDs = append(columnOIDs, field.DataTypeOID)
		columnFormats = append(columnFormats, field.Format)
	}
	for rows.Next() {
		if len(response.Rows) >= maxRows {
			return QueryResponse{}, errors.New("sandbox query result exceeds row limit; transaction rolled back")
		}
		values, e := rows.Values()
		if e != nil {
			return QueryResponse{}, safePGError(e)
		}
		rawValues := rows.RawValues()
		for i, v := range values {
			if columnOIDs[i] == 114 || columnOIDs[i] == 3802 {
				if rawValues[i] == nil {
					values[i] = nil
					continue
				}
				values[i], e = decodeExactJSON(rawValues[i], columnOIDs[i], columnFormats[i])
				if e != nil {
					return QueryResponse{}, errors.New("sandbox query returned invalid JSON data")
				}
				continue
			}
			values[i], e = safeJSONValue(v, columnOIDs[i])
			if e != nil {
				return QueryResponse{}, errors.New("sandbox query returned unsupported data")
			}
		}
		response.Rows = append(response.Rows, values)
		encoded, e := json.Marshal(response)
		if e != nil || len(encoded) > maxBytes {
			return QueryResponse{}, errors.New("sandbox query result exceeds byte limit; transaction rolled back")
		}
	}
	if err = rows.Err(); err != nil {
		return QueryResponse{}, safePGError(err)
	}
	response.Command = rows.CommandTag().String()
	if commandMayGrow(response.Command) {
		admin, e := p.connection(ctx, sandbox.ProjectID, sandbox.BranchID, database, p.AdminRole)
		if e != nil {
			return QueryResponse{}, errors.New("load private branch monitor connection")
		}
		monitor, e := p.connect(ctx, admin, timeout)
		if e != nil {
			return QueryResponse{}, errors.New("connect to private branch monitor")
		}
		defer func() { _ = safePGConnectionClose(monitor) }()
		current, e := measureSampleBytes(ctx, monitor)
		if e != nil {
			return QueryResponse{}, e
		}
		if current > sandbox.SampleGrowthLimitBytes {
			return QueryResponse{}, errors.New("sandbox sample databases reached their best-effort growth threshold; only reducing writes are allowed")
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return QueryResponse{}, safePGError(err)
	}
	committed = true
	return response, nil
}

func decodeExactJSON(raw []byte, typeOID uint32, format int16) (json.RawMessage, error) {
	if typeOID != 114 && typeOID != 3802 {
		return nil, errors.New("unsupported PostgreSQL JSON type")
	}
	if raw == nil {
		return nil, nil // SQL NULL, distinct from the JSON literal null.
	}
	// JSONB's binary wire representation starts with a format version byte.
	if typeOID == 3802 && format == 1 {
		if len(raw) == 0 || raw[0] != 1 {
			return nil, errors.New("invalid PostgreSQL JSONB binary value")
		}
		raw = raw[1:]
	}
	if !json.Valid(raw) {
		return nil, errors.New("invalid PostgreSQL JSON value")
	}
	// Decode with UseNumber to validate nested values without converting large
	// integers through float64. Re-marshal to return a safe, exact JSON value.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func measureSampleBytes(ctx context.Context, conn postgresConn) (int64, error) {
	var current int64
	if err := conn.QueryRow(ctx, `SELECT COALESCE(sum(pg_database_size(datname)),0) FROM pg_database WHERE datname = ANY($1::text[])`, SampleDatabaseIDs).Scan(&current); err != nil {
		return 0, safePGError(err)
	}
	return current, nil
}

func (p BranchPostgres) explain(ctx context.Context, conn postgresConn, sql string, args []any) (sandboxStatement, error) {
	// EXPLAIN parses and plans without running the submitted statement. Keep
	// sample-schema routine EXECUTE revoked from PUBLIC (and never grant it to
	// the writer): PostgreSQL can constant-fold callable IMMUTABLE routines
	// during planning, while volatile DML/SET/COPY operations are never run by
	// EXPLAIN. The actual statement remains bounded by the connection context.
	var plan []byte
	if err := conn.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+sql, args...).Scan(&plan); err != nil {
		return "", ErrUnsupportedSandboxSQL
	}
	return classifyExplainPlan(plan)
}

func (p BranchPostgres) connection(ctx context.Context, project, branch, database, role string) (NeonConnection, error) {
	if role == WriterRoleName {
		resources, err := p.Provider.BranchResources(ctx, project, branch)
		if err != nil || resources.BranchID != branch || resources.ProjectID != project || resources.EndpointHost == "" {
			return NeonConnection{}, errors.New("branch writer endpoint is unavailable")
		}
		password, err := p.writerPassword(project, branch, role)
		if err != nil {
			return NeonConnection{}, err
		}
		return NeonConnection{ProjectID: project, BranchID: branch, Endpoint: resources.EndpointHost, Database: database, Role: role, Password: password}, nil
	}
	info, err := p.Provider.ConnectionInfo(ctx, project, branch, database, role)
	if err != nil {
		return NeonConnection{}, err
	}
	if info.Password == "" {
		info.Password, err = p.Provider.RevealRolePassword(ctx, project, branch, role)
	}
	if err != nil || info.Endpoint == "" || info.Password == "" {
		return NeonConnection{}, errors.New("branch connection credentials unavailable")
	}
	return info, nil
}
func (p BranchPostgres) connect(ctx context.Context, info NeonConnection, timeout time.Duration) (postgresConn, error) {
	dsn := postgresDSN(info.Endpoint, info.Database, info.Role, info.Password, timeout)
	if p.connectForTest != nil {
		return p.connectForTest(ctx, dsn)
	}
	return pgx.Connect(ctx, dsn)
}
func (p BranchPostgres) limits() (time.Duration, int, int) {
	t, r, b := p.Timeout, p.MaxRows, p.MaxBytes
	if t <= 0 || t > QueryTimeout {
		t = QueryTimeout
	}
	if r <= 0 || r > MaxQueryRows {
		r = MaxQueryRows
	}
	if b <= 0 || b > MaxQueryBodyBytes {
		b = MaxQueryBodyBytes
	}
	return t, r, b
}
func commandMayGrow(command string) bool {
	return strings.HasPrefix(command, "INSERT ") || strings.HasPrefix(command, "UPDATE ")
}
func safeJSONValue(value any, typeOID uint32) (any, error) {
	switch v := value.(type) {
	case nil, string, bool:
		return v, nil
	case []byte:
		if typeOID == 114 || typeOID == 3802 {
			if !json.Valid(v) {
				return nil, errors.New("invalid PostgreSQL JSON result")
			}
			return json.RawMessage(v), nil
		}
		return map[string]string{"encoding": "base64", "value": base64.StdEncoding.EncodeToString(v)}, nil
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return fmt.Sprint(v), nil
	case json.RawMessage:
		if !json.Valid(v) {
			return nil, errors.New("invalid json result")
		}
		return json.RawMessage(v), nil
	case pgtype.Numeric:
		if !v.Valid {
			return nil, nil
		}
		encoded, err := v.Value()
		if err != nil {
			return nil, errors.New("invalid PostgreSQL numeric result")
		}
		text, ok := encoded.(string)
		if !ok {
			return nil, errors.New("invalid PostgreSQL numeric representation")
		}
		return text, nil
	case time.Time:
		switch typeOID {
		case 1082: // date
			return v.Format("2006-01-02"), nil
		case 1114: // timestamp without time zone
			return v.Format("2006-01-02T15:04:05.999999999"), nil
		default: // timestamp with time zone
			return v.UTC().Format(time.RFC3339Nano), nil
		}
	case json.Marshaler:
		encoded, err := v.MarshalJSON()
		if err != nil || !json.Valid(encoded) {
			return nil, errors.New("invalid PostgreSQL JSON value")
		}
		return json.RawMessage(encoded), nil
	default:
		rv := reflect.ValueOf(v)
		if typeOID == 2950 && rv.IsValid() && rv.Kind() == reflect.Array && rv.Len() == 16 && rv.Type().Elem().Kind() == reflect.Uint8 {
			id := make([]byte, 16)
			for i := range id {
				id[i] = byte(rv.Index(i).Uint())
			}
			hexID := hex.EncodeToString(id)
			return hexID[0:8] + "-" + hexID[8:12] + "-" + hexID[12:16] + "-" + hexID[16:20] + "-" + hexID[20:32], nil
		}
		if rv.IsValid() && rv.Kind() == reflect.Map {
			encoded, err := json.Marshal(v)
			if err != nil || !json.Valid(encoded) {
				return nil, errors.New("invalid PostgreSQL JSON object")
			}
			return json.RawMessage(encoded), nil
		}
		if rv.IsValid() && (rv.Kind() == reflect.Array || rv.Kind() == reflect.Slice) {
			out := make([]any, rv.Len())
			for i := 0; i < rv.Len(); i++ {
				item, err := safeJSONValue(rv.Index(i).Interface(), 0)
				if err != nil {
					return nil, err
				}
				out[i] = item
			}
			return out, nil
		}
		return nil, errors.New("unsupported PostgreSQL result type")
	}
}

func postgresDSN(host, database, role, password string, timeout time.Duration) string {
	u := url.URL{Scheme: "postgres", Host: host, Path: "/" + database, User: url.UserPassword(role, password)}
	connectTimeout := int((timeout + time.Second - 1) / time.Second)
	if connectTimeout < 1 || connectTimeout > 10 {
		connectTimeout = 10
	}
	q := url.Values{"sslmode": []string{"verify-full"}, "connect_timeout": []string{fmt.Sprint(connectTimeout)}}
	u.RawQuery = q.Encode()
	return u.String()
}

func safePGError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		// Error message and detail may contain fragments of user data or SQL;
		// return stable PostgreSQL codes only.
		return fmt.Errorf("PostgreSQL request failed (SQLSTATE %s)", pgErr.Code)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return errors.New("sandbox query exceeded its time limit")
	}
	return errors.New("PostgreSQL request failed")
}

func safePGConnectionError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if pgErr.Code == "42704" {
			for _, parameter := range []string{"statement_timeout", "lock_timeout", "idle_in_transaction_session_timeout"} {
				if strings.Contains(pgErr.Message, parameter) {
					return fmt.Errorf("PostgreSQL connection setting %s is unsupported", parameter)
				}
			}
		}
		return fmt.Errorf("PostgreSQL connection failed (SQLSTATE %s)", pgErr.Code)
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return fmt.Errorf("PostgreSQL network connection failed during %s", opErr.Op)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return errors.New("PostgreSQL connection timed out")
	}
	return errors.New("PostgreSQL network or TLS connection failed")
}
