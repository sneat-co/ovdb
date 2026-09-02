package demo4ovdb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// CloudflareTunnelConfig comes only from trusted server configuration. Its API
// token is never sent to the CLI, Worker, browser, or Firestore.
type CloudflareTunnelConfig struct {
	AccountID, ZoneID, APIToken, WorkerScript, OriginSuffix string
	HTTPClient                                              *http.Client
}

type CloudflareTunnelProvisioner struct {
	config CloudflareTunnelConfig
	client *http.Client
}

var errCloudflareResourceNotFound = errors.New("cloudflare resource not found")
var ErrUncertainCloudflareResources = errors.New("cloudflare resources may exist without durable identifiers")

func NewCloudflareTunnelProvisioner(c CloudflareTunnelConfig) (*CloudflareTunnelProvisioner, error) {
	if c.AccountID == "" || c.ZoneID == "" || c.APIToken == "" || c.WorkerScript == "" || c.OriginSuffix != "openvaultdb.com" {
		return nil, errors.New("complete trusted Cloudflare demo configuration is required")
	}
	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	copy := *client
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &CloudflareTunnelProvisioner{config: c, client: &copy}, nil
}

func (p *CloudflareTunnelProvisioner) Provision(ctx context.Context, session Session, originToken string, persist func(Resources) error) (string, string, error) {
	if !safeSessionID(session.ID) || session.LocalPort < 1 || session.LocalPort > 65535 || strings.TrimSpace(originToken) == "" || persist == nil {
		return "", "", errors.New("valid demo session, loopback port, origin token, and persistence callback are required")
	}
	host := "ovdb-demo-" + session.ID + "." + p.config.OriginSuffix
	resources := session.Resources
	persisted := func() error { return persist(resources) }
	// Install the edge guard before DNS makes the hostname reachable.
	var err error
	resources.RouteID, err = p.create(ctx, "/zones/"+p.config.ZoneID+"/workers/routes", map[string]any{"pattern": host + "/*", "script": p.config.WorkerScript})
	if err != nil {
		return "", "", err
	}
	if err = persisted(); err != nil {
		return "", "", p.cleanupAfterProvisionFailure(ctx, resources, err)
	}
	resources.TunnelID, err = p.create(ctx, "/accounts/"+p.config.AccountID+"/cfd_tunnel", map[string]any{"name": "ovdb-demo-" + session.ID, "config_src": "cloudflare"})
	if err != nil {
		return "", "", p.cleanupAfterProvisionFailure(ctx, resources, err)
	}
	if err = persisted(); err != nil {
		return "", "", p.cleanupAfterProvisionFailure(ctx, resources, err)
	}
	if _, err = p.put(ctx, "/accounts/"+p.config.AccountID+"/cfd_tunnel/"+resources.TunnelID+"/configurations", map[string]any{"config": map[string]any{"ingress": []map[string]any{{"hostname": host, "service": fmt.Sprintf("http://127.0.0.1:%d", session.LocalPort), "originRequest": map[string]any{}}, {"service": "http_status:404"}}}}); err != nil {
		return "", "", p.cleanupAfterProvisionFailure(ctx, resources, err)
	}
	resources.DNSID, err = p.create(ctx, "/zones/"+p.config.ZoneID+"/dns_records", map[string]any{"type": "CNAME", "proxied": true, "name": host, "content": resources.TunnelID + ".cfargotunnel.com"})
	if err != nil {
		return "", "", p.cleanupAfterProvisionFailure(ctx, resources, err)
	}
	if err = persisted(); err != nil {
		return "", "", p.cleanupAfterProvisionFailure(ctx, resources, err)
	}
	token, err := p.token(ctx, resources.TunnelID)
	if err != nil {
		return "", "", p.cleanupAfterProvisionFailure(ctx, resources, err)
	}
	return "https://" + host + "/", token, nil
}

func (p *CloudflareTunnelProvisioner) Token(ctx context.Context, session Session) (string, error) {
	if session.Resources.TunnelID == "" {
		return "", errors.New("demo session has no durable tunnel resource")
	}
	return p.token(ctx, session.Resources.TunnelID)
}

