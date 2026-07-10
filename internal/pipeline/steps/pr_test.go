package steps

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/scm"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

func TestPRStep_GhNotAvailable(t *testing.T) {
	t.Parallel()
	// Verify the step skips gracefully when the required provider CLI is missing.
	if _, err := exec.LookPath("gh"); err == nil {
		// gh is available on this machine, so we can't force the missing-CLI path here.
		t.Skip("gh is available, skipping unavailable test")
	}

	dir := t.TempDir()
	ag := &mockAgent{name: "test"}
	sctx := newTestContextWithDBRecords(t, ag, dir, "abc", "def", config.Commands{})

	step := &PRStep{}
	outcome, err := step.Execute(sctx)
	if err != nil {
		t.Fatalf("expected skip when gh is unavailable, got: %v", err)
	}
	if outcome.NeedsApproval {
		t.Fatal("expected no approval when PR step skips")
	}
	if !outcome.Skipped {
		t.Fatal("expected skipped outcome when PR step skips")
	}
}

func TestPRStep_UpdatesExistingPR(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	env, logFile := fakeGH(t, "https://github.com/test/repo/pull/42")

	ag := &mockAgent{name: "test"}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env

	step := &PRStep{}
	outcome, err := step.Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.NeedsApproval {
		t.Error("pr step should never need approval")
	}

	// Verify gh pr edit was called to update the PR body
	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	ghLog := string(logData)
	if !strings.Contains(ghLog, "pr edit") {
		t.Errorf("expected gh pr edit to be called, got:\n%s", ghLog)
	}
	if !strings.Contains(ghLog, "--body") {
		t.Errorf("expected --body flag in gh pr edit, got:\n%s", ghLog)
	}

	// Verify PR URL was stored
	run, err := sctx.DB.GetRun(sctx.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.PRURL == nil || *run.PRURL != "https://github.com/test/repo/pull/42" {
		t.Errorf("PR URL = %v, want https://github.com/test/repo/pull/42", run.PRURL)
	}
}

func TestPRStep_BitbucketUpdatesExistingPR(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	api := newFakeBitbucketPRAPI(t, 42, "https://bitbucket.org/test/repo/pull-requests/42")

	ag := &mockAgent{name: "test"}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = fakeBitbucketEnv(api.server.URL)
	sctx.Repo.UpstreamURL = "https://bitbucket.org/test/repo.git"

	step := &PRStep{}
	outcome, err := step.Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.NeedsApproval {
		t.Fatal("bitbucket PR step should never need approval")
	}
	if api.listCalls != 1 {
		t.Fatalf("list calls = %d, want 1", api.listCalls)
	}
	if api.updateCalls != 1 {
		t.Fatalf("update calls = %d, want 1", api.updateCalls)
	}
	if api.createCalls != 0 {
		t.Fatalf("create calls = %d, want 0", api.createCalls)
	}
	if api.lastAuthHeader == "" {
		t.Fatal("expected Authorization header for Bitbucket API")
	}
	if !strings.Contains(api.lastUpdateBody, "title") || !strings.Contains(api.lastUpdateBody, "description") {
		t.Fatalf("expected Bitbucket PR update payload to include title and description, got %q", api.lastUpdateBody)
	}

	run, err := sctx.DB.GetRun(sctx.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.PRURL == nil || *run.PRURL != "https://bitbucket.org/test/repo/pull-requests/42" {
		t.Fatalf("PR URL = %v, want Bitbucket PR URL", run.PRURL)
	}
}

func TestPRStep_BitbucketUpdatesExistingPRWithoutHTMLLink(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	api := newFakeBitbucketPRAPI(t, 42, "https://bitbucket.org/test/repo/pull-requests/42")
	api.existingPRURL = "https://bitbucket.org/test/repo/pull-requests/42"
	api.createdPRURL = ""

	ag := &mockAgent{name: "test"}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = fakeBitbucketEnv(api.server.URL)
	sctx.Repo.UpstreamURL = "https://bitbucket.org/test/repo.git"
	api.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.lastAuthHeader = r.Header.Get("Authorization")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/2.0/repositories/test/repo/pullrequests":
			api.listCalls++
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"values":[{"id":%d,"links":{"html":{"href":%q}}}]}`,
				api.existingPRID,
				api.existingPRURL,
			)
		case r.Method == http.MethodPut && r.URL.Path == fmt.Sprintf("/2.0/repositories/test/repo/pullrequests/%d", api.existingPRID):
			api.updateCalls++
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read update body: %v", err)
			}
			api.lastUpdateBody = string(body)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":%d}`,
				api.existingPRID,
			)
		default:
			t.Fatalf("unexpected Bitbucket PR API request: %s %s", r.Method, r.URL.String())
		}
	})

	step := &PRStep{}
	outcome, err := step.Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.NeedsApproval {
		t.Fatal("bitbucket PR step should never need approval")
	}
	if api.listCalls != 1 {
		t.Fatalf("list calls = %d, want 1", api.listCalls)
	}
	if api.updateCalls != 1 {
		t.Fatalf("update calls = %d, want 1", api.updateCalls)
	}
	if api.createCalls != 0 {
		t.Fatalf("create calls = %d, want 0", api.createCalls)
	}
	if outcome.PRURL != api.existingPRURL {
		t.Fatalf("outcome PR URL = %q, want %q", outcome.PRURL, api.existingPRURL)
	}

	run, err := sctx.DB.GetRun(sctx.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.PRURL == nil || *run.PRURL != api.existingPRURL {
		t.Fatalf("PR URL = %v, want %q", run.PRURL, api.existingPRURL)
	}
}

func TestPRStep_ZeroBaseSHA(t *testing.T) {
	t.Parallel()
	// New branch scenario: baseSHA is all-zeros, commit log should still work
	dir := t.TempDir()
	gitCmd(t, dir, "init")
	gitCmd(t, dir, "config", "user.name", "test")
	gitCmd(t, dir, "config", "user.email", "test@test.com")
	gitCmd(t, dir, "checkout", "-b", "main")
	os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base"), 0o644)
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "base commit")

	gitCmd(t, dir, "checkout", "-b", "feature")
	os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature"), 0o644)
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "add feature")
	headSHA := gitCmd(t, dir, "rev-parse", "HEAD")

	env, logFile := fakeGH(t, "")

	ag := &mockAgent{name: "test"}
	zeroSHA := "0000000000000000000000000000000000000000"
	sctx := newTestContextWithDBRecords(t, ag, dir, zeroSHA, headSHA, config.Commands{})
	sctx.Env = env

	step := &PRStep{}
	outcome, err := step.Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.NeedsApproval {
		t.Error("pr step should never need approval")
	}

	// Verify gh pr create was called (not blocked by zero SHA)
	logData, _ := os.ReadFile(logFile)
	if !strings.Contains(string(logData), "pr create") {
		t.Errorf("expected gh pr create, got:\n%s", logData)
	}
}

