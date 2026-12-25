// Package githubapi creates clients of the GitHub REST API.
package githubapi

import (
	"net/http"

	"github.com/google/go-github/v88/github"
)

// DefaultBaseURL is the root of the public GitHub API.
const DefaultBaseURL = "https://api.github.com"

// NewClient returns a client that authenticates with token. The base URL has no
// trailing slash.
func NewClient(httpClient *http.Client, token, baseURL string) (*github.Client, error) {
	options := []github.ClientOptionsFunc{github.WithHTTPClient(httpClient), github.WithAuthToken(token)}
	if baseURL != DefaultBaseURL {
		baseURL += "/"
		options = append(options, github.WithURLs(&baseURL, &baseURL))
	}
	return github.NewClient(options...)
}
