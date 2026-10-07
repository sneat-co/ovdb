package sandbox4ovdb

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

const defaultNeonAPI = "https://console.neon.tech/api/v2"

var ErrNeonProtectedRole = errors.New("neon protects this role from password rotation")

// NeonClient contains the provider API credential. It is scoped to the source
// project in production and never serializes or formats that credential.
type NeonClient struct {
	baseURL *url.URL
	apiKey  string
	http    *http.Client
}
type NeonConfig struct {
	APIKey, BaseURL string
	HTTPClient      *http.Client
}

func (*NeonClient) String() string     { return "NeonClient{credential:redacted}" }
func (c *NeonClient) GoString() string { return c.String() }

func NewNeonClient(c NeonConfig) (*NeonClient, error) {
	if strings.TrimSpace(c.APIKey) == "" {
		return nil, errors.New("neon API key is required")
	}
	base := c.BaseURL
	if base == "" {
		base = defaultNeonAPI
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && (u.Scheme != "http" || u.Hostname() != "127.0.0.1")) {
		return nil, errors.New("invalid Neon API base URL")
	}
	if c.HTTPClient == nil {
		c.HTTPClient = &http.Client{Timeout: 20 * time.Second}
	}
	return &NeonClient{baseURL: u, apiKey: c.APIKey, http: c.HTTPClient}, nil
}

// NeonConnection holds a transient provider secret. Never persist, JSON encode,
// or return it; String formatting intentionally redacts password and host.
type NeonConnection struct{ ProjectID, BranchID, Endpoint, Database, Role, Password string }

func (c NeonConnection) String() string {
	return fmt.Sprintf("NeonConnection{project:%q branch:%q credentials:redacted}", c.ProjectID, c.BranchID)
}
func (c NeonConnection) GoString() string { return c.String() }

type NeonBranch struct {
	ID          string `json:"id"`
	ProjectID   string `json:"project_id"`
	Name        string `json:"name"`
	LogicalSize int64  `json:"logical_size"`
	State       string `json:"current_state"`
}
type NeonBranchResources struct {
	BranchID, ProjectID, EndpointID, EndpointHost string
	LogicalSize                                   int64
}

type neonOperation struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type neonAPIError struct {
	Status int
	Method string
	Code   string
}

func (e *neonAPIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("neon API returned HTTP %d for %s (%s)", e.Status, e.Method, e.Code)
	}
	return fmt.Sprintf("neon API returned HTTP %d for %s", e.Status, e.Method)
}

type BranchConnectionProvider interface {
	ConnectionInfo(context.Context, string, string, string, string) (NeonConnection, error)
	RevealRolePassword(context.Context, string, string, string) (string, error)
}

func (c *NeonClient) RevealRolePassword(ctx context.Context, projectID, branchID, roleName string) (string, error) {
	if !validNeonID(projectID) || !validNeonID(branchID) || !validRoleName(roleName) {
		return "", errors.New("invalid Neon sandbox role")
	}
	var response struct {
		Password string `json:"password"`
	}
	path := "/projects/" + url.PathEscape(projectID) + "/branches/" + url.PathEscape(branchID) + "/roles/" + url.PathEscape(roleName) + "/reveal_password"
	if err := c.do(ctx, http.MethodGet, path, nil, nil, http.StatusOK, &response); err != nil {
		return "", err
	}
	if response.Password == "" {
		return "", errors.New("neon did not return the sandbox role password")
	}
	return response.Password, nil
}

// ResetRolePassword rotates only the named role on the named child branch.
// Neon returns the replacement password, but this method deliberately drops it:
// it is used to invalidate credentials inherited from the public source branch.
func (c *NeonClient) ResetRolePassword(ctx context.Context, projectID, branchID, roleName string) error {
	if !validNeonID(projectID) || !validNeonID(branchID) || !validRoleName(roleName) {
		return errors.New("invalid Neon sandbox role reset request")
	}
	var response struct {
		Role struct {
			BranchID string `json:"branch_id"`
			Name     string `json:"name"`
			Password string `json:"password"`
		} `json:"role"`
		Operations []neonOperation `json:"operations"`
	}
	path := "/projects/" + url.PathEscape(projectID) + "/branches/" + url.PathEscape(branchID) + "/roles/" + url.PathEscape(roleName) + "/reset_password"
	if err := c.do(ctx, http.MethodPost, path, nil, nil, http.StatusOK, &response); err != nil {
		var apiErr *neonAPIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusUnprocessableEntity && apiErr.Code == "ROLE_PROTECTED" {
			return ErrNeonProtectedRole
		}
		return err
	}
	if response.Role.BranchID != branchID || response.Role.Name != roleName || response.Role.Password == "" {
		return errors.New("neon returned a mismatched role password reset")
	}
	response.Role.Password = ""
	return c.waitForOperations(ctx, projectID, response.Operations)
}