func TestPRStep_CreatesNewPR(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	// No existing PR - pr view returns exit 1
	env, logFile := fakeGH(t, "")

	findings := `{"findings":[],"summary":"clean","risk_level":"medium","risk_rationale":"touches critical error handling"}`
	ag := &mockAgent{name: "test"}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env
	reviewStep, err := sctx.DB.InsertStepResult(sctx.Run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	if err := sctx.DB.UpdateStepStatus(reviewStep.ID, types.StepStatusCompleted); err != nil {
		t.Fatal(err)
	}
	if err := sctx.DB.SetStepFindings(reviewStep.ID, findings); err != nil {
		t.Fatal(err)
	}

	step := &PRStep{}
	outcome, err := step.Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.NeedsApproval {
		t.Error("pr step should never need approval")
	}

	// Verify gh pr create was called
	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	ghLog := string(logData)
	if !strings.Contains(ghLog, "pr create") {
		t.Errorf("expected gh pr create to be called, got:\n%s", ghLog)
	}
	if !strings.Contains(ghLog, "--title Add feature --") {
		t.Fatalf("expected fallback PR title to capitalize first letter, got:\n%s", ghLog)
	}
	// PR body should only contain Changes section with commit enumeration
	if !strings.Contains(ghLog, "## Changes") {
		t.Fatalf("expected PR body to contain ## Changes section, got:\n%s", ghLog)
	}
	// No other sections should be present
	for _, unwanted := range []string{"## Intent", "## Risk Assessment", "## Testing", "## Pipeline"} {
		if strings.Contains(ghLog, unwanted) {
			t.Fatalf("PR body should not contain %q section:\n%s", unwanted, ghLog)
		}
	}

	// Verify PR URL was stored
	run, err := sctx.DB.GetRun(sctx.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.PRURL == nil || *run.PRURL != "https://github.com/test/repo/pull/99" {
		t.Errorf("PR URL = %v, want https://github.com/test/repo/pull/99", run.PRURL)
	}
}

func TestPRStep_GitHubForkCreatesParentPRWithForkHead(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	env, logFile := fakeGH(t, "")
	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			payload := json.RawMessage(`{"title":"fix: route fork prs","body":"## Summary\n\n- open fork PR against parent"}`)
			return &agent.Result{Output: payload}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env
	sctx.Repo.UpstreamURL = "https://github.com/parent-owner/no-mistakes.git"
	sctx.Repo.ForkURL = "https://github.com/fork-owner/no-mistakes.git"
	sctx.Run.Branch = "refs/heads/feature"

	step := &PRStep{}
	if _, err := step.Execute(sctx); err != nil {
		t.Fatal(err)
	}

	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	ghLog := string(logData)
	if !strings.Contains(ghLog, "pr list --head feature --base main --repo parent-owner/no-mistakes --state open --json number,url,headRefName,headRepositoryOwner") {
		t.Fatalf("expected PR lookup to use parent repo and bare head branch, got:\n%s", ghLog)
	}
	if strings.Contains(ghLog, "pr list --head fork-owner:feature") {
		t.Fatalf("PR lookup used unsupported owner-qualified --head, got:\n%s", ghLog)
	}
	if !strings.Contains(ghLog, "pr create --head fork-owner:feature --base main --repo parent-owner/no-mistakes") {
		t.Fatalf("expected PR create to target parent repo with fork owner head, got:\n%s", ghLog)
	}
	if strings.Contains(ghLog, "--repo fork-owner/no-mistakes") {
		t.Fatalf("expected no self-PR against fork repo, got:\n%s", ghLog)
	}
	if strings.Contains(ghLog, "pr create --head feature --") {
		t.Fatalf("expected PR create to avoid bare fork head, got:\n%s", ghLog)
	}
}

func TestPRStep_BitbucketCreatesNewPR(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	api := newFakeBitbucketPRAPI(t, 0, "")

	findings := `{"findings":[],"summary":"clean","risk_level":"medium","risk_rationale":"touches critical error handling"}`
	ag := &mockAgent{name: "test"}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = fakeBitbucketEnv(api.server.URL)
	sctx.Repo.UpstreamURL = "https://bitbucket.org/test/repo.git"
	reviewStep, err := sctx.DB.InsertStepResult(sctx.Run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	if err := sctx.DB.UpdateStepStatus(reviewStep.ID, types.StepStatusCompleted); err != nil {
		t.Fatal(err)
	}
	if err := sctx.DB.SetStepFindings(reviewStep.ID, findings); err != nil {
		t.Fatal(err)
	}

	step := &PRStep{}
	outcome, err := step.Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.NeedsApproval {
		t.Fatal("bitbucket PR step should never need approval")
	}
	if api.listCalls != 1 {
		t.Fatalf("list calls = %d, want 1", api.listCalls)
	}
	if api.createCalls != 1 {
		t.Fatalf("create calls = %d, want 1", api.createCalls)
	}
	if api.updateCalls != 0 {
		t.Fatalf("update calls = %d, want 0", api.updateCalls)
	}
	if !strings.Contains(api.lastCreateBody, `"source"`) || !strings.Contains(api.lastCreateBody, `"destination"`) {
		t.Fatalf("expected Bitbucket PR create payload to include source and destination, got %q", api.lastCreateBody)
	}

	run, err := sctx.DB.GetRun(sctx.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.PRURL == nil || *run.PRURL != api.createdPRURL {
		t.Fatalf("PR URL = %v, want %q", run.PRURL, api.createdPRURL)
	}
}

func TestPRStep_BitbucketCreatesNewPRWithoutHTMLLink(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	api := newFakeBitbucketPRAPI(t, 0, "")
	api.createdPRURL = ""

	findings := `{"findings":[],"summary":"clean","risk_level":"medium","risk_rationale":"touches critical error handling"}`
	ag := &mockAgent{name: "test"}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = fakeBitbucketEnv(api.server.URL)
	sctx.Repo.UpstreamURL = "https://bitbucket.org/test/repo.git"
	reviewStep, err := sctx.DB.InsertStepResult(sctx.Run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	if err := sctx.DB.UpdateStepStatus(reviewStep.ID, types.StepStatusCompleted); err != nil {
		t.Fatal(err)
	}
	if err := sctx.DB.SetStepFindings(reviewStep.ID, findings); err != nil {
		t.Fatal(err)
	}
	api.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.lastAuthHeader = r.Header.Get("Authorization")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/2.0/repositories/test/repo/pullrequests":
			api.listCalls++
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"values":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/2.0/repositories/test/repo/pullrequests":
			api.createCalls++
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read create body: %v", err)
			}
			api.lastCreateBody = string(body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id":99}`)
		default:
			t.Fatalf("unexpected Bitbucket PR API request: %s %s", r.Method, r.URL.String())
		}
	})

	step := &PRStep{}
	outcome, err := step.Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.NeedsApproval {
		t.Fatal("bitbucket PR step should never need approval")
	}
	if outcome.PRURL != "https://bitbucket.org/test/repo/pull-requests/99" {
		t.Fatalf("PR URL = %q, want derived Bitbucket PR URL", outcome.PRURL)
	}

	run, err := sctx.DB.GetRun(sctx.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.PRURL == nil || *run.PRURL != "https://bitbucket.org/test/repo/pull-requests/99" {
		t.Fatalf("PR URL = %v, want derived Bitbucket PR URL", run.PRURL)
	}
}

func TestPRStep_BitbucketMissingEnvSkipsBeforeBuildingContent(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	ag := &mockAgent{name: "test"}
	sctx := newTestContext(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Repo.UpstreamURL = "https://bitbucket.org/test/repo.git"

	step := &PRStep{}
	outcome, err := step.Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.NeedsApproval {
		t.Fatal("bitbucket PR step should never need approval")
	}
	if len(ag.calls) != 0 {
		t.Fatalf("expected Bitbucket PR step to skip before building content, got %d agent calls", len(ag.calls))
	}
}

func TestPRStep_BitbucketUsesProcessEnvWhenStepEnvIsNil(t *testing.T) {
	dir, baseSHA, headSHA := setupGitRepo(t)
	api := newFakeBitbucketPRAPI(t, 0, "")
	t.Setenv("NO_MISTAKES_BITBUCKET_EMAIL", "test@example.com")
	t.Setenv("NO_MISTAKES_BITBUCKET_API_TOKEN", "test-token")
	t.Setenv("NO_MISTAKES_BITBUCKET_API_BASE_URL", api.server.URL)

	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			payload := json.RawMessage(`{"title":"fix: process env bitbucket pr","body":"## Summary\n\n- create PR via process env"}`)
			return &agent.Result{Output: payload}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Repo.UpstreamURL = "https://bitbucket.org/test/repo.git"

	step := &PRStep{}
	outcome, err := step.Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.NeedsApproval {
		t.Fatal("bitbucket PR step should never need approval")
	}
	if outcome.PRURL != api.createdPRURL {
		t.Fatalf("PR URL = %q, want %q", outcome.PRURL, api.createdPRURL)
	}
	if api.createCalls != 1 {
		t.Fatalf("expected Bitbucket PR create API to be called once, got %d", api.createCalls)
	}
}

func TestPRStep_UsesAgentGeneratedTitleAndBody(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	env, logFile := fakeGH(t, "")

	findings := `{"findings":[],"summary":"clean","risk_level":"medium","risk_rationale":"touches critical error handling"}`

	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			payload := json.RawMessage(`{"title":"fix: improve pipeline header UX","body":"## Summary\n\n- keep branch status readable\n- fix footer truncation"}`)
			return &agent.Result{Output: payload}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env
	reviewStep, err := sctx.DB.InsertStepResult(sctx.Run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	if err := sctx.DB.UpdateStepStatus(reviewStep.ID, types.StepStatusCompleted); err != nil {
		t.Fatal(err)
	}
	if err := sctx.DB.SetStepFindings(reviewStep.ID, findings); err != nil {
		t.Fatal(err)
	}

	step := &PRStep{}
	if _, err := step.Execute(sctx); err != nil {
		t.Fatal(err)
	}
	if len(ag.calls) != 1 {
		t.Fatalf("expected 1 agent call, got %d", len(ag.calls))
	}

	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	ghLog := string(logData)
	// The agent's conventional commit prefix should be stripped and title capitalized
	if !strings.Contains(ghLog, "--title Improve pipeline header UX --") {
		t.Fatalf("expected generated PR title with prefix stripped, got:\n%s", ghLog)
	}
	if !strings.Contains(ghLog, "keep branch status readable") {
		t.Fatalf("expected generated PR body in gh call, got:\n%s", ghLog)
	}
	// PR body should not contain Risk Assessment or other generated sections
	for _, unwanted := range []string{"## Risk Assessment", "## Intent", "## Testing", "## Pipeline"} {
		if strings.Contains(ghLog, unwanted) {
			t.Fatalf("PR body should not contain %q section:\n%s", unwanted, ghLog)
		}
	}
	if strings.Contains(ghLog, "--title feature") {
		t.Fatalf("expected PR title to avoid raw branch name, got:\n%s", ghLog)
	}
}

func TestPRStep_AppendsTestingSectionFromTestStep(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	env, logFile := fakeGH(t, "")

	reviewFindings := `{"findings":[],"summary":"clean","risk_level":"medium","risk_rationale":"touches critical error handling"}`
	testRound1 := `{"findings":[{"id":"test-1","severity":"error","file":"pkg/handler_test.go","line":42,"description":"expected 429 got 200"}],"summary":"1 failure"}`

	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			payload := json.RawMessage(`{"title":"fix: improve pipeline header UX","body":"## Summary\n\n- keep branch status readable\n- fix footer truncation"}`)
			return &agent.Result{Output: payload}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env

	reviewStep, err := sctx.DB.InsertStepResult(sctx.Run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	if err := sctx.DB.UpdateStepStatus(reviewStep.ID, types.StepStatusCompleted); err != nil {
		t.Fatal(err)
	}
	if err := sctx.DB.SetStepFindings(reviewStep.ID, reviewFindings); err != nil {
		t.Fatal(err)
	}
	if _, err := sctx.DB.InsertStepRound(reviewStep.ID, 1, "initial", &reviewFindings, nil, 500); err != nil {
		t.Fatal(err)
	}

	testStep, err := sctx.DB.InsertStepResult(sctx.Run.ID, types.StepTest)
	if err != nil {
		t.Fatal(err)
	}
	if err := sctx.DB.UpdateStepStatus(testStep.ID, types.StepStatusCompleted); err != nil {
		t.Fatal(err)
	}
	if _, err := sctx.DB.InsertStepRound(testStep.ID, 1, "initial", &testRound1, nil, 800); err != nil {
		t.Fatal(err)
	}
	if _, err := sctx.DB.InsertStepRound(testStep.ID, 2, "auto_fix", nil, nil, 600); err != nil {
		t.Fatal(err)
	}

	step := &PRStep{}
	if _, err := step.Execute(sctx); err != nil {
		t.Fatal(err)
	}

	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	ghLog := string(logData)

	// PR body should contain the agent's body content
	if !strings.Contains(ghLog, "keep branch status readable") {
		t.Fatalf("expected PR body to contain agent's body content, got:\n%s", ghLog)
	}
	// No generated sections should be present
	for _, unwanted := range []string{"## Risk Assessment", "## Testing", "## Pipeline", "## Intent"} {
		if strings.Contains(ghLog, unwanted) {
			t.Fatalf("PR body should not contain %q section:\n%s", unwanted, ghLog)
		}
	}
}

func TestPRStep_UnwrapsNestedJSONBody(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	env, logFile := fakeGH(t, "")

	// Agent returns body as the serialized prContent JSON (the bug LLMs sometimes produce).
	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			payload := json.RawMessage(`{"title":"fix: improve pipeline header UX","body":"{\"title\":\"fix: improve pipeline header UX\",\"body\":\"## Summary\\n\\n- keep branch status readable\\n- fix footer truncation\"}"}`)
			return &agent.Result{Output: payload}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env

	step := &PRStep{}
	if _, err := step.Execute(sctx); err != nil {
		t.Fatal(err)
	}

	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	ghLog := string(logData)

	// The guard should unwrap the nested body and use the real markdown.
	if !strings.Contains(ghLog, "keep branch status readable") {
		t.Fatalf("expected unwrapped PR body in gh call, got:\n%s", ghLog)
	}
	if strings.Contains(ghLog, `"title"`) {
		t.Fatalf("expected JSON wrapper to be stripped from PR body, got:\n%s", ghLog)
	}
}

func TestUnwrapNestedPRBody(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "empty string", body: "", want: ""},
		{name: "plain markdown", body: "## Summary\n\n- bullet one", want: "## Summary\n\n- bullet one"},
		{name: "invalid JSON starting with brace", body: "{not valid json", want: "{not valid json"},
		{name: "valid JSON but empty nested body", body: `{"title":"fix: stuff","body":""}`, want: `{"title":"fix: stuff","body":""}`},
		{name: "nested JSON body is unwrapped", body: `{"title":"fix: stuff","body":"## Summary\n\n- real body"}`, want: "## Summary\n\n- real body"},
		{name: "nested JSON body with whitespace", body: `{"title":"fix: stuff","body":"  ## Summary  "}`, want: "## Summary"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := unwrapNestedPRBody(tt.body)
			if got != tt.want {
				t.Errorf("unwrapNestedPRBody(%q) = %q, want %q", tt.body, got, tt.want)
			}
		})
	}
}

func TestAppendGeneratedSections_StripsAgentGeneratedSections(t *testing.T) {
	body := "## Summary\n\n- improve PR descriptions\n\n## Testing\n\n- model-added testing\n\n## Risk Assessment\n\nold risk\n\n## Pipeline\n\nold pipeline"

	got := appendGeneratedSections(
		body,
		"real risk",
		"## Testing\n\n- deterministic testing",
		"## Pipeline\n\n- deterministic pipeline",
	)

	if strings.Count(got, "## Testing") != 1 {
		t.Fatalf("expected one Testing section, got:\n%s", got)
	}
	if strings.Count(got, "## Risk Assessment") != 1 {
		t.Fatalf("expected one Risk Assessment section, got:\n%s", got)
	}
	if strings.Count(got, "## Pipeline") != 1 {
		t.Fatalf("expected one Pipeline section, got:\n%s", got)
	}
	if strings.Contains(got, "model-added testing") || strings.Contains(got, "old risk") || strings.Contains(got, "old pipeline") {
		t.Fatalf("expected generated sections to replace agent-provided ones, got:\n%s", got)
	}
}

func TestAssemblePRBody_NoLimitKeepsEverything(t *testing.T) {
	t.Parallel()
	got := assemblePRBody("## Changes\n\n- add Bar()", 0)

	if !strings.Contains(got, "## Changes") {
		t.Fatalf("body missing ## Changes section:\n%s", got)
	}
	// Body should only contain Changes section - no other sections
	for _, unwanted := range []string{"## Intent", "## Risk Assessment", "## Testing", "## Pipeline"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("body should not contain %q section:\n%s", unwanted, got)
		}
	}
}

func TestAssemblePRBody_ClampPreservesChangesSection(t *testing.T) {
	t.Parallel()
	limit := scm.MaxPRBodyChars(scm.ProviderAzureDevOps) // 4000

	// A body that exceeds the limit
	body := "## Changes\n\n- add Bar() helper\n\n" + strings.Repeat("extra detail line\n", 300)

	got := assemblePRBody(body, limit)

	if scm.PRBodyLen(got) > limit {
		t.Fatalf("assembled body = %d units, want <= %d", scm.PRBodyLen(got), limit)
	}
	// Changes section should still be present
	if !strings.Contains(got, "## Changes") {
		t.Fatalf("budgeted body dropped required content ## Changes:\n%s", got)
	}
}

func TestAssemblePRBody_ClampsWhenBodyExceedsCap(t *testing.T) {
	t.Parallel()
	// A body so long that it overruns the cap. The clamp backstop must keep it within budget.
	body := "## Changes\n\n- add Bar()\n\n" + strings.Repeat("x", 6000)
	limit := scm.MaxPRBodyChars(scm.ProviderAzureDevOps)

	got := assemblePRBody(body, limit)

	if scm.PRBodyLen(got) > limit {
		t.Fatalf("clamped body = %d units, want <= %d", scm.PRBodyLen(got), limit)
	}
}

func prTruncationTail() string {
	// Mirror of scm's truncation marker for assertions; kept here so the test
	// reads naturally without exporting the constant.
	return "(description truncated)"
}

func TestPRBodyBudgetPromptSection(t *testing.T) {
	t.Parallel()
	if got := prBodyBudgetPromptSection(0); got != "" {
		t.Fatalf("prBodyBudgetPromptSection(0) = %q, want empty", got)
	}
	got := prBodyBudgetPromptSection(4000)
	if !strings.Contains(got, "4000 characters") || !strings.Contains(got, "Changes") {
		t.Fatalf("prBodyBudgetPromptSection(4000) missing budget guidance: %q", got)
	}
}

func TestAppendGeneratedSections_StripsCommonHeadingVariants(t *testing.T) {
	body := "## Summary\n\n- improve PR descriptions\n\n## tests:\n\n- model-added testing\n\n## risk assessment\n\nold risk\n\n## Pipeline:\n\nold pipeline"

	got := appendGeneratedSections(
		body,
		"real risk",
		"## Testing\n\n- deterministic testing",
		"## Pipeline\n\n- deterministic pipeline",
	)

	if strings.Contains(got, "model-added testing") || strings.Contains(got, "old risk") || strings.Contains(got, "old pipeline") {
		t.Fatalf("expected generated heading variants to be replaced, got:\n%s", got)
	}
	if strings.Count(got, "## Testing") != 1 {
		t.Fatalf("expected one normalized Testing section, got:\n%s", got)
	}
	if strings.Count(got, "## Risk Assessment") != 1 {
		t.Fatalf("expected one normalized Risk Assessment section, got:\n%s", got)
	}
	if strings.Count(got, "## Pipeline") != 1 {
		t.Fatalf("expected one normalized Pipeline section, got:\n%s", got)
	}
}

func TestAppendGeneratedSections_LeavesUnderLimitBodyByteIdentical(t *testing.T) {
	body := "## Changes\n\n- improve PR descriptions"
	riskLine := "✅ Low: deterministic PR body assembly only"
	testingMD := "## Testing\n\n- go test ./internal/pipeline/steps"
	pipelineMD := pipelineMarkdownForTest("review round 001 stayed small", "review round 002 stayed small")

	got := appendGeneratedSections(body, riskLine, testingMD, pipelineMD)
	want := body + "\n\n## Risk Assessment\n\n" + riskLine + "\n\n" + testingMD + "\n\n" + pipelineMD

	if got != want {
		t.Fatalf("expected under-limit body to be byte-identical\nwant:\n%s\n\ngot:\n%s", want, got)
	}
}

func TestAppendGeneratedSections_TruncatesPipelineUpdatesBeforeGitHubLimit(t *testing.T) {
	body := "## Changes\n\n- essential summary survives\n\n" + strings.Repeat("essential details stay intact\n", 350)
	riskLine := "✅ Low: generated PR body length guard only"
	testingMD := "## Testing\n\n- go test ./internal/pipeline/steps"
	rounds := make([]string, 0, 160)
	for i := 1; i <= 160; i++ {
		rounds = append(rounds, fmt.Sprintf("review round %03d - %s", i, strings.Repeat("x", 700)))
	}
	pipelineMD := pipelineMarkdownForTest(rounds...)

	got := appendGeneratedSections(body, riskLine, testingMD, pipelineMD)

	assertGitHubBodyLimitForTest(t, got)
	if !strings.Contains(got, "essential summary survives") || !strings.Contains(got, riskLine) || !strings.Contains(got, testingMD) {
		t.Fatalf("expected essential sections to survive intact, got:\n%s", got)
	}
	if !strings.Contains(got, "earlier update rounds omitted to keep the PR body within GitHub's 65536-char limit") {
		t.Fatalf("expected pipeline omission marker, got:\n%s", got)
	}
	if strings.Contains(got, "review round 001") {
		t.Fatalf("expected oldest pipeline update to be omitted, got:\n%s", got)
	}
	if !strings.Contains(got, "review round 160") {
		t.Fatalf("expected newest pipeline update to be retained, got:\n%s", got)
	}
	assertNoPartialRoundLinesForTest(t, got, rounds)
	if strings.Count(got, "<details>") != strings.Count(got, "</details>") {
		t.Fatalf("expected details tags to remain balanced, got:\n%s", got)
	}
}

func TestAppendGeneratedSections_ExtremePipelineOverflowStillFitsLimit(t *testing.T) {
	body := "## Changes\n\n- essential summary survives"
	rounds := make([]string, 0, 1000)
	for i := 1; i <= 1000; i++ {
		rounds = append(rounds, fmt.Sprintf("review round %04d - %s", i, strings.Repeat("x", 2000)))
	}

	got := appendGeneratedSections(body, "", "", pipelineMarkdownForTest(rounds...))

	assertGitHubBodyLimitForTest(t, got)
	if !strings.Contains(got, "essential summary survives") {
		t.Fatalf("expected essential summary to survive, got:\n%s", got)
	}
	if !strings.Contains(got, "earlier update rounds omitted") {
		t.Fatalf("expected omission marker in extreme overflow case, got:\n%s", got)
	}
	assertNoPartialRoundLinesForTest(t, got, rounds)
}

func TestAppendGeneratedSections_TruncatesOversizedLatestPipelineUpdate(t *testing.T) {
	body := "## Changes\n\n- essential summary survives"
	latest := "review round 003 - newest oversized update\n" + strings.Repeat("latest detail line stays whole\n", 3000)

	got := appendGeneratedSections(
		body,
		"✅ Low: generated PR body length guard only",
		"## Testing\n\n- go test ./internal/pipeline/steps",
		pipelineMarkdownForTest(
			"review round 001 - older update",
			"review round 002 - older update",
			latest,
		),
	)

	assertGitHubBodyLimitForTest(t, got)
	if !strings.Contains(got, "2 earlier update rounds omitted") {
		t.Fatalf("expected only earlier pipeline updates to be omitted, got:\n%s", got)
	}
	if strings.Contains(got, "3 earlier update rounds omitted") {
		t.Fatalf("expected latest pipeline update to be retained, got:\n%s", got)
	}
	if strings.Contains(got, "review round 001") || strings.Contains(got, "review round 002") {
		t.Fatalf("expected older pipeline updates to be omitted, got:\n%s", got)
	}
	if !strings.Contains(got, "review round 003 - newest oversized update") {
		t.Fatalf("expected newest pipeline update heading to survive, got:\n%s", got)
	}
	if !strings.Contains(got, "latest pipeline update truncated") {
		t.Fatalf("expected latest pipeline update truncation marker, got:\n%s", got)
	}
	if strings.Count(got, "<details>") != strings.Count(got, "</details>") {
		t.Fatalf("expected details tags to remain balanced, got:\n%s", got)
	}
	for _, line := range strings.Split(got, "\n") {
		if strings.Contains(line, "latest detail") && line != "latest detail line stays whole" {
			t.Fatalf("latest update was truncated mid-line: %q", line)
		}
	}

	single := appendGeneratedSections(body, "", "", pipelineMarkdownForTest(latest))
	assertGitHubBodyLimitForTest(t, single)
	if strings.Contains(single, "earlier update") {
		t.Fatalf("expected single latest update not to be labeled as omitted earlier history, got:\n%s", single)
	}
	if !strings.Contains(single, "review round 003 - newest oversized update") {
		t.Fatalf("expected single latest pipeline update heading to survive, got:\n%s", single)
	}
	if !strings.Contains(single, "latest pipeline update truncated") {
		t.Fatalf("expected single latest pipeline update truncation marker, got:\n%s", single)
	}
}

func TestAppendGeneratedSections_TruncatesSingleLineLatestPipelineUpdate(t *testing.T) {
	body := "## Changes\n\n- essential summary survives"
	latest := "review round 001 - newest single-line oversized update " + strings.Repeat("x", maxPullRequestBodyBytes)

	got := appendGeneratedSections(body, "", "", pipelineMarkdownForTest(latest))

	assertGitHubBodyLimitForTest(t, got)
	if strings.Contains(got, "earlier update") {
		t.Fatalf("expected single latest update not to be labeled as omitted earlier history, got:\n%s", got)
	}
	if !strings.Contains(got, "review round 001 - newest single-line oversized update") {
		t.Fatalf("expected bounded latest pipeline update excerpt to survive, got:\n%s", got)
	}
	if !strings.Contains(got, "latest pipeline update truncated") {
		t.Fatalf("expected latest pipeline update truncation marker, got:\n%s", got)
	}
}

func TestAppendGeneratedSections_TrimsBodyToKeepPipelineOmissionMarker(t *testing.T) {
	baseBody := "## Changes\n\n- essential summary survives\n\n"
	riskLine := "✅ Low: generated PR body length guard only"
	testingMD := "## Testing\n\n- go test ./internal/pipeline/steps"
	generatedSections := generatedEssentialSections(riskLine, testingMD)
	targetPrefixLen := maxPullRequestBodyBytes - len("\n\n") - 10
	fillerLen := targetPrefixLen - len(baseBody) - len(generatedSections)
	if fillerLen <= 0 {
		t.Fatalf("test setup produced invalid filler length %d", fillerLen)
	}
	body := baseBody + strings.Repeat("x", fillerLen)
	rounds := make([]string, 0, 200)
	for i := 1; i <= 200; i++ {
		rounds = append(rounds, fmt.Sprintf("review round %03d - %s", i, strings.Repeat("x", 700)))
	}

	got := appendGeneratedSections(body, riskLine, testingMD, pipelineMarkdownForTest(rounds...))

	assertGitHubBodyLimitForTest(t, got)
	for _, want := range []string{
		"essential summary survives",
		"body truncated to keep the PR body within GitHub's 65536-char limit",
		"## Risk Assessment",
		riskLine,
		"## Testing",
		"go test ./internal/pipeline/steps",
		"## Pipeline",
		"earlier update rounds omitted",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected truncated PR body to contain %q, got:\n%s", want, got)
		}
	}
}

func TestAppendGeneratedSections_TrimsBodyToKeepLatestPipelineUpdate(t *testing.T) {
	baseBody := "## Changes\n\n- essential summary survives\n\n"
	riskLine := "✅ Low: generated PR body length guard only"
	testingMD := "## Testing\n\n- go test ./internal/pipeline/steps"
	generatedSections := generatedEssentialSections(riskLine, testingMD)
	minPipeline := minimumPipelineOmissionSection(pipelineMarkdownForTest(
		"review round 001 - older update",
		"review round 002 - newest update "+strings.Repeat("x", 2000),
	))
	targetPrefixLen := maxPullRequestBodyBytes - len("\n\n") - len(minPipeline)
	fillerLen := targetPrefixLen + 500 - len(baseBody) - len(generatedSections)
	if fillerLen <= 0 {
		t.Fatalf("test setup produced invalid filler length %d", fillerLen)
	}
	body := baseBody + strings.Repeat("filler line keeps body truncatable\n", fillerLen/len("filler line keeps body truncatable\n")+1)

	got := appendGeneratedSections(
		body,
		riskLine,
		testingMD,
		pipelineMarkdownForTest(
			"review round 001 - older update",
			"review round 002 - newest update "+strings.Repeat("x", 2000),
		),
	)

	assertGitHubBodyLimitForTest(t, got)
	if strings.Contains(got, "2 earlier update rounds omitted") {
		t.Fatalf("expected latest pipeline update not to be counted as omitted, got:\n%s", got)
	}
	if !strings.Contains(got, "1 earlier update round omitted") {
		t.Fatalf("expected only earlier pipeline update to be omitted, got:\n%s", got)
	}
	if !strings.Contains(got, "review round 002 - newest update") {
		t.Fatalf("expected newest pipeline update excerpt to survive, got:\n%s", got)
	}
	if !strings.Contains(got, "latest pipeline update truncated") {
		t.Fatalf("expected latest pipeline update truncation marker, got:\n%s", got)
	}
	for _, want := range []string{
		"essential summary survives",
		"## Risk Assessment",
		riskLine,
		"## Testing",
		"go test ./internal/pipeline/steps",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected truncated PR body to contain %q, got:\n%s", want, got)
		}
	}
}

