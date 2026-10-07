package sandbox4ovdb

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestValidateSandboxStatementChecksRequestBounds(t *testing.T) {
	for _, sql := range []string{
		"SELECT count(*) FROM public.artist",
		"INSERT INTO public.artist (name) VALUES ($1)",
		"UPDATE public.artist SET name = $1 WHERE artist_id = $2",
		"DELETE FROM public.artist WHERE artist_id = $1",
	} {
		if err := ValidateSandboxStatement(sql); err != nil {
			t.Errorf("rejected %q: %v", sql, err)
		}
	}
	if err := ValidateSandboxStatement("  "); err == nil {
		t.Fatal("accepted empty SQL")
	}
	if err := ValidateSandboxStatement(string(make([]byte, MaxQueryBodyBytes+1))); err == nil {
		t.Fatal("accepted oversized SQL")
	}
}

func TestClassifyExplainPlanRejectsNestedAndUnsupportedMutations(t *testing.T) {
	for _, tc := range []struct {
		name, plan string
		want       sandboxStatement
		wantErr    bool
	}{
		{"read", `[{"Plan":{"Node Type":"Seq Scan"}}]`, sandboxSelect, false},
		{"insert", `[{"Plan":{"Node Type":"ModifyTable","Operation":"Insert"}}]`, sandboxInsert, false},
		{"delete", `[{"Plan":{"Node Type":"ModifyTable","Operation":"Delete"}}]`, sandboxDelete, false},
		{"nested dml", `[{"Plan":{"Node Type":"CTE Scan","Plans":[{"Node Type":"ModifyTable","Operation":"Insert"}]}}]`, "", true},
		{"merge", `[{"Plan":{"Node Type":"ModifyTable","Operation":"Merge"}}]`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := classifyExplainPlan([]byte(tc.plan))
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("got (%q,%v), want (%q, err=%v)", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestSafeJSONValuePreservesNumericJSONAndBinaryValues(t *testing.T) {
	numeric := pgtype.Numeric{Int: big.NewInt(12345), Exp: -2, Valid: true}
	decimal, err := safeJSONValue(numeric, 1700)
	if err != nil {
		t.Fatal(err)
	}
	if got := decimal; got != "123.45" {
		t.Fatalf("numeric JSON=%v, want exact decimal 123.45", got)
	}
	largeInteger, ok := new(big.Int).SetString("123456789012345678901234567890", 10)
	if !ok {
		t.Fatal("parse large test integer")
	}
	largeNumeric := pgtype.Numeric{Int: largeInteger, Exp: -10, Valid: true}
	largeDecimal, err := safeJSONValue(largeNumeric, 1700)
	if err != nil || largeDecimal != "12345678901234567890.1234567890" {
		t.Fatalf("large numeric=%v err=%v", largeDecimal, err)
	}
	object, err := safeJSONValue(map[string]any{"amount": numeric, "items": []any{int64(9223372036854775807), "ok"}}, 3802)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(encoded), `{"amount":123.45,"items":[9223372036854775807,"ok"]}`; got != want {
		t.Fatalf("JSON result=%s want %s", got, want)
	}
	wide, err := safeJSONValue(int64(9223372036854775807), 20)
	if err != nil || wide != "9223372036854775807" {
		t.Fatalf("wide integer result=%v err=%v", wide, err)
	}
	binary, err := safeJSONValue([]byte{0x00, 0xff}, 17)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err = json.Marshal(binary)
	if err != nil || string(encoded) != `{"encoding":"base64","value":"AP8="}` {
		t.Fatalf("binary result=%s err=%v", encoded, err)
	}
}

func TestDecodeExactJSONPreservesLargeNestedNumbers(t *testing.T) {
	if value, err := decodeExactJSON(nil, 3802, 1); err != nil || value != nil {
		t.Fatalf("SQL NULL JSONB decoded as %s err=%v", value, err)
	}
	if value, err := decodeExactJSON([]byte("null"), 3802, 0); err != nil || string(value) != "null" {
		t.Fatalf("JSON null decoded as %s err=%v", value, err)
	}
	for _, tc := range []struct {
		name string
		raw  []byte
		oid  uint32
		fmt  int16
	}{
		{name: "json text", raw: []byte(`{"n":9007199254740993,"fraction":0.1234567890123456789}`), oid: 114},
		{name: "jsonb binary", raw: append([]byte{1}, []byte(`{"n":9007199254740993,"fraction":0.1234567890123456789}`)...), oid: 3802, fmt: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeExactJSON(tc.raw, tc.oid, tc.fmt)
			if err != nil {
				t.Fatal(err)
			}
			if want := `{"fraction":0.1234567890123456789,"n":9007199254740993}`; string(got) != want {
				t.Fatalf("decoded JSON=%s want %s", got, want)
			}
		})
	}
}

func TestSafeJSONValueEncodesTemporalAndUUIDValues(t *testing.T) {
	instant := time.Date(2026, time.October, 7, 12, 34, 56, 123000000, time.FixedZone("example", 2*60*60))
	for _, tc := range []struct {
		oid  uint32
		want string
	}{
		{oid: 1082, want: "2026-10-07"},
		{oid: 1114, want: "2026-10-07T12:34:56.123"},
		{oid: 1184, want: "2026-10-07T10:34:56.123Z"},
	} {
		date, err := safeJSONValue(instant, tc.oid)
		if err != nil || date != tc.want {
			t.Fatalf("temporal oid=%d value=%v err=%v, want %s", tc.oid, date, err, tc.want)
		}
	}
	var uuid [16]byte
	for i := range uuid {
		uuid[i] = byte(i)
	}
	value, err := safeJSONValue(uuid, 2950)
	if err != nil || value != "00010203-0405-0607-0809-0a0b0c0d0e0f" {
		t.Fatalf("UUID=%v err=%v", value, err)
	}
}

func TestWriterPasswordIsStablePerPrivateBranchAndRole(t *testing.T) {
	postgres := BranchPostgres{WriterPasswordKey: []byte("0123456789abcdef0123456789abcdef")}
	a, err := postgres.writerPassword("project-1", "br-user-a", WriterRoleName)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := postgres.writerPassword("project-1", "br-user-a", WriterRoleName)
	if err != nil || retry != a {
		t.Fatalf("same branch password changed: got=%q err=%v", retry, err)
	}
	b, err := postgres.writerPassword("project-1", "br-user-b", WriterRoleName)
	if err != nil || b == a {
		t.Fatalf("branch passwords should be isolated: a=%q b=%q err=%v", a, b, err)
	}
	otherRole, err := postgres.writerPassword("project-1", "br-user-a", "other_role")
	if err != nil || otherRole == a {
		t.Fatalf("role passwords should be domain-separated: a=%q other=%q err=%v", a, otherRole, err)
	}
	if _, err = (BranchPostgres{}).writerPassword("project-1", "br-user-a", WriterRoleName); err == nil {
		t.Fatal("accepted missing HMAC key")
	}
}

func TestPostgresErrorsAreBoundedAndRedacted(t *testing.T) {
	secret := "sensitive-user-value"
	pgErr := &pgconn.PgError{Code: "23505", Message: secret}
	if got := safePGError(pgErr).Error(); !strings.Contains(got, "23505") || strings.Contains(got, secret) {
		t.Fatalf("PostgreSQL error was not safely redacted: %q", got)
	}
	if got := safePGError(context.DeadlineExceeded).Error(); !strings.Contains(got, "time limit") {
		t.Fatalf("deadline error=%q", got)
	}
	if got := safePGError(context.Canceled).Error(); !strings.Contains(got, "time limit") {
		t.Fatalf("cancellation error=%q", got)
	}
	if got := safePGError(errors.New(secret)).Error(); strings.Contains(got, secret) {
		t.Fatalf("generic PostgreSQL error leaked data: %q", got)
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&pgconn.PgError{Code: "42704", Message: "unrecognized configuration parameter \"statement_timeout\""}, "setting statement_timeout is unsupported"},
		{&pgconn.PgError{Code: "42704", Message: "unrecognized configuration parameter \"custom\""}, "SQLSTATE 42704"},
		{&pgconn.PgError{Code: "28P01", Message: secret}, "SQLSTATE 28P01"},
		{context.DeadlineExceeded, "timed out"},
		{&net.OpError{Op: "dial", Net: "tcp", Err: errors.New(secret)}, "during dial"},
		{errors.New(secret), "PostgreSQL network or TLS connection failed"},
	} {
		got := safePGConnectionError(tc.err).Error()
		if !strings.Contains(got, tc.want) || strings.Contains(got, secret) {
			t.Errorf("safePGConnectionError(%T)=%q want fragment %q and no secret", tc.err, got, tc.want)
		}
	}
}
