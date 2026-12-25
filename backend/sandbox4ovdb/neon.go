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
	"regexp"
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
	now     func() time.Time
	wait    waitFunc
}

// waitFunc waits for a while, or until the context is done.
type waitFunc func(ctx context.Context, d time.Duration) error

func wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// pollInterval is the time between two reads of the state of a Neon resource.
const pollInterval = time.Second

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
	return &NeonClient{baseURL: u, apiKey: c.APIKey, http: c.HTTPClient, now: time.Now, wait: wait}, nil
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

// neonStatus returns the HTTP status with which the Neon API refused a request,
// or 0 when it did not.
func neonStatus(err error) int {
	var apiErr *neonAPIError
	if errors.As(err, &apiErr) {
		return apiErr.Status
	}
	return 0
}

func projectPath(projectID, path string) string {
	return "/projects/" + url.PathEscape(projectID) + path
}

func branchPath(projectID, branchID, path string) string {
	return projectPath(projectID, "/branches/"+url.PathEscape(branchID)+path)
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
	path := branchPath(projectID, branchID, "/roles/"+url.PathEscape(roleName)+"/reveal_password")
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
	path := branchPath(projectID, branchID, "/roles/"+url.PathEscape(roleName)+"/reset_password")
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
	path := branchPath(projectID, branchID, "")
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
	if err := c.do(ctx, http.MethodPost, projectPath(projectID, "/branches"), nil, body, http.StatusCreated, &response); err != nil {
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
			if c.wait(ctx, pollInterval) != nil {
				return errors.New("neon branch compute operation did not finish before timeout")
			}
			var response struct {
				Operation neonOperation `json:"operation"`
			}
			path := projectPath(projectID, "/operations/"+url.PathEscape(operation.ID))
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
	if err := c.do(ctx, http.MethodGet, projectPath(projectID, "/branches"), query, nil, http.StatusOK, &response); err != nil {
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
	path := branchPath(projectID, branchID, "/endpoints")
	if err = c.do(ctx, http.MethodGet, path, nil, nil, http.StatusOK, &response); err != nil {
		return NeonBranchResources{}, err
	}
	var endpointID, endpointHost string
	for _, candidate := range response.Endpoints {
		if candidate.Type != "read_write" {
			continue
		}
		if endpointID != "" {
			return NeonBranchResources{}, errors.New("neon child branch has multiple read-write endpoints")
		}
		endpointID, endpointHost = candidate.ID, candidate.Host
	}
	if !validNeonEndpointHost(endpointID, endpointHost) {
		return NeonBranchResources{}, errors.New("neon child branch has no read-write endpoint")
	}
	return NeonBranchResources{BranchID: branch.ID, ProjectID: projectID, EndpointID: endpointID, EndpointHost: endpointHost, LogicalSize: branch.LogicalSize}, nil
}

func (c *NeonClient) DeleteBranch(ctx context.Context, projectID, branchID string) error {
	if !validNeonID(projectID) || !validNeonID(branchID) {
		return errors.New("invalid Neon project or branch ID")
	}
	path := branchPath(projectID, branchID, "")
	var response struct {
		Branch     NeonBranch      `json:"branch"`
		Operations []neonOperation `json:"operations"`
	}
	deadline := c.now().Add(time.Minute)
	for {
		// A branch that does not exist any more is deleted.
		err := c.do(ctx, http.MethodDelete, path, nil, nil, http.StatusOK, &response)
		if err == nil {
			break
		}
		if neonStatus(err) != http.StatusLocked || !c.now().Before(deadline) {
			return err
		}
		if c.wait(ctx, pollInterval) != nil {
			return errors.New("waiting for Neon project operation lock before deletion timed out")
		}
	}
	if response.Branch.ID != "" && (response.Branch.ID != branchID || response.Branch.ProjectID != projectID) {
		return errors.New("neon returned a mismatched deleted branch")
	}
	if err := c.waitForOperations(ctx, projectID, response.Operations); err != nil {
		return err
	}
	for deadline = c.now().Add(2 * time.Minute); c.now().Before(deadline); {
		if _, err := c.GetBranch(ctx, projectID, branchID); neonStatus(err) == http.StatusNotFound {
			return nil
		} else if err != nil {
			return err
		}
		if c.wait(ctx, pollInterval) != nil {
			return errors.New("waiting for Neon branch deletion timed out")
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
	if err = c.do(ctx, http.MethodGet, projectPath(projectID, "/connection_uri"), query, nil, http.StatusOK, &response); err != nil {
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
	var encodeErr error
	if body != nil {
		var encoded []byte
		encoded, encodeErr = json.Marshal(body)
		requestBody = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), requestBody)
	if encodeErr != nil || err != nil {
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
	if err = json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(out); err != nil {
		return errors.New("decode Neon API response")
	}
	return nil
}

var (
	neonErrorCodePattern    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	neonIDPattern           = regexp.MustCompile(`^[a-z0-9-]{1,60}$`)
	neonEndpointHostPattern = regexp.MustCompile(`^[a-z0-9.-]+\.aws\.neon\.tech$`)
	neonOperationIDPattern  = regexp.MustCompile(`^[0-9A-Fa-f]{8}(-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}$`)
	roleNamePattern         = regexp.MustCompile(`^[a-z0-9_]{1,63}$`)
	pgNamePattern           = regexp.MustCompile(`^[A-Za-z0-9_-]{1,63}$`)
)

func safeNeonErrorCode(code string) string {
	if !neonErrorCodePattern.MatchString(code) {
		return ""
	}
	return code
}

func validNeonID(value string) bool { return neonIDPattern.MatchString(value) }

func validNeonEndpointHost(endpointID, host string) bool {
	return validNeonID(endpointID) && strings.HasPrefix(host, endpointID+".") && neonEndpointHostPattern.MatchString(host) && !strings.Contains(host, "..")
}

func validOperationID(value string) bool { return neonOperationIDPattern.MatchString(value) }

func validNeonName(value string) bool {
	return value != "" && len(value) <= 60 && strings.TrimSpace(value) == value
}

func validRoleName(value string) bool { return roleNamePattern.MatchString(value) }

func validPGName(value string) bool { return pgNamePattern.MatchString(value) }
