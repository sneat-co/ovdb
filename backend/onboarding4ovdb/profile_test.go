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

func TestSneatProfileIsAcceptedByReleasedInGitDBValidator(t *testing.T) {
	files, err := SneatProfile("main", ValidationActionSHA, InGitDBCLIVersion)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for _, file := range files {
		path := filepath.Join(root, filepath.FromSlash(file.Path))
		if err = os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, []byte(file.Content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	definition, err := validator.ReadDefinition(root, ingitdb.Validate())
	if err != nil {
		t.Fatalf("released validator rejected definition: %v", err)
	}
	result, err := datavalidator.NewValidator().Validate(context.Background(), root, definition)
	if err != nil {
		t.Fatalf("released data validator failed: %v", err)
	}
	if result.HasErrors() {
		t.Fatalf("released data validator rejected profile: %v", result.Errors())
	}
}

func TestSneatProfileIsDataFreeAndPinned(t *testing.T) {
	files, err := SneatProfile("main", ValidationActionSHA, InGitDBCLIVersion)
	if err != nil || len(files) != 4 {
		t.Fatalf("profile: files=%d err=%v", len(files), err)
	}
	for _, file := range files {
		if strings.HasPrefix(file.Path, "sneat/spaces/") {
			t.Fatalf("data path %q", file.Path)
		}
	}
	workflow := ""
	for _, file := range files {
		if file.Path == ".github/workflows/ingitdb-validation.yml" {
			workflow = file.Content
		}
	}
	var parsed map[string]any
	if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
		t.Fatalf("workflow YAML: %v", err)
	}
	for _, want := range []string{"permissions:\n  contents: read", "actions/checkout@" + CheckoutActionSHA, "ingitdb/ingitdb-action@" + ValidationActionSHA} {
		if !strings.Contains(workflow, want) {
			t.Fatalf("workflow missing %q", want)
		}
	}
}

func TestSneatProfileRejectsMutablePins(t *testing.T) {
	if _, err := SneatProfile("main", "main", InGitDBCLIVersion); err == nil {
		t.Fatal("expected mutable action revision failure")
	}
	if _, err := SneatProfile("main", ValidationActionSHA, "latest"); err == nil {
		t.Fatal("expected mutable CLI version failure")
	}
}

func TestSneatProfileValidationAndDeterministicWorkflow(t *testing.T) {
	validSHA := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name, branch, action, version string
	}{
		{name: "branch empty", action: validSHA, version: InGitDBCLIVersion},
		{name: "branch multiline", branch: "main\nother", action: validSHA, version: InGitDBCLIVersion},
		{name: "action short", branch: "main", action: "abc", version: InGitDBCLIVersion},
		{name: "action uppercase", branch: "main", action: strings.Repeat("A", 40), version: InGitDBCLIVersion},
		{name: "version invalid", branch: "main", action: validSHA, version: "latest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := SneatProfile(tc.branch, tc.action, tc.version); err == nil {
				t.Fatal("expected profile validation error")
			}
		})
	}
	files, err := SneatProfile("main", validSHA, InGitDBCLIVersion)
	if err != nil || len(files) != 4 {
		t.Fatalf("valid profile: files=%d err=%v", len(files), err)
	}
	if !strings.Contains(files[0].Content+files[1].Content+files[2].Content+files[3].Content, "contents: read") {
		t.Fatal("workflow must request read-only contents permission")
	}
	if !strings.Contains(validationWorkflow("feature/x", validSHA, InGitDBCLIVersion), "'feature/x'") {
		t.Fatal("workflow must quote branch names")
	}
}

func TestOnboardingBranchValidation(t *testing.T) {
	if _, err := OnboardingBranch("bad/id"); err == nil {
		t.Fatal("expected unsafe connection id rejection")
	}
	branch, err := OnboardingBranch("Connection_ABC")
	if err != nil || branch != "openvaultdb/onboard-connection_abc" {
		t.Fatalf("unexpected deterministic branch: %q %v", branch, err)
	}
}

func TestYAMLBranchQuoting(t *testing.T) {
	if got := yamlSingleQuoted("a'b"); got != "'a''b'" {
		t.Fatalf("unexpected YAML quote: %q", got)
	}
}
