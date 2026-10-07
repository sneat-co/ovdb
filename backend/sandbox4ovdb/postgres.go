package sandbox4ovdb

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
type BranchPostgres struct {
	Provider  BranchConnectionProvider
	AdminRole string
	Timeout   time.Duration
	MaxRows   int
	MaxBytes  int
}

func (p BranchPostgres) PrepareWriter(ctx context.Context, resources NeonBranchResources, writerRole string, databases []string) (databaseSizeSnapshot, error) {
	if p.Provider == nil || p.AdminRole == "" || writerRole != WriterRoleName || len(databases) != len(SampleDatabaseIDs) {
		return databaseSizeSnapshot{}, errors.New("branch PostgreSQL bootstrap configuration is incomplete")
	}
	if err := p.ensureWriterRole(ctx, resources.ProjectID, resources.BranchID, writerRole); err != nil {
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
	defer conn.Close(context.Background())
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
		return databaseSizeSnapshot{}, errors.New("Neon branch is missing one or more expected sample databases")
	}
	return databaseSizeSnapshot{Sizes: sizes, BranchLogical: resources.LogicalSize}, nil
}

func (p BranchPostgres) ensureWriterRole(ctx context.Context, projectID, branchID, role string) error {
	// Neon returns conflict when an uncertain prior request already created the
	// fixed branch-local role. In that case password reveal is the reconciliation.
	err := pProviderCreateRole(ctx, p.Provider, projectID, branchID, role)
	if err == nil {
		return nil
	}
	if _, revealErr := p.Provider.RevealRolePassword(ctx, projectID, branchID, role); revealErr == nil {
		return nil
	}
	return errors.New("create private branch writer role")
}

type branchRoleCreator interface {
	CreateWriterRole(context.Context, string, string, string) error
}

func pProviderCreateRole(ctx context.Context, provider BranchConnectionProvider, projectID, branchID, role string) error {
	creator, ok := provider.(branchRoleCreator)
	if !ok {
		return errors.New("branch role creation is not supported")
	}
	return creator.CreateWriterRole(ctx, projectID, branchID, role)
}

func (p BranchPostgres) restrictDatabase(ctx context.Context, owner NeonConnection, database, writer string) error {
	conn, err := p.connect(ctx, owner, QueryTimeout)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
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
	// Disable those logins on this child only, then block their database access.
	rows, err := conn.Query(ctx, `SELECT rolname FROM pg_roles WHERE rolname LIKE '%\_reader' ESCAPE '\' AND rolcanlogin`)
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
		if !validRoleName(roleName) {
			rows.Close()
			return errors.New("invalid inherited PostgreSQL reader role")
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
		if _, err = conn.Exec(ctx, "ALTER ROLE "+quoted+" NOLOGIN"); err != nil {
			return fmt.Errorf("disable inherited reader role: %w", safePGError(err))
		}
		if _, err = conn.Exec(ctx, "REVOKE CONNECT ON DATABASE "+quotedDB+" FROM "+quoted); err != nil {
			return fmt.Errorf("revoke inherited reader role: %w", safePGError(err))
		}
	}
	// Verify the generated login cannot receive administrative attributes.
	var superuser, createRole, createDB, bypassRLS, replication, hasMembership bool
	if err = conn.QueryRow(ctx, `SELECT r.rolsuper, r.rolcreaterole, r.rolcreatedb, r.rolbypassrls, r.rolreplication,
EXISTS (SELECT 1 FROM pg_auth_members WHERE member=r.oid) FROM pg_roles r WHERE r.rolname=$1`, writer).Scan(&superuser, &createRole, &createDB, &bypassRLS, &replication, &hasMembership); err != nil {
		return safePGError(err)
	}
	if superuser || createRole || createDB || bypassRLS || replication || hasMembership {
		return errors.New("Neon writer role is not safely restricted")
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
	defer conn.Close(context.Background())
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
		_ = monitor.Close(context.Background())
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
			_ = tx.Rollback(context.Background())
		}
	}()
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return QueryResponse{}, safePGError(err)
	}
	defer rows.Close()
	response := QueryResponse{Rows: make([][]any, 0)}
	columnOIDs := make([]uint32, 0)
	for _, field := range rows.FieldDescriptions() {
		response.Columns = append(response.Columns, QueryColumn{Name: string(field.Name), TypeOID: field.DataTypeOID})
		columnOIDs = append(columnOIDs, field.DataTypeOID)
	}
	for rows.Next() {
		if len(response.Rows) >= maxRows {
			return QueryResponse{}, errors.New("sandbox query result exceeds row limit; transaction rolled back")
		}
		values, e := rows.Values()
		if e != nil {
			return QueryResponse{}, safePGError(e)
		}
		for i, v := range values {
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
		defer monitor.Close(context.Background())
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

func measureSampleBytes(ctx context.Context, conn *pgx.Conn) (int64, error) {
	var current int64
	if err := conn.QueryRow(ctx, `SELECT COALESCE(sum(pg_database_size(datname)),0) FROM pg_database WHERE datname = ANY($1::text[])`, SampleDatabaseIDs).Scan(&current); err != nil {
		return 0, safePGError(err)
	}
	return current, nil
}

func (p BranchPostgres) explain(ctx context.Context, conn *pgx.Conn, sql string, args []any) (sandboxStatement, error) {
	var plan []byte
	if err := conn.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+sql, args...).Scan(&plan); err != nil {
		return "", ErrUnsupportedSandboxSQL
	}
	return classifyExplainPlan(plan)
}

func (p BranchPostgres) connection(ctx context.Context, project, branch, database, role string) (NeonConnection, error) {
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
func (p BranchPostgres) connect(ctx context.Context, info NeonConnection, timeout time.Duration) (*pgx.Conn, error) {
	return pgx.Connect(ctx, postgresDSN(info.Endpoint, info.Database, info.Role, info.Password, timeout))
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
	default:
		rv := reflect.ValueOf(v)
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
		return fmt.Sprint(v), nil
	}
}

func postgresDSN(host, database, role, password string, timeout time.Duration) string {
	u := url.URL{Scheme: "postgres", Host: host, Path: "/" + database, User: url.UserPassword(role, password)}
	q := url.Values{"sslmode": []string{"require"}, "connect_timeout": []string{"10"}, "options": []string{"-c statement_timeout=" + timeout.String() + " -c lock_timeout=3s -c idle_in_transaction_session_timeout=10s -c transaction_timeout=10s"}}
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
