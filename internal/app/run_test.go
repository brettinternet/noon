package app_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/noon/internal/app"
	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/store"
	"github.com/charmbracelet/x/ansi"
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

// Spawned jobs and lifecycle hooks must never inherit OSC7577_TOKEN, or they
// could register spoofed terminal resume commands in place of Noon.
func TestJobEnvironmentAndHooksStripOSC7577Token(t *testing.T) {
	project := t.TempDir()
	tokenEntry := ansi.ProgramResumeTokenEnv + "=secret-token-0123456789abcdef"

	env := app.JobEnvironment(project, config.Job{
		Name: "check",
		Env:  map[string]string{ansi.ProgramResumeTokenEnv: "from-job-env", "KEEP": "yes"},
	}, []string{"PATH=/usr/bin:/bin", tokenEntry})
	if slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, ansi.ProgramResumeTokenEnv+"=") }) {
		t.Fatalf("JobEnvironment leaked %s: %v", ansi.ProgramResumeTokenEnv, env)
	}
	if !slices.Contains(env, "KEEP=yes") {
		t.Fatalf("JobEnvironment dropped KEEP=yes: %v", env)
	}

	// Verify FinishRunWithHook also strips OSC7577_TOKEN even if supplied via hookEnvironment.
	stateDir := filepath.Join(t.TempDir(), "state")
	state, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	now := time.Now().UTC()
	projectID, err := state.RegisterProject(project, now)
	if err != nil {
		t.Fatal(err)
	}
	run, err := state.CreateRun(store.NewRun{
		ProjectID: projectID, Job: "check", Trigger: "manual", Digest: "d", Now: now, OwnerPID: os.Getpid(),
	})
	if err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(t.TempDir(), "hook-env.txt")
	job := config.Job{
		Name:      "check",
		CWD:       project,
		OnSuccess: `printf '%s' "${OSC7577_TOKEN:-absent}" > ` + outFile,
	}
	code := 0
	if _, err := app.FinishRunWithHook(state, run, project, job, []string{"PATH=" + os.Getenv("PATH"), tokenEntry}, "", store.Outcome{
		Status: "succeeded", FinishedAt: now, ExitCode: &code,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "absent" {
		t.Fatalf("hook observed %s=%q, want absent", ansi.ProgramResumeTokenEnv, string(got))
	}
}