func TestBuildPRBody_TrimsOversizedLaterSectionWithoutDroppingSmallEssentials(t *testing.T) {
	body := strings.Join([]string{
		"## Changes",
		"",
		"- essential summary survives",
		"",
		"## Validation Notes",
		"",
		strings.Repeat("validation output stays truncatable\n", 3000),
	}, "\n")

	got := buildPRBody(body)

	// Body should contain Changes section
	if !strings.Contains(got, "## Changes") {
		t.Fatalf("expected PR body to contain ## Changes, got:\n%s", got)
	}
	// Validation Notes is not a generated section, so it should be preserved
	if !strings.Contains(got, "## Validation Notes") {
		t.Fatalf("expected PR body to keep ## Validation Notes section, got:\n%s", got)
	}
	// No generated sections should be present
	for _, unwanted := range []string{"## Intent", "## Risk Assessment", "## Testing", "## Pipeline"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("body should not contain %q section:\n%s", unwanted, got)
		}
	}
}

func TestAppendGeneratedSections_TruncatesUTF8OnValidBoundary(t *testing.T) {
	marker := essentialPRBodyTruncationMarker()
	got := truncateTextAtLineBoundary(strings.Repeat("界", 10), len("\n\n")+len(marker)+1, marker)
	if !utf8.ValidString(got) {
		t.Fatalf("expected direct body truncation to remain valid UTF-8")
	}

	marker = pipelineLatestUpdateTruncationMarker()
	got = truncatePipelineUpdateAtLineBoundary(strings.Repeat("界", 10), len("\n\n")+len(marker)+1, marker)
	if !utf8.ValidString(got) {
		t.Fatalf("expected direct pipeline update truncation to remain valid UTF-8")
	}

	body := "## Changes\n\n- essential summary survives\n\n" + strings.Repeat("界", maxPullRequestBodyBytes)

	got = appendGeneratedSections(body, "", "", "")

	assertGitHubBodyLimitForTest(t, got)
	if !utf8.ValidString(got) {
		t.Fatalf("expected truncated PR body to remain valid UTF-8")
	}

	latest := "review round 001 - newest update " + strings.Repeat("界", maxPullRequestBodyBytes)
	got = appendGeneratedSections("## Changes\n\n- essential summary survives", "", "", pipelineMarkdownForTest(latest))

	assertGitHubBodyLimitForTest(t, got)
	if !utf8.ValidString(got) {
		t.Fatalf("expected truncated pipeline update to remain valid UTF-8")
	}
	if !strings.Contains(got, "review round 001 - newest update") {
		t.Fatalf("expected newest pipeline update excerpt to survive, got:\n%s", got)
	}
}