func (c *NeonClient) GetBranch(ctx context.Context, projectID, branchID string) (NeonBranch, error) {
	if !validNeonID(projectID) || !validNeonID(branchID) {
		return NeonBranch{}, errors.New("invalid Neon project or branch ID")
	}
	var response struct {
		Branch NeonBranch `json:"branch"`
	}
	path := "/projects/" + url.PathEscape(projectID) + "/branches/" + url.PathEscape(branchID)
	if err := c.do(ctx, http.MethodGet, path, nil, nil, http.StatusOK, &response); err != nil {
		return NeonBranch{}, err
	}
	if response.Branch.ID != branchID || response.Branch.ProjectID != projectID {
		return NeonBranch{}, errors.New("neon returned a mismatched branch")
	}
	return response.Branch, nil
}

// CreateChildBranch creates one read-write compute on a copy-on-write clone of
// all databases from the parent. suspend_timeout_seconds is omitted: this
// account disallows changing it and applies its own scale-to-zero default.
func (c *NeonClient) CreateChildBranch(ctx context.Context, projectID, parentBranchID, name string, minCU, maxCU float64) (NeonBranchResources, error) {
	if !validNeonID(projectID) || !validNeonID(parentBranchID) || !validNeonName(name) || minCU != DefaultMinComputeUnits || maxCU != DefaultMaxComputeUnits {
		return NeonBranchResources{}, errors.New("invalid isolated Neon branch request")
	}
	body := map[string]any{"branch": map[string]any{"parent_id": parentBranchID, "name": name, "init_source": "parent-data"}, "endpoints": []any{map[string]any{"type": "read_write", "autoscaling_limit_min_cu": minCU, "autoscaling_limit_max_cu": maxCU}}}
	var response struct {
		Branch struct {
			ID          string `json:"id"`
			ProjectID   string `json:"project_id"`
			LogicalSize int64  `json:"logical_size"`
		} `json:"branch"`
		Endpoints []struct {
			ID   string `json:"id"`
			Host string `json:"host"`
		} `json:"endpoints"`
		Operations []neonOperation `json:"operations"`
	}
	if err := c.do(ctx, http.MethodPost, "/projects/"+url.PathEscape(projectID)+"/branches", nil, body, http.StatusCreated, &response); err != nil {
		return NeonBranchResources{}, err
	}
	if !validNeonID(response.Branch.ID) || response.Branch.ProjectID != projectID || len(response.Endpoints) != 1 || !validNeonEndpointHost(response.Endpoints[0].ID, response.Endpoints[0].Host) {
		return NeonBranchResources{}, errors.New("neon branch create response omitted required resources")
	}
	if err := c.waitForOperations(ctx, projectID, response.Operations); err != nil {
		return NeonBranchResources{}, err
	}
	return NeonBranchResources{BranchID: response.Branch.ID, ProjectID: projectID, EndpointID: response.Endpoints[0].ID, EndpointHost: response.Endpoints[0].Host, LogicalSize: response.Branch.LogicalSize}, nil
}

func (c *NeonClient) waitForOperations(ctx context.Context, projectID string, operations []neonOperation) error {
	for _, operation := range operations {
		if !validOperationID(operation.ID) {
			return errors.New("neon branch creation returned an invalid operation ID")
		}
		status := operation.Status
		for status != "finished" {
			if status == "failed" || status == "cancelled" || status == "canceled" {
				return errors.New("neon branch compute operation failed")
			}
			select {
			case <-ctx.Done():
				return errors.New("neon branch compute operation did not finish before timeout")
			case <-time.After(time.Second):
			}
			var response struct {
				Operation neonOperation `json:"operation"`
			}
			path := "/projects/" + url.PathEscape(projectID) + "/operations/" + url.PathEscape(operation.ID)
			if err := c.do(ctx, http.MethodGet, path, nil, nil, http.StatusOK, &response); err != nil {
				return err
			}
			status = response.Operation.Status
		}
	}
	return nil
}

