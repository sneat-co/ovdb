// Package onboarding4ovdb creates the data-free InGitDB repository profile and
// publishes it through a GitHub pull request. It never clones a repository or
// runs local data validation; the installed GitHub workflow is the validation
// boundary.
package onboarding4ovdb

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

const ValidationActionSHA = "e5bf046ef02d9801d047149928e2adb0cb3d9b4e"
const CheckoutActionSHA = "11bd71901bbe5b1630ceea73d27597364c9af683" // actions/checkout v4.2.2
const InGitDBCLIVersion = "v0.65.14"
const GitHubActionsAppID int64 = 15368

var (
	fullCommitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)
	cliVersion    = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)
)

// ManagedFile is one repository path whose complete contents are owned by the
// Sneat.app OpenVaultDB Cloud export profile.
type ManagedFile struct {
	Path    string
	Content string
}

// SneatProfile returns the complete data-free repository profile. The schema
// points at sneat/spaces but creates no file below that data directory.
func SneatProfile(defaultBranch, actionSHA, ingitdbCLIVersion string) ([]ManagedFile, error) {
	if strings.TrimSpace(defaultBranch) == "" || strings.ContainsAny(defaultBranch, "\r\n") {
		return nil, fmt.Errorf("default branch is required and must be one line")
	}
	if !fullCommitSHA.MatchString(actionSHA) {
		return nil, fmt.Errorf("validation action revision must be a full lowercase commit SHA")
	}
	if !cliVersion.MatchString(ingitdbCLIVersion) {
		return nil, fmt.Errorf("InGitDB CLI version must be a qualified v-prefixed semantic version")
	}

	files := []ManagedFile{
		{Path: ".github/workflows/ingitdb-validation.yml", Content: validationWorkflow(defaultBranch, actionSHA, ingitdbCLIVersion)},
		{Path: ".ingitdb/root-collections.yaml", Content: "spaces: sneat/.collections/spaces\n"},
		{Path: ".ingitdb/settings.yaml", Content: "{}\n"},
		{Path: "sneat/.collections/spaces/definition.yaml", Content: spacesDefinition},
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

const spacesDefinition = `titles:
  en: Sneat.app Spaces
data_dir: spaces
record_file:
  name: "{key}/space.yaml"
  records_dir: .
  type: "map[string]any"
  format: yaml
columns:
  title:
    type: string
`

func validationWorkflow(defaultBranch, actionSHA, ingitdbCLIVersion string) string {
	return fmt.Sprintf(`name: Validate InGitDB repository

on:
  pull_request:
  push:
    branches:
      - %s
  workflow_dispatch:

permissions:
  contents: read

concurrency:
  group: ingitdb-validation-${{ github.ref }}
  cancel-in-progress: false

jobs:
  validate:
    name: Validate repository
    runs-on: ubuntu-latest
    steps:
      - name: Check out repository
        uses: actions/checkout@%s
      - name: Validate repository
        uses: ingitdb/ingitdb-action@%s
        with:
          cli-version: %s
          database-root: .
`, yamlSingleQuoted(defaultBranch), CheckoutActionSHA, actionSHA, ingitdbCLIVersion)
}

func yamlSingleQuoted(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}