func TestBuildPRBody_PreservesChangesSection(t *testing.T) {
	body := "## Changes\n\n- essential summary survives"

	got := buildPRBody(body)

	// Body should only contain Changes section
	if !strings.Contains(got, "## Changes") {
		t.Fatalf("expected PR body to contain ## Changes, got:\n%s", got)
	}
	if !strings.Contains(got, "essential summary survives") {
		t.Fatalf("expected PR body to contain the commit summary, got:\n%s", got)
	}
	// No other sections should be present
	for _, unwanted := range []string{"## Intent", "## Risk Assessment", "## Testing", "## Pipeline"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("body should not contain %q section:\n%s", unwanted, got)
		}
	}
}

func TestPRStep_CreateGeneratesSimpleEnumeration(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	env, logFile := fakeGH(t, "")

	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			payload := json.RawMessage(`{"title":"fix: keep generated pr bodies postable","body":"## Changes\n\n- essential summary survives"}`)
			return &agent.Result{Output: payload}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env

	reviewFindings := `{"findings":[],"summary":"clean","risk_level":"medium","risk_rationale":"validates generated PR body length handling"}`
	reviewStep, err := sctx.DB.InsertStepResult(sctx.Run.ID, types.StepReview)
	if err != nil {
		t.Fatal(err)
	}
	if err := sctx.DB.UpdateStepStatus(reviewStep.ID, types.StepStatusCompleted); err != nil {
		t.Fatal(err)
	}
	if err := sctx.DB.SetStepFindings(reviewStep.ID, reviewFindings); err != nil {
		t.Fatal(err)
	}
	if _, err := sctx.DB.InsertStepRound(reviewStep.ID, 1, "initial", &reviewFindings, nil, 100); err != nil {
		t.Fatal(err)
	}

	if _, err := (&PRStep{}).Execute(sctx); err != nil {
		t.Fatal(err)
	}

	body := readFakeGHBodyArg(t, logFile)
	assertGitHubBodyLimitForTest(t, body)
	// PR body should only contain Changes section
	if !strings.Contains(body, "## Changes") {
		t.Fatalf("expected created PR body to contain ## Changes, got:\n%s", body)
	}
	// No other sections should be present
	for _, unwanted := range []string{"## Intent", "## Risk Assessment", "## Testing", "## Pipeline"} {
		if strings.Contains(body, unwanted) {
			t.Fatalf("PR body should not contain %q section:\n%s", unwanted, body)
		}
	}
}