func (c *NeonClient) FindBranchByName(ctx context.Context, projectID, name string) (NeonBranch, bool, error) {
	if !validNeonID(projectID) || !validNeonName(name) {
		return NeonBranch{}, false, errors.New("invalid Neon branch reconciliation request")
	}
	var response struct {
		Branches []NeonBranch `json:"branches"`
	}
	query := url.Values{"search": []string{name}, "limit": []string{"100"}}
	if err := c.do(ctx, http.MethodGet, "/projects/"+url.PathEscape(projectID)+"/branches", query, nil, http.StatusOK, &response); err != nil {
		return NeonBranch{}, false, err
	}
	var match *NeonBranch
	for i := range response.Branches {
		branch := &response.Branches[i]
		if branch.Name == name {
			if match != nil {
				return NeonBranch{}, false, errors.New("multiple Neon branches share the sandbox reconciliation name")
			}
			match = branch
		}
	}
	if match == nil {
		return NeonBranch{}, false, nil
	}
	if match.ProjectID != projectID || !validNeonID(match.ID) {
		return NeonBranch{}, false, errors.New("neon returned an invalid sandbox branch")
	}
	return *match, true, nil
}

func (c *NeonClient) BranchResources(ctx context.Context, projectID, branchID string) (NeonBranchResources, error) {
	branch, err := c.GetBranch(ctx, projectID, branchID)
	if err != nil {
		return NeonBranchResources{}, err
	}
	var response struct {
		Endpoints []struct {
			ID   string `json:"id"`
			Host string `json:"host"`
			Type string `json:"type"`
		} `json:"endpoints"`
	}
	path := "/projects/" + url.PathEscape(projectID) + "/branches/" + url.PathEscape(branchID) + "/endpoints"
	if err = c.do(ctx, http.MethodGet, path, nil, nil, http.StatusOK, &response); err != nil {
		return NeonBranchResources{}, err
	}
	var endpoint *struct {
		ID   string `json:"id"`
		Host string `json:"host"`
		Type string `json:"type"`
	}
	for i := range response.Endpoints {
		candidate := &response.Endpoints[i]
		if candidate.Type == "read_write" {
			if endpoint != nil {
				return NeonBranchResources{}, errors.New("neon child branch has multiple read-write endpoints")
			}
			endpoint = candidate
		}
	}
	if endpoint == nil || !validNeonEndpointHost(endpoint.ID, endpoint.Host) {
		return NeonBranchResources{}, errors.New("neon child branch has no read-write endpoint")
	}
	return NeonBranchResources{BranchID: branch.ID, ProjectID: projectID, EndpointID: endpoint.ID, EndpointHost: endpoint.Host, LogicalSize: branch.LogicalSize}, nil
}

func (c *NeonClient) DeleteBranch(ctx context.Context, projectID, branchID string) error {
	if !validNeonID(projectID) || !validNeonID(branchID) {
		return errors.New("invalid Neon project or branch ID")
	}
	path := "/projects/" + url.PathEscape(projectID) + "/branches/" + url.PathEscape(branchID)
	var response struct {
		Branch     NeonBranch      `json:"branch"`
		Operations []neonOperation `json:"operations"`
	}
	deadline := time.Now().Add(time.Minute)
	for {
		err := c.do(ctx, http.MethodDelete, path, nil, nil, http.StatusOK, &response)
		if err == nil {
			break
		}
		var apiErr *neonAPIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			return nil
		}
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusLocked || !time.Now().Before(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.New("waiting for Neon project operation lock before deletion timed out")
		case <-time.After(time.Second):
		}
	}
	if response.Branch.ID != "" && (response.Branch.ID != branchID || response.Branch.ProjectID != projectID) {
		return errors.New("neon returned a mismatched deleted branch")
	}
	if err := c.waitForOperations(ctx, projectID, response.Operations); err != nil {
		return err
	}
	deadline = time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		_, err := c.GetBranch(ctx, projectID, branchID)
		var apiErr *neonAPIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			return nil
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.New("waiting for Neon branch deletion timed out")
		case <-time.After(time.Second):
		}
	}
	return errors.New("neon branch deletion was not confirmed")
}

