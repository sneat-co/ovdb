package demo4ovdb

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestCloudflareReconcileRequiresCompleteExactLists(t *testing.T) {
	client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"success":true,"result":[],"result_info":{"total_pages":2,"total_count":2}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	p, err := NewCloudflareTunnelProvisioner(CloudflareTunnelConfig{AccountID: "account", ZoneID: "zone", APIToken: "server-secret", WorkerScript: "demo-worker", OriginSuffix: "openvaultdb.com", HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.Reconcile(context.Background(), Session{ID: "session-0000000001"}); err == nil || !strings.Contains(err.Error(), "completeness") {
		t.Fatalf("reconcile error=%v, want incomplete-list refusal", err)
	}
}

func TestCloudflareReconcileRejectsMissingPaginationTotals(t *testing.T) {
	for _, info := range []string{`null`, `{}`, `{"total_pages":0}`, `{"total_count":0}`, `{"total_pages":null,"total_count":0}`} {
		t.Run(info, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				body := `{"success":true,"result":[],"result_info":` + info + `}`
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			})}
			p, err := NewCloudflareTunnelProvisioner(CloudflareTunnelConfig{AccountID: "account", ZoneID: "zone", APIToken: "server-secret", WorkerScript: "demo-worker", OriginSuffix: "openvaultdb.com", HTTPClient: client})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = p.Reconcile(context.Background(), Session{ID: "session-0000000001"}); err == nil || !strings.Contains(err.Error(), "completeness") || calls != 1 {
				t.Fatalf("reconcile error=%v calls=%d, want immediate incomplete-list refusal", err, calls)
			}
		})
	}
}

func TestCloudflareReconcileRefusesDNSWithoutKnownTunnel(t *testing.T) {
	client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		var body string
		switch {
		case strings.Contains(r.URL.Path, "/cfd_tunnel"):
			body = `{"success":true,"result":[],"result_info":{"total_pages":1,"total_count":0}}`
		case strings.Contains(r.URL.Path, "/dns_records"):
			body = `{"success":true,"result":[{"id":"dns","name":"ovdb-demo-session-0000000001.openvaultdb.com","content":"unknown.cfargotunnel.com"}],"result_info":{"total_pages":1,"total_count":1}}`
		default:
			t.Fatalf("unexpected request %s", r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	p, err := NewCloudflareTunnelProvisioner(CloudflareTunnelConfig{AccountID: "account", ZoneID: "zone", APIToken: "server-secret", WorkerScript: "demo-worker", OriginSuffix: "openvaultdb.com", HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.Reconcile(context.Background(), Session{ID: "session-0000000001"}); err == nil || !strings.Contains(err.Error(), "without a known tunnel") {
		t.Fatalf("reconcile error=%v, want DNS ownership ambiguity", err)
	}
}

func TestCloudflareReconcileFindsOnlyExactOwnedResources(t *testing.T) {
	client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		var body string
		switch {
		case strings.Contains(r.URL.Path, "/cfd_tunnel"):
			body = `{"success":true,"result":[{"id":"tunnel-1","name":"ovdb-demo-session-0000000001"}],"result_info":{"total_pages":1,"total_count":1}}`
		case strings.Contains(r.URL.Path, "/dns_records"):
			body = `{"success":true,"result":[{"id":"dns-1","name":"ovdb-demo-session-0000000001.openvaultdb.com","content":"tunnel-1.cfargotunnel.com"}],"result_info":{"total_pages":1,"total_count":1}}`
		case strings.Contains(r.URL.Path, "/workers/routes"):
			body = `{"success":true,"result":[{"id":"route-1","pattern":"ovdb-demo-session-0000000001.openvaultdb.com/*","script":"demo-worker"}]}`
		default:
			t.Fatalf("unexpected request %s", r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	p, err := NewCloudflareTunnelProvisioner(CloudflareTunnelConfig{AccountID: "account", ZoneID: "zone", APIToken: "server-secret", WorkerScript: "demo-worker", OriginSuffix: "openvaultdb.com", HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	resources, err := p.Reconcile(context.Background(), Session{ID: "session-0000000001"})
	if err != nil || resources != (Resources{TunnelID: "tunnel-1", DNSID: "dns-1", RouteID: "route-1"}) {
		t.Fatalf("resources=%+v err=%v", resources, err)
	}
}

func TestCloudflareReconcileAllowsProvenEmptyTunnelAndDNSLists(t *testing.T) {
	client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"success":true,"result":[],"result_info":{"total_pages":0,"total_count":0}}`
		if strings.Contains(r.URL.Path, "/workers/routes") {
			body = `{"success":true,"result":[]}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	p, err := NewCloudflareTunnelProvisioner(CloudflareTunnelConfig{AccountID: "account", ZoneID: "zone", APIToken: "server-secret", WorkerScript: "demo-worker", OriginSuffix: "openvaultdb.com", HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	resources, err := p.Reconcile(context.Background(), Session{ID: "session-0000000001"})
	if err != nil || resources != (Resources{}) {
		t.Fatalf("resources=%+v err=%v", resources, err)
	}
}

func TestCloudflareProvisionCompensationMarksUnknownResources(t *testing.T) {
	client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, `{"success":true,"result":{"id":"route-1"}}`
		if r.Method == http.MethodDelete {
			status, body = http.StatusInternalServerError, `{"success":false}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	p, err := NewCloudflareTunnelProvisioner(CloudflareTunnelConfig{AccountID: "account", ZoneID: "zone", APIToken: "server-secret", WorkerScript: "demo-worker", OriginSuffix: "openvaultdb.com", HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = p.Provision(context.Background(), Session{ID: "session-0000000001", LocalPort: 6832}, "origin", func(Resources) error { return errors.New("persistence unavailable") })
	if !errors.Is(err, ErrUncertainCloudflareResources) {
		t.Fatalf("provision error=%v", err)
	}
}