func TestPRStep_BuildPRContentTruncatesGeneratedPipelineUpdates(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			payload := json.RawMessage(`{"title":"fix: keep generated pr bodies postable","body":"## Changes\n\n- essential summary survives"}`)
			return &agent.Result{Output: payload}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})

	content, err := (&PRStep{}).buildPRContent(sctx, "feature", baseSHA, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Body should only contain Changes section
	if !strings.Contains(content.Body, "## Changes") || !strings.Contains(content.Body, "essential summary survives") {
		t.Fatalf("expected ## Changes section, got:\n%s", content.Body)
	}
	// No Pipeline section should be present
	if strings.Contains(content.Body, "## Pipeline") {
		t.Fatalf("expected no ## Pipeline section, got:\n%s", content.Body)
	}
}

func TestPRStep_CreateSimpleEnumeration(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	env, logFile := fakeGH(t, "")

	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			payload, err := json.Marshal(prContent{
				Title: "fix: keep generated pr bodies postable",
				Body:  "## Changes\n\n- essential summary survives",
			})
			if err != nil {
				t.Fatal(err)
			}
			return &agent.Result{Output: payload}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env

	if _, err := (&PRStep{}).Execute(sctx); err != nil {
		t.Fatal(err)
	}

	body := readFakeGHBodyArg(t, logFile)
	assertGitHubBodyLimitForTest(t, body)
	// PR body should only contain Changes section
	if !strings.Contains(body, "## Changes") || !strings.Contains(body, "essential summary survives") {
		t.Fatalf("expected final PR body to contain ## Changes section, got:\n%s", body)
	}
	// No other sections should be present
	for _, unwanted := range []string{"## Intent", "## Risk Assessment", "## Testing", "## Pipeline"} {
		if strings.Contains(body, unwanted) {
			t.Fatalf("PR body should not contain %q section:\n%s", unwanted, body)
		}
	}
}

