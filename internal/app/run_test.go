package app_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brettinternet/noon/internal/app"
	"github.com/brettinternet/noon/internal/config"
)

func TestRunSpecSharedPromptFileContainment(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside.md")
	if err := os.WriteFile(outside, []byte("secret prompt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(project, "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	inRepo := filepath.Join(project, "prompts", "review.md")
	if err := os.WriteFile(inRepo, []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Simulate a shared prompt_file replaced with an escaping symlink after load.
	link := filepath.Join(project, "prompts", "swapped.md")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	swapped := "prompts/swapped.md"
	sharedJob := config.Job{
		Name:         "review",
		Shared:       true,
		PromptFile:   &swapped,
		AgentCommand: []string{"claude", "-p"},
		PromptMode:   "stdin",
	}
	if _, err := app.RunSpec(project, sharedJob, nil); err == nil || !strings.Contains(err.Error(), "must stay within the project root") {
		t.Fatalf("RunSpec(shared escaping symlink) = %v, want containment error", err)
	}

	okPath := "prompts/review.md"
	sharedJob.PromptFile = &okPath
	if _, err := app.RunSpec(project, sharedJob, nil); err != nil {
		t.Fatalf("RunSpec(shared in-repo prompt_file) failed: %v", err)
	}

	privateJob := config.Job{
		Name:         "private",
		Shared:       false,
		PromptFile:   &outside,
		AgentCommand: []string{"claude", "-p"},
		PromptMode:   "stdin",
	}
	if _, err := app.RunSpec(project, privateJob, nil); err != nil {
		t.Fatalf("RunSpec(private external prompt_file) failed: %v", err)
	}
}
