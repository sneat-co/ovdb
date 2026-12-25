// Package demo4ovdb holds OVDB's bounded demo-session lifecycle.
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

const controlSecretHeader = "X-OVDB-Demo-Control-Secret"

type EdgeSession struct {
	OwnerUserID string    `json:"ownerUserId"`
	SpaceID     string    `json:"spaceId"`
	DatabaseID  string    `json:"databaseId"`
	ExpiresAt   time.Time `json:"expiresAt"`
	OriginURL   string    `json:"originUrl"`
	OriginToken string    `json:"originToken"`
}

// EdgeControl publishes only an already-admitted session. It must be
// idempotent because provisioning compensation can retry after a timeout.
type EdgeControl interface {
	Put(context.Context, string, EdgeSession) error
	Delete(context.Context, string) error
}

type HTTPControl struct {
	base         *url.URL
	secret       string
	client       *http.Client
	originSuffix string
}

func NewHTTPControl(workerURL, secret, originSuffix string, client *http.Client) (*HTTPControl, error) {
	base, err := url.Parse(strings.TrimSpace(workerURL))
	if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || (base.Path != "" && base.Path != "/") {
		return nil, errors.New("OVDB demo Worker URL must be an absolute HTTPS origin")
	}
	if strings.TrimSpace(secret) == "" {
		return nil, errors.New("OVDB demo control secret is required")
	}
	originSuffix = strings.ToLower(strings.Trim(strings.TrimSpace(originSuffix), "."))
	if originSuffix == "" || strings.Contains(originSuffix, "/") {
		return nil, errors.New("OVDB demo origin host suffix is required")
	}
	base.Path, base.RawPath = "", ""
	return &HTTPControl{base: base, secret: secret, client: withoutRedirects(client), originSuffix: originSuffix}, nil
}

// withoutRedirects returns a copy of the client, or of a default one, that never
// sends its credentials to the target of a redirect.
func withoutRedirects(client *http.Client) *http.Client {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	fixed := *client
	fixed.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &fixed
}

func (c *HTTPControl) Put(ctx context.Context, sessionID string, session EdgeSession) error {
	if !safeSessionID(sessionID) || !safeID(session.OwnerUserID) || !safeID(session.SpaceID) || session.DatabaseID != "demo-sneat-space" || strings.TrimSpace(session.OriginToken) == "" || session.ExpiresAt.IsZero() || !session.ExpiresAt.After(time.Now().UTC()) || session.ExpiresAt.After(time.Now().UTC().Add(time.Hour)) {
		return errors.New("invalid demo edge session")
	}
	origin, err := url.Parse(session.OriginURL)
	wantOrigin := "ovdb-demo-" + sessionID + "." + c.originSuffix
	if err != nil || origin.Scheme != "https" || origin.Hostname() != wantOrigin || origin.Port() != "" || origin.Path != "/" || origin.RawQuery != "" || origin.Fragment != "" {
		return errors.New("demo origin URL must be the exact session hostname")
	}
	body, _ := json.Marshal(session) // strings and a time that is checked above
	return c.call(ctx, http.MethodPut, sessionID, bytes.NewReader(body))
}
func (c *HTTPControl) Delete(ctx context.Context, sessionID string) error {
	if !safeSessionID(sessionID) {
		return errors.New("invalid demo session ID")
	}
	return c.call(ctx, http.MethodDelete, sessionID, nil)
}
func (c *HTTPControl) call(ctx context.Context, method, sessionID string, body io.Reader) error {
	endpoint := *c.base
	endpoint.Path = "/internal/demo/sessions/" + sessionID
	req, _ := http.NewRequestWithContext(ctx, method, endpoint.String(), body) // a checked origin and session ID
	req.Header.Set(controlSecretHeader, c.secret)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("call demo edge control: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("demo edge control returned HTTP %d", resp.StatusCode)
	}
	return nil
}
func safeID(v string) bool {
	if v == "" {
		return false
	}
	for _, r := range v {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' {
			return false
		}
	}
	return true
}
func safeSessionID(v string) bool {
	if len(v) < 16 || len(v) > 48 {
		return false
	}
	for _, r := range v {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}