func TestFallbackPRContent_BuildsSimpleEnumeration(t *testing.T) {
	t.Parallel()

	content := fallbackPRContent("feature", "abc123 add feature\ndef456 second commit", 0)

	// Should have Changes section with commit enumeration
	for _, want := range []string{"## Changes", "add feature", "second commit"} {
		if !strings.Contains(content.Body, want) {
			t.Fatalf("expected fallback PR body to contain %q, got:\n%s", want, content.Body)
		}
	}
	// No other sections should be present
	for _, unwanted := range []string{"## Intent", "## Risk Assessment", "## Testing", "## Pipeline"} {
		if strings.Contains(content.Body, unwanted) {
			t.Fatalf("body should not contain %q section:\n%s", unwanted, content.Body)
		}
	}
}

func pipelineMarkdownForTest(rounds ...string) string {
	var b strings.Builder
	b.WriteString("## Pipeline\n\nUpdates from [git push no-mistakes](https://github.com/kunchenguid/no-mistakes)\n\n")
	b.WriteString("<details>\n")
	b.WriteString("<summary>🔧 **Review** - update rounds</summary>\n\n")
	for _, round := range rounds {
		b.WriteString(round)
		b.WriteString("\n\n")
	}
	b.WriteString("</details>\n")
	return b.String()
}

