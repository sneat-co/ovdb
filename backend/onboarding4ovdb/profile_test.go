package onboarding4ovdb

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ingitdb/ingitdb-go/ingitdb"
	"github.com/ingitdb/ingitdb-go/ingitdb/datavalidator"
	"github.com/ingitdb/ingitdb-go/ingitdb/validator"
	"gopkg.in/yaml.v3"
)

func TestSneatProfileIsDataFreeAndPinned(t *testing.T) {
	files, err := SneatProfile("main", ValidationActionSHA, InGitDBCLIVersion)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 4 {
		t.Fatalf("managed file count = %d, want 4", len(files))
	}
	for _, file := range files {
		if strings.HasPrefix(file.Path, "sneat/spaces/") {
			t.Fatalf("onboarding profile contains Space data path %q", file.Path)
		}
	}
	byPath := make(map[string]string, len(files))
	for _, file := range files {
		byPath[file.Path] = file.Content
	}
	definition := byPath["sneat/.collections/spaces/definition.yaml"]
	for _, want := range []string{"data_dir: spaces", `name: "{key}/space.yaml"`, "records_dir: ."} {
		if !strings.Contains(definition, want) {
			t.Fatalf("Space definition missing %q:\n%s", want, definition)
		}
	}
	workflow := byPath[".github/workflows/ingitdb-validation.yml"]
	var parsedWorkflow map[string]any
	if err := yaml.Unmarshal([]byte(workflow), &parsedWorkflow); err != nil {
		t.Fatalf("generated GitHub Actions workflow is invalid YAML: %v\n%s", err, workflow)
	}
	for _, want := range []string{
		"permissions:\n  contents: read",
		"actions/checkout@" + CheckoutActionSHA,
		"ingitdb/ingitdb-action@" + ValidationActionSHA,
		"cli-version: " + InGitDBCLIVersion,
		"database-root: .",
		"cancel-in-progress: false",
	} {
		if !strings.Contains(workflow, want) {
			t.Fatalf("workflow missing %q:\n%s", want, workflow)
		}
	}
}

func TestSneatProfileRejectsMutablePins(t *testing.T) {
	if _, err := SneatProfile("main", "main", InGitDBCLIVersion); err == nil {
		t.Fatal("expected mutable action revision to fail")
	}
	if _, err := SneatProfile("main", ValidationActionSHA, "latest"); err == nil {
		t.Fatal("expected mutable CLI version to fail")
	}
}

func TestSneatProfileIsAcceptedByReleasedInGitDBValidator(t *testing.T) {
	files, err := SneatProfile("main", ValidationActionSHA, InGitDBCLIVersion)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for _, file := range files {
		path := filepath.Join(root, filepath.FromSlash(file.Path))
		directory := filepath.Dir(path)
		if err = os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
		content := []byte(file.Content)
		if err = os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	validateOption := ingitdb.Validate()
	definition, err := validator.ReadDefinition(root, validateOption)
	if err != nil {
		t.Fatalf("released InGitDB validator rejected generated definition: %v", err)
	}
	dataValidator := datavalidator.NewValidator()
	ctx := context.Background()
	result, err := dataValidator.Validate(ctx, root, definition)
	if err != nil {
		t.Fatalf("released InGitDB data validator could not complete: %v", err)
	}
	if result.HasErrors() {
		t.Fatalf("released InGitDB data validator rejected data-free profile: %v", result.Errors())
	}
}
