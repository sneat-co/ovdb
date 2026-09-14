package demo4ovdb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHTTPControlUsesDedicatedSecretAndExactWorkerContract(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method != http.MethodPut && r.Method != http.MethodDelete) || r.URL.Path != "/internal/demo/sessions/0123456789abcdef" || r.Header.Get(controlSecretHeader) != "control-secret" {
			t.Fatalf("request=%s %s secret=%q", r.Method, r.URL, r.Header.Get(controlSecretHeader))
		}
		if r.Method == http.MethodPut && !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			t.Fatalf("content type=%q", r.Header.Get("Content-Type"))
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	control, err := NewHTTPControl(server.URL, "control-secret", "openvaultdb.com", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if err = control.Delete(context.Background(), "0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	err = control.Put(context.Background(), "0123456789abcdef", EdgeSession{OwnerUserID: "user_1", SpaceID: "space_1", DatabaseID: "demo-sneat-space", ExpiresAt: time.Now().UTC().Add(time.Minute), OriginURL: "https://ovdb-demo-0123456789abcdef.openvaultdb.com/", OriginToken: "origin-secret"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = NewHTTPControl("http://worker.example", "secret", "openvaultdb.com", nil); err == nil {
		t.Fatal("expected non-HTTPS worker rejection")
	}
	if err = control.Put(context.Background(), "0123456789abcdef", EdgeSession{OwnerUserID: "user_1", SpaceID: "space_1", DatabaseID: "demo-sneat-space", ExpiresAt: time.Now().UTC().Add(time.Minute), OriginURL: "https://evil.example", OriginToken: "origin-secret"}); err == nil {
		t.Fatal("expected origin suffix rejection")
	}
}