func readFakeGHBodyArg(t *testing.T, logFile string) string {
	t.Helper()
	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	const marker = " --body "
	log := string(logData)
	idx := strings.LastIndex(log, marker)
	if idx < 0 {
		t.Fatalf("expected fake gh log to include --body, got:\n%s", log)
	}
	return strings.TrimSuffix(log[idx+len(marker):], "\n")
}

func assertGitHubBodyLimitForTest(t *testing.T, body string) {
	t.Helper()
	if got := len(body); got >= githubPullRequestBodyHardLimitChars {
		t.Fatalf("body length = %d, want below GitHub hard limit %d", got, githubPullRequestBodyHardLimitChars)
	}
	if got := len(body); got > maxPullRequestBodyBytes {
		t.Fatalf("body length = %d, want safety buffer below %d", got, maxPullRequestBodyBytes)
	}
}

func assertNoPartialRoundLinesForTest(t *testing.T, body string, rounds []string) {
	t.Helper()
	full := make(map[string]struct{}, len(rounds))
	for _, round := range rounds {
		full[round] = struct{}{}
	}
	for _, line := range strings.Split(body, "\n") {
		if !strings.Contains(line, "review round ") {
			continue
		}
		if _, ok := full[line]; !ok {
			t.Fatalf("pipeline update was truncated mid-line: %q", line)
		}
	}
}

func TestPRStep_PrependsIntentSectionWhenIntentSet(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	env, logFile := fakeGH(t, "")

	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			payload := json.RawMessage(`{"title":"feat: add bar","body":"## Changes\n\n- add Bar()"}`)
			return &agent.Result{Output: payload}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env
	sctx.UserIntent = "user wanted to add a Bar() helper for foo callers"

	step := &PRStep{}
	if _, err := step.Execute(sctx); err != nil {
		t.Fatal(err)
	}

	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	ghLog := string(logData)

	// With simplified PR body, Intent section should NOT be present
	if strings.Contains(ghLog, "## Intent") {
		t.Fatalf("expected no ## Intent section in simplified PR body, got:\n%s", ghLog)
	}
	if !strings.Contains(ghLog, "## Changes") {
		t.Fatalf("expected ## Changes section in PR body, got:\n%s", ghLog)
	}
}

func TestPRStep_OmitsIntentSectionWhenIntentEmpty(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	env, logFile := fakeGH(t, "")

	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			payload := json.RawMessage(`{"title":"feat: add bar","body":"## Changes\n\n- add Bar()"}`)
			return &agent.Result{Output: payload}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env
	sctx.UserIntent = ""

	step := &PRStep{}
	if _, err := step.Execute(sctx); err != nil {
		t.Fatal(err)
	}

	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	ghLog := string(logData)

	if strings.Contains(ghLog, "## Intent") {
		t.Fatalf("expected no ## Intent section when intent is empty, got:\n%s", ghLog)
	}
}

func TestPRStep_StripsAgentEmittedIntentBeforePrepend(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	env, logFile := fakeGH(t, "")

	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			payload := json.RawMessage(`{"title":"feat: add bar","body":"## Intent\n\n- agent paraphrase\n\n## Changes\n\n- add Bar()"}`)
			return &agent.Result{Output: payload}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env
	sctx.UserIntent = "real user intent string"

	step := &PRStep{}
	if _, err := step.Execute(sctx); err != nil {
		t.Fatal(err)
	}

	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	ghLog := string(logData)

	// With simplified PR body, Intent section should NOT be present at all
	if strings.Contains(ghLog, "## Intent") {
		t.Fatalf("expected no ## Intent section in simplified PR body, got:\n%s", ghLog)
	}
	// Agent-emitted Intent body should have been stripped
	if strings.Contains(ghLog, "agent paraphrase") {
		t.Fatalf("expected agent-emitted Intent body to be stripped, got:\n%s", ghLog)
	}
	// User intent should NOT be in the PR body anymore
	if strings.Contains(ghLog, "real user intent string") {
		t.Fatalf("expected user intent not to be in PR body with simplified format, got:\n%s", ghLog)
	}
}

func TestPRStep_PromptUsesWhatChanged(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	env, _ := fakeGH(t, "")

	var capturedPrompt string
	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			capturedPrompt = opts.Prompt
			payload := json.RawMessage(`{"title":"feat: add bar","body":"## Changes\n\n- add Bar()"}`)
			return &agent.Result{Output: payload}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env

	step := &PRStep{}
	if _, err := step.Execute(sctx); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(capturedPrompt, "## Changes") {
		t.Errorf("expected prompt to instruct agent to write ## Changes, got:\n%s", capturedPrompt)
	}
}

func TestPRStep_FallbackUsesWhatChangedAndIntent(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	env, logFile := fakeGH(t, "")

	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			return nil, fmt.Errorf("simulated agent failure")
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env
	sctx.UserIntent = "fallback intent text"

	step := &PRStep{}
	if _, err := step.Execute(sctx); err != nil {
		t.Fatal(err)
	}

	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	ghLog := string(logData)

	if !strings.Contains(ghLog, "## Changes") {
		t.Fatalf("expected fallback PR body to use ## Changes heading, got:\n%s", ghLog)
	}
	if strings.Contains(ghLog, "## Summary") {
		t.Fatalf("expected fallback PR body to no longer use ## Summary heading, got:\n%s", ghLog)
	}
	// With simplified PR body, Intent section should NOT be present
	if strings.Contains(ghLog, "## Intent") {
		t.Fatalf("expected no ## Intent section in simplified PR body, got:\n%s", ghLog)
	}
	// User intent should NOT be in the PR body
	if strings.Contains(ghLog, "fallback intent text") {
		t.Fatalf("expected user intent not to be in PR body with simplified format, got:\n%s", ghLog)
	}
}