func (c *NeonClient) ConnectionInfo(ctx context.Context, projectID, branchID, databaseName, roleName string) (NeonConnection, error) {
	if !validNeonID(projectID) || !validNeonID(branchID) || !validPGName(databaseName) || !validRoleName(roleName) {
		return NeonConnection{}, errors.New("invalid Neon branch connection request")
	}
	resources, err := c.BranchResources(ctx, projectID, branchID)
	if err != nil {
		return NeonConnection{}, errors.New("load verified Neon branch endpoint")
	}
	var response struct {
		URI string `json:"uri"`
	}
	query := url.Values{"branch_id": []string{branchID}, "database_name": []string{databaseName}, "role_name": []string{roleName}, "pooled": []string{"false"}}
	if err = c.do(ctx, http.MethodGet, "/projects/"+url.PathEscape(projectID)+"/connection_uri", query, nil, http.StatusOK, &response); err != nil {
		return NeonConnection{}, err
	}
	if response.URI == "" {
		return NeonConnection{}, errors.New("neon branch connection URI was not returned")
	}
	uri, err := url.Parse(response.URI)
	if err != nil || (uri.Scheme != "postgres" && uri.Scheme != "postgresql") || uri.User == nil || uri.Hostname() != resources.EndpointHost || uri.Port() != "" || strings.TrimPrefix(uri.Path, "/") != databaseName || uri.Query().Get("sslmode") != "require" {
		return NeonConnection{}, errors.New("neon returned incomplete branch credentials")
	}
	role, hasPassword := uri.User.Password()
	if uri.User.Username() != roleName || !hasPassword || role == "" {
		return NeonConnection{}, errors.New("neon returned credentials for a mismatched database role")
	}
	return NeonConnection{ProjectID: projectID, BranchID: branchID, Endpoint: resources.EndpointHost, Database: databaseName, Role: roleName, Password: role}, nil
}

func (c *NeonClient) do(ctx context.Context, method, path string, query url.Values, body any, wantStatus int, out any) error {
	u := *c.baseURL
	u.Path = strings.TrimRight(c.baseURL.Path, "/") + path
	if query != nil {
		u.RawQuery = query.Encode()
	}
	var requestBody io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return errors.New("encode Neon request")
		}
		requestBody = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), requestBody)
	if err != nil {
		return errors.New("build Neon request")
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("neon API request failed (%s)", method)
	}
	defer func() { _ = resp.Body.Close() }()
	if method == http.MethodDelete && resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil
	}
	if resp.StatusCode != wantStatus {
		if method == http.MethodDelete && resp.StatusCode == http.StatusNotFound {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			return nil
		}
		var response struct {
			Code string `json:"code"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&response)
		return &neonAPIError{Status: resp.StatusCode, Method: method, Code: safeNeonErrorCode(response.Code)}
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(out); err != nil {
		return errors.New("decode Neon API response")
	}
	return nil
}

func safeNeonErrorCode(code string) string {
	if len(code) == 0 || len(code) > 64 {
		return ""
	}
	for _, r := range code {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return ""
	}
	return code
}

func validNeonID(value string) bool {
	if value == "" || len(value) > 60 {
		return false
	}
	for _, r := range value {
		lowercase := r >= 'a' && r <= 'z'
		digit := r >= '0' && r <= '9'
		if !lowercase && !digit && r != '-' {
			return false
		}
	}
	return true
}

func validNeonEndpointHost(endpointID, host string) bool {
	if !validNeonID(endpointID) || !strings.HasPrefix(host, endpointID+".") || !strings.HasSuffix(host, ".aws.neon.tech") || strings.Contains(host, "..") {
		return false
	}
	for _, r := range host {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func validOperationID(value string) bool {
	if len(value) != 36 {
		return false
	}
	for i, r := range value {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if r != '-' {
				return false
			}
			continue
		}
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
			continue
		}
		return false
	}
	return true
}

func validNeonName(value string) bool {
	return value != "" && len(value) <= 60 && strings.TrimSpace(value) == value
}
func validRoleName(value string) bool {
	if value == "" || len(value) > 63 {
		return false
	}
	for _, r := range value {
		lowercase := r >= 'a' && r <= 'z'
		digit := r >= '0' && r <= '9'
		if !lowercase && !digit && r != '_' {
			return false
		}
	}
	return true
}
func validPGName(value string) bool {
	if value == "" || len(value) > 63 {
		return false
	}
	for _, r := range value {
		lowercase := r >= 'a' && r <= 'z'
		uppercase := r >= 'A' && r <= 'Z'
		digit := r >= '0' && r <= '9'
		if !lowercase && !uppercase && !digit && r != '_' && r != '-' {
			return false
		}
	}
	return true
}