// Reconcile enumerates only exact deterministic resources for this session.
// Any read ambiguity leaves capacity reserved; it never deletes by a broad
// prefix or releases an uncertain reservation on a failed list request.
func (p *CloudflareTunnelProvisioner) Reconcile(ctx context.Context, session Session) (Resources, error) {
	if !safeSessionID(session.ID) {
		return Resources{}, errors.New("invalid demo session ID")
	}
	host := "ovdb-demo-" + session.ID + "." + p.config.OriginSuffix
	tunnelName := "ovdb-demo-" + session.ID
	tunnelQuery := url.Values{"name": {tunnelName}, "is_deleted": {"false"}, "per_page": {"1000"}}
	data, err := p.call(ctx, http.MethodGet, "/accounts/"+p.config.AccountID+"/cfd_tunnel?"+tunnelQuery.Encode(), nil)
	if err != nil {
		return Resources{}, err
	}
	var tunnels struct {
		Result []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"result"`
		ResultInfo *cloudflareListResultInfo `json:"result_info"`
	}
	if err = json.Unmarshal(data, &tunnels); err != nil {
		return Resources{}, err
	}
	if err = tunnels.ResultInfo.requireComplete(len(tunnels.Result)); err != nil {
		return Resources{}, fmt.Errorf("list exact demo tunnels: %w", err)
	}
	var result Resources
	for _, tunnel := range tunnels.Result {
		if tunnel.Name == tunnelName {
			if tunnel.ID == "" || result.TunnelID != "" {
				return Resources{}, errors.New("ambiguous exact demo tunnel")
			}
			result.TunnelID = tunnel.ID
		}
	}
	dnsQuery := url.Values{"name.exact": {host}, "type": {"CNAME"}, "per_page": {"1000"}}
	data, err = p.call(ctx, http.MethodGet, "/zones/"+p.config.ZoneID+"/dns_records?"+dnsQuery.Encode(), nil)
	if err != nil {
		return Resources{}, err
	}
	var dns struct {
		Result []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Content string `json:"content"`
		} `json:"result"`
		ResultInfo *cloudflareListResultInfo `json:"result_info"`
	}
	if err = json.Unmarshal(data, &dns); err != nil {
		return Resources{}, err
	}
	if err = dns.ResultInfo.requireComplete(len(dns.Result)); err != nil {
		return Resources{}, fmt.Errorf("list exact demo DNS records: %w", err)
	}
	knownTunnelID := result.TunnelID
	if knownTunnelID == "" {
		knownTunnelID = session.Resources.TunnelID
	}
	wantContent := knownTunnelID + ".cfargotunnel.com"
	for _, record := range dns.Result {
		if record.Name != host {
			continue
		}
		if knownTunnelID == "" {
			return Resources{}, errors.New("ambiguous exact demo DNS record without a known tunnel")
		}
		if record.Content != wantContent {
			return Resources{}, errors.New("ambiguous exact demo DNS record content")
		}
		if result.DNSID != "" || record.ID == "" {
			return Resources{}, errors.New("ambiguous exact demo DNS record")
		}
		result.DNSID = record.ID
	}
	// Workers Routes has no pagination parameter. The fixed-size response read
	// in call() therefore proves we either received the complete bounded list
	// or fail closed before using it for cleanup.
	data, err = p.call(ctx, http.MethodGet, "/zones/"+p.config.ZoneID+"/workers/routes", nil)
	if err != nil {
		return Resources{}, err
	}
	var routes struct {
		Result []struct {
			ID      string `json:"id"`
			Pattern string `json:"pattern"`
			Script  string `json:"script"`
		} `json:"result"`
	}
	if err = json.Unmarshal(data, &routes); err != nil {
		return Resources{}, err
	}
	wantPattern := host + "/*"
	for _, route := range routes.Result {
		if route.Pattern != wantPattern {
			continue
		}
		if route.Script != p.config.WorkerScript {
			return Resources{}, errors.New("ambiguous exact demo Worker route script")
		}
		if result.RouteID != "" || route.ID == "" {
			return Resources{}, errors.New("ambiguous exact demo Worker route")
		}
		result.RouteID = route.ID
	}
	return result, nil
}

type cloudflareListResultInfo struct {
	TotalPages *int `json:"total_pages"`
	TotalCount *int `json:"total_count"`
}

func (i *cloudflareListResultInfo) requireComplete(results int) error {
	if i == nil || i.TotalPages == nil || i.TotalCount == nil {
		return errors.New("unproven list completeness: pagination totals are absent")
	}
	if *i.TotalPages == 0 && *i.TotalCount == 0 && results == 0 {
		return nil
	}
	if *i.TotalPages != 1 || *i.TotalCount != results {
		return fmt.Errorf("unproven list completeness: pages=%d total=%d returned=%d", *i.TotalPages, *i.TotalCount, results)
	}
	return nil
}

func (p *CloudflareTunnelProvisioner) Delete(ctx context.Context, session Session) error {
	return p.cleanup(ctx, session.Resources)
}
func (p *CloudflareTunnelProvisioner) cleanupAfterProvisionFailure(ctx context.Context, resources Resources, cause error) error {
	cleanupErr := p.cleanup(ctx, resources)
	if cleanupErr != nil {
		return errors.Join(ErrUncertainCloudflareResources, cause, cleanupErr)
	}
	return cause
}

// Connections are removed before the tunnel. The Worker guard route is last
// and is retained when tunnel teardown fails, so cached DNS never exposes an
// unguarded origin during partial cleanup.
func (p *CloudflareTunnelProvisioner) cleanup(ctx context.Context, r Resources) error {
	var failures []error
	if r.DNSID != "" {
		if err := p.delete(ctx, "/zones/"+p.config.ZoneID+"/dns_records/"+r.DNSID); err != nil {
			failures = append(failures, err)
		}
	}
	if r.TunnelID != "" {
		if err := p.delete(ctx, "/accounts/"+p.config.AccountID+"/cfd_tunnel/"+r.TunnelID+"/connections"); err != nil {
			failures = append(failures, err)
		}
		if err := p.delete(ctx, "/accounts/"+p.config.AccountID+"/cfd_tunnel/"+r.TunnelID); err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) == 0 && r.RouteID != "" {
		if err := p.delete(ctx, "/zones/"+p.config.ZoneID+"/workers/routes/"+r.RouteID); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (p *CloudflareTunnelProvisioner) create(ctx context.Context, path string, body any) (string, error) {
	response, err := p.call(ctx, http.MethodPost, path, body)
	if err != nil {
		return "", err
	}
	var envelope struct {
		Success bool `json:"success"`
		Result  struct {
			ID string `json:"id"`
		} `json:"result"`
	}
	if json.Unmarshal(response, &envelope) != nil || !envelope.Success || envelope.Result.ID == "" {
		return "", errors.New("cloudflare create response missing resource ID")
	}
	return envelope.Result.ID, nil
}
func (p *CloudflareTunnelProvisioner) put(ctx context.Context, path string, body any) ([]byte, error) {
	return p.call(ctx, http.MethodPut, path, body)
}
func (p *CloudflareTunnelProvisioner) token(ctx context.Context, id string) (string, error) {
	response, err := p.call(ctx, http.MethodGet, "/accounts/"+p.config.AccountID+"/cfd_tunnel/"+id+"/token", nil)
	if err != nil {
		return "", err
	}
	var envelope struct {
		Success bool   `json:"success"`
		Result  string `json:"result"`
	}
	if json.Unmarshal(response, &envelope) != nil || !envelope.Success || strings.TrimSpace(envelope.Result) == "" {
		return "", errors.New("cloudflare tunnel token response missing token")
	}
	return envelope.Result, nil
}
func (p *CloudflareTunnelProvisioner) delete(ctx context.Context, path string) error {
	_, err := p.call(ctx, http.MethodDelete, path, nil)
	if errors.Is(err, errCloudflareResourceNotFound) {
		return nil
	}
	return err
}
func (p *CloudflareTunnelProvisioner) call(ctx context.Context, method, path string, body any) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, "https://api.cloudflare.com/client/v4"+path, reader)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+p.config.APIToken)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := p.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	const maxCloudflareResponseBytes = 1 << 20
	data, err := io.ReadAll(io.LimitReader(response.Body, maxCloudflareResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxCloudflareResponseBytes {
		return nil, errors.New("cloudflare API response exceeds bounded size")
	}
	if response.StatusCode == http.StatusNotFound {
		return nil, errCloudflareResourceNotFound
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("cloudflare API %s returned HTTP %d", method, response.StatusCode)
	}
	var envelope struct {
		Success bool `json:"success"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil || !envelope.Success {
		return nil, fmt.Errorf("cloudflare API %s returned unsuccessful response", method)
	}
	return data, nil
}