func TestPRStep_GitLabCreatesNewMR(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	env, logFile := fakeGlab(t, "")

	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			payload := json.RawMessage(`{"title":"feat: improve gitlab flow","body":"## Summary\n\n- add gitlab support\n\n## Testing\n\n- go test ./..."}`)
			return &agent.Result{Output: payload}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env
	sctx.Repo.UpstreamURL = "https://gitlab.com/test/repo.git"

	step := &PRStep{}
	if _, err := step.Execute(sctx); err != nil {
		t.Fatal(err)
	}
	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	ghLog := string(logData)
	if !strings.Contains(ghLog, "mr create") {
		t.Fatalf("expected glab mr create to be called, got:\n%s", ghLog)
	}
	if !strings.Contains(ghLog, "--title Improve gitlab flow") {
		t.Fatalf("expected generated title with prefix stripped, got:\n%s", ghLog)
	}
}

func TestPRStep_SkipsWhenProviderCLIUnavailable(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	ag := &mockAgent{name: "test"}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Repo.UpstreamURL = "https://gitlab.com/test/repo.git"

	step := &PRStep{}
	outcome, err := step.Execute(sctx)
	if err != nil {
		t.Fatalf("expected skip instead of failure, got: %v", err)
	}
	if outcome.NeedsApproval {
		t.Fatal("expected no approval when PR step skips")
	}
	run, err := sctx.DB.GetRun(sctx.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.PRURL != nil {
		t.Fatalf("expected no PR URL when provider CLI unavailable, got %q", *run.PRURL)
	}
}

func TestPRStep_SkipsBeforeBuildingContentWhenProviderCLIUnavailable(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			t.Fatal("expected PR content generation to be skipped when CLI is unavailable")
			return nil, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Repo.UpstreamURL = "https://gitlab.com/test/repo.git"
	sctx.Env = []string{"PATH=" + t.TempDir()}

	step := &PRStep{}
	outcome, err := step.Execute(sctx)
	if err != nil {
		t.Fatalf("expected skip instead of failure, got: %v", err)
	}
	if outcome.NeedsApproval {
		t.Fatal("expected no approval when PR step skips")
	}
	if len(ag.calls) != 0 {
		t.Fatalf("expected no agent calls when provider CLI unavailable, got %d", len(ag.calls))
	}
}

func TestPRStep_ExistingBranchUsesMergeBaseCommitLog(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gitCmd(t, dir, "init")
	gitCmd(t, dir, "config", "user.name", "test")
	gitCmd(t, dir, "config", "user.email", "test@test.com")
	gitCmd(t, dir, "checkout", "-b", "main")
	os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o644)
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "base commit")

	gitCmd(t, dir, "checkout", "-b", "feature")
	os.WriteFile(filepath.Join(dir, "first.txt"), []byte("first\n"), 0o644)
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "first feature commit")
	oldRemoteSHA := gitCmd(t, dir, "rev-parse", "HEAD")

	os.WriteFile(filepath.Join(dir, "second.txt"), []byte("second\n"), 0o644)
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "second feature commit")
	headSHA := gitCmd(t, dir, "rev-parse", "HEAD")

	env, logFile := fakeGH(t, "")

	ag := &mockAgent{name: "test"}
	sctx := newTestContextWithDBRecords(t, ag, dir, oldRemoteSHA, headSHA, config.Commands{})
	sctx.Env = env

	step := &PRStep{}
	if _, err := step.Execute(sctx); err != nil {
		t.Fatal(err)
	}

	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	ghLog := string(logData)
	if !strings.Contains(ghLog, "first feature commit") {
		t.Errorf("expected PR body to include first feature commit, got:\n%s", ghLog)
	}
	if !strings.Contains(ghLog, "second feature commit") {
		t.Errorf("expected PR body to include second feature commit, got:\n%s", ghLog)
	}
}

func TestPRStep_AgentNonConventionalTitleFallsBack(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	env, logFile := fakeGH(t, "")

	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			payload := json.RawMessage(`{"title":"Improve pipeline header UX","body":"## Summary\n\n- improvements"}`)
			return &agent.Result{Output: payload}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env

	step := &PRStep{}
	if _, err := step.Execute(sctx); err != nil {
		t.Fatal(err)
	}

	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	ghLog := string(logData)
	// The title should be accepted as-is (non-conventional titles are now valid)
	if !strings.Contains(ghLog, "--title Improve pipeline header UX --") {
		t.Fatal("expected agent title to be preserved, got: " + ghLog)
	}
	// The agent's body should be preserved, not replaced with fallback
	if !strings.Contains(ghLog, "## Summary") {
		t.Fatal("expected agent body to be preserved, got: " + ghLog)
	}
}

func TestPRStep_AgentScopedBreakingTitlePassesThrough(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	env, logFile := fakeGH(t, "")

	const title = "feat(api)!: require auth token"
	const expectedTitle = "Require auth token" // prefix stripped and capitalized
	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			payload := json.RawMessage(`{"title":"feat(api)!: require auth token","body":"## Summary\n\n- require auth token on all API requests"}`)
			return &agent.Result{Output: payload}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env

	step := &PRStep{}
	if _, err := step.Execute(sctx); err != nil {
		t.Fatal(err)
	}

	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	ghLog := string(logData)
	if !strings.Contains(ghLog, "--title "+expectedTitle+" --") {
		t.Fatalf("expected conventional prefix to be stripped and capitalized, got:\n%s", ghLog)
	}
}

func TestPRStep_AgentConventionalNonReleaseTitlePassesThrough(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	env, logFile := fakeGH(t, "")

	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			payload := json.RawMessage(`{"title":"refactor(cli): improve CLI output","body":"## Summary\n\n- improve user-visible command output"}`)
			return &agent.Result{Output: payload}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env

	step := &PRStep{}
	if _, err := step.Execute(sctx); err != nil {
		t.Fatal(err)
	}

	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	ghLog := string(logData)
	// Conventional prefixes should be stripped and first letter capitalized
	if !strings.Contains(ghLog, "--title Improve CLI output --") {
		t.Fatalf("expected conventional prefix to be stripped and capitalized, got:\n%s", ghLog)
	}
}

// TestPRStep_PromptRequiresNoScope verifies the PR prompt instructs
// the agent to NOT use scope parentheses.
func TestPRStep_PromptRequiresNoScope(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)

	env, _ := fakeGH(t, "")

	var capturedPrompt string
	ag := &mockAgent{
		name: "test",
		runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
			capturedPrompt = opts.Prompt
			payload := json.RawMessage(`{"title":"Tidy logs","body":"## Changes\n\n- tidy logs"}`)
			return &agent.Result{Output: payload}, nil
		},
	}
	sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env

	step := &PRStep{}
	if _, err := step.Execute(sctx); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(capturedPrompt, "NO scope parentheses") {
		t.Errorf("expected PR prompt to forbid scope parentheses, got:\n%s", capturedPrompt)
	}
}
