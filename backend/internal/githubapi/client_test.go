package githubapi

import (
	"net/http"
	"testing"
)

func TestNewClient(t *testing.T) {
	for base, want := range map[string]string{
		DefaultBaseURL:          "https://api.github.com/",
		"http://127.0.0.1:8080": "http://127.0.0.1:8080/",
	} {
		client, err := NewClient(http.DefaultClient, "token", base)
		if err != nil {
			t.Fatal(err)
		}
		if got := client.BaseURL(); got != want {
			t.Errorf("%s: base URL = %q", base, got)
		}
	}
	if _, err := NewClient(http.DefaultClient, "token", "http://["); err == nil {
		t.Error("an invalid base URL was accepted")
	}
}
