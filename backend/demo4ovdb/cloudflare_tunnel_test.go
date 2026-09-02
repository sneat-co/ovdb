package demo4ovdb

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCloudflareProvisionerUsesFixedAPIAndPersistsEachResource(t *testing.T) {
	var requests []string
	client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "api.cloudflare.com" {
			t.Fatalf("unexpected Cloudflare endpoint: %s", r.URL)
		}
		requests = append(requests, r.Method+" "+r.URL.Path)
		body := `{"success":true,"result":{}}`
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "workers/routes"):
			body = `{"success":true,"result":{"id":"route"}}`
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cfd_tunnel"):
			body = `{"success":true,"result":{"id":"tunnel"}}`
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "dns_records"):
			body = `{"success":true,"result":{"id":"dns"}}`
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/token"):
			body = `{"success":true,"result":"connector-token"}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	provisioner, err := NewCloudflareTunnelProvisioner(CloudflareTunnelConfig{AccountID: "account", ZoneID: "zone", APIToken: "server-secret", WorkerScript: "demo-worker", OriginSuffix: "openvaultdb.com", HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	var snapshots []Resources
	proxy, token, err := provisioner.Provision(context.Background(), Session{ID: "session-0000000001", LocalPort: 6832, ExpiresAt: time.Now().Add(time.Hour)}, "caller-origin-token", func(resources Resources) error { snapshots = append(snapshots, resources); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if proxy != "https://ovdb-demo-session-0000000001.openvaultdb.com/" || token != "connector-token" || len(snapshots) != 3 || snapshots[0].RouteID != "route" || snapshots[1].TunnelID != "tunnel" || snapshots[2].DNSID != "dns" {
		t.Fatalf("proxy=%q token=%q snapshots=%+v", proxy, token, snapshots)
	}
	if !strings.Contains(strings.Join(requests, "\n"), "PUT /client/v4/accounts/account/cfd_tunnel/tunnel/configurations") {
		t.Fatalf("tunnel configuration request missing: %v", requests)
	}
}

func TestCloudflareCleanupDisconnectsBeforeTunnelDeletion(t *testing.T) {
	var requests []string
	client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"success":true}`)), Header: make(http.Header)}, nil
	})}
	p, err := NewCloudflareTunnelProvisioner(CloudflareTunnelConfig{AccountID: "account", ZoneID: "zone", APIToken: "server-secret", WorkerScript: "demo-worker", OriginSuffix: "openvaultdb.com", HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Delete(context.Background(), Session{Resources: Resources{RouteID: "route", DNSID: "dns", TunnelID: "tunnel"}}); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(requests, "\n")
	connections := strings.Index(joined, "/cfd_tunnel/tunnel/connections")
	tunnel := strings.LastIndex(joined, "/cfd_tunnel/tunnel")
	if connections < 0 || tunnel <= connections {
		t.Fatalf("connections must be removed before tunnel: %v", requests)
	}
}

func TestCloudflareCleanupRetainsGuardWhenTunnelDeletionFails(t *testing.T) {
	var requests []string
	client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		status := http.StatusOK
		if r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/cfd_tunnel/tunnel") {
			status = http.StatusInternalServerError
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"success":true}`)), Header: make(http.Header)}, nil
	})}
	p, err := NewCloudflareTunnelProvisioner(CloudflareTunnelConfig{AccountID: "account", ZoneID: "zone", APIToken: "server-secret", WorkerScript: "demo-worker", OriginSuffix: "openvaultdb.com", HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Delete(context.Background(), Session{Resources: Resources{RouteID: "route", DNSID: "dns", TunnelID: "tunnel"}}); err == nil {
		t.Fatal("expected tunnel deletion failure")
	}
	for _, request := range requests {
		if strings.Contains(request, "workers/routes/route") {
			t.Fatalf("guard removed after tunnel failure: %v", requests)
		}
	}
}

func TestCloudflareCleanupTreatsDelete404AsAlreadyGone(t *testing.T) {
	var requests []string
	client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(`{"success":false}`)), Header: make(http.Header)}, nil
	})}
	p, err := NewCloudflareTunnelProvisioner(CloudflareTunnelConfig{AccountID: "account", ZoneID: "zone", APIToken: "server-secret", WorkerScript: "demo-worker", OriginSuffix: "openvaultdb.com", HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Delete(context.Background(), Session{Resources: Resources{RouteID: "route", DNSID: "dns", TunnelID: "tunnel"}}); err != nil {
		t.Fatalf("404 cleanup=%v", err)
	}
	if !strings.Contains(strings.Join(requests, "\n"), "workers/routes/route") {
		t.Fatalf("guard was not reconciled: %v", requests)
	}
}

func TestCloudflareProvisionCompensatesKnownRouteWhenTunnelCreationFails(t *testing.T) {
	var deletes []string
	client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, `{"success":true,"result":{"id":"route"}}`
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cfd_tunnel") {
			status, body = http.StatusInternalServerError, `{"success":false}`
		}
		if r.Method == http.MethodDelete {
			deletes = append(deletes, r.URL.Path)
			body = `{"success":true}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	p, err := NewCloudflareTunnelProvisioner(CloudflareTunnelConfig{AccountID: "account", ZoneID: "zone", APIToken: "server-secret", WorkerScript: "demo-worker", OriginSuffix: "openvaultdb.com", HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = p.Provision(context.Background(), Session{ID: "session-0000000001", LocalPort: 6832}, "origin", func(Resources) error { return nil }); err == nil {
		t.Fatal("expected tunnel creation failure")
	}
	if len(deletes) != 1 || !strings.Contains(deletes[0], "workers/routes/route") {
		t.Fatalf("known route was not compensated: %v", deletes)
	}
}

func TestCloudflareTokenUsesPersistedTunnelOnly(t *testing.T) {
	client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"success":true,"result":"fresh-token"}`)), Header: make(http.Header)}, nil
	})}
	p, err := NewCloudflareTunnelProvisioner(CloudflareTunnelConfig{AccountID: "account", ZoneID: "zone", APIToken: "server-secret", WorkerScript: "demo-worker", OriginSuffix: "openvaultdb.com", HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.Token(context.Background(), Session{}); err == nil {
		t.Fatal("missing durable tunnel ID was accepted")
	}
	if token, err := p.Token(context.Background(), Session{Resources: Resources{TunnelID: "tunnel"}}); err != nil || token != "fresh-token" {
		t.Fatalf("token=%q err=%v", token, err)
	}
}
