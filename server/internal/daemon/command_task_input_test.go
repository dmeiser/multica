package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/pkg/agent"
)

func TestBuildCommandTaskInputJSON(t *testing.T) {
	t.Parallel()

	task := Task{
		ID:                      "task-1",
		WorkspaceID:             "ws-1",
		WorkspaceSlug:           "acme",
		AgentID:                 "agent-1",
		RuntimeID:               "rt-1",
		IssueID:                 "issue-1",
		IssueIdentifier:         "MUL-6202",
		IssueStatus:             "in_review",
		IssueBranchName:         "agent/claude/mul-6202",
		TriggerCommentID:        "comment-1",
		TriggerThreadID:         "comment-1",
		TriggerCommentContent:   "run deterministic check",
		TriggerAuthorType:       "member",
		TriggerAuthorName:       "Alice",
		AutopilotID:             "ap-1",
		AutopilotRunID:          "ap-run-1",
		AutopilotTitle:          "Nightly Check",
		AutopilotSource:         "schedule",
		AutopilotTriggerPayload: json.RawMessage(`{"branch":"main"}`),
		ProjectWorkflow: &ProjectWorkflowData{
			Brief:         "workflow brief",
			StatusKey:     "in_review",
			NextStatusKey: "done",
			BackStatusKey: "in_progress",
			IsAssignee:    true,
		},
		Agent: &AgentData{
			ID:   "agent-1",
			Name: "Guardrail Runner",
		},
	}

	gitInfo := &CommandTaskGitInput{
		RepoDir:    "/tmp/workdir",
		WorkBranch: "agent/claude/mul-6202",
		BaseBranch: "main",
		BaseCommit: "abc1234",
	}

	payload, err := buildCommandTaskInputJSON(task, "/tmp/workdir", gitInfo)
	if err != nil {
		t.Fatalf("buildCommandTaskInputJSON: %v", err)
	}

	var decoded CommandTaskInput
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		t.Fatalf("Unmarshal payload: %v", err)
	}
	if decoded.SchemaVersion != CommandTaskInputVersion {
		t.Errorf("SchemaVersion = %d, want %d", decoded.SchemaVersion, CommandTaskInputVersion)
	}
	if decoded.TaskID != "task-1" || decoded.WorkspaceID != "ws-1" || decoded.AgentID != "agent-1" {
		t.Errorf("unexpected top-level identity: %+v", decoded)
	}
	if decoded.Kind != "autopilot" {
		t.Errorf("Kind = %q, want autopilot", decoded.Kind)
	}
	if decoded.Issue == nil || decoded.Issue.Identifier != "MUL-6202" || decoded.Issue.BranchName != "agent/claude/mul-6202" {
		t.Errorf("Issue = %+v, want MUL-6202 with branch agent/claude/mul-6202", decoded.Issue)
	}
	if decoded.Git == nil || decoded.Git.BaseBranch != "main" || decoded.Git.WorkBranch != "agent/claude/mul-6202" {
		t.Errorf("Git = %+v, want base=main work=agent/claude/mul-6202", decoded.Git)
	}
	if decoded.Workflow == nil || decoded.Workflow.NextStatusKey != "done" || decoded.Workflow.BackStatusKey != "in_progress" || !decoded.Workflow.IsAssignee {
		t.Errorf("Workflow = %+v, want structured workflow moves", decoded.Workflow)
	}
	if decoded.Trigger == nil || decoded.Trigger.Content != "run deterministic check" {
		t.Errorf("Trigger = %+v, want trigger content", decoded.Trigger)
	}
	if decoded.Autopilot == nil || decoded.Autopilot.RunID != "ap-run-1" {
		t.Errorf("Autopilot = %+v, want ap-run-1", decoded.Autopilot)
	}
}

func TestExpandCommandArgs(t *testing.T) {
	t.Parallel()

	env := map[string]string{
		"MULTICA_BASE_BRANCH":      "main",
		"MULTICA_WORK_BRANCH":      "agent/claude/mul-123",
		"MULTICA_ISSUE_IDENTIFIER": "MUL-123",
	}
	args := []string{"review", "--from", "${MULTICA_BASE_BRANCH}", "--to", "$MULTICA_WORK_BRANCH", "--label=${MULTICA_ISSUE_IDENTIFIER}"}
	got := expandCommandArgs(args, env)
	want := []string{"review", "--from", "main", "--to", "agent/claude/mul-123", "--label=MUL-123"}
	if len(got) != len(want) {
		t.Fatalf("len(got) = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestResolveCommandGitContext_DetachedWorktree(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	repoDir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}

	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial")
	runGit("checkout", "-b", "agent/claude/mul-42")
	if err := os.WriteFile(filepath.Join(repoDir, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatalf("write feature: %v", err)
	}
	runGit("add", "feature.txt")
	runGit("commit", "-m", "add feature")
	runGit("checkout", "main")

	task := Task{
		ID:              "task-review",
		IssueID:         "issue-42",
		IssueBranchName: "agent/claude/mul-42",
		IssueWorkDir:    repoDir,
	}
	envRoot := t.TempDir()
	env := &execenv.Environment{
		RootDir: envRoot,
		WorkDir: filepath.Join(envRoot, "workdir"),
	}

	execCwd, gitInfo, cleanup, err := resolveCommandGitContext(context.Background(), nil, task, env, nil, "", nil)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		t.Fatalf("resolveCommandGitContext: %v", err)
	}
	if gitInfo == nil {
		t.Fatal("gitInfo = nil, want non-nil")
	}
	if gitInfo.BaseBranch != "main" {
		t.Errorf("BaseBranch = %q, want main", gitInfo.BaseBranch)
	}
	if gitInfo.WorkBranch != "agent/claude/mul-42" {
		t.Errorf("WorkBranch = %q, want agent/claude/mul-42", gitInfo.WorkBranch)
	}
	if gitInfo.BaseCommit == "" {
		t.Error("BaseCommit is empty, want merge-base SHA")
	}
	if gitInfo.SourceWorkDir != repoDir {
		t.Errorf("SourceWorkDir = %q, want %q", gitInfo.SourceWorkDir, repoDir)
	}
	// The detached worktree must have `feature.txt` from `agent/claude/mul-42`
	// checked out on disk while the primary repoDir remains on `main`.
	if _, err := os.Stat(filepath.Join(execCwd, "feature.txt")); err != nil {
		t.Errorf("expected feature.txt from work branch in %s: %v", execCwd, err)
	}
}

// TestResolveCommandGitContext_RejectsMismatchedPriorCheckout reproduces
// WORK-582: the command review lane is pointed at a prior workdir holding a
// checkout of the project's configured repository (kernelworx), while the
// card's branch only exists in a different repository (multica).
func TestResolveCommandGitContext_RejectsMismatchedPriorCheckout(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	const (
		cardBranch = "fix/work-581-command-base-resolution"
		wsID       = "ws-582"
	)

	seedRemote := func(name string, files ...string) string {
		t.Helper()
		remote := filepath.Join(t.TempDir(), name+".git")
		runGitInDir(t, t.TempDir(), "init", "--bare", remote)
		seed := t.TempDir()
		runGitInDir(t, seed, "init", "-b", "main")
		runGitInDir(t, seed, "remote", "add", "origin", remote)
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(seed, f), []byte(name+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		runGitInDir(t, seed, "add", ".")
		runGitInDir(t, seed, "commit", "-m", "main base")
		runGitInDir(t, seed, "push", "origin", "main")
		return remote
	}

	kwRemote := seedRemote("kernelworx", "README.md")
	kwSeed := t.TempDir()
	runGitInDir(t, kwSeed, "clone", kwRemote, "seed")
	kwSeed = filepath.Join(kwSeed, "seed")
	runGitInDir(t, kwSeed, "checkout", "-b", "dev")
	if err := os.WriteFile(filepath.Join(kwSeed, "dev.txt"), []byte("dev\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, kwSeed, "add", ".")
	runGitInDir(t, kwSeed, "commit", "-m", "dev base")
	runGitInDir(t, kwSeed, "push", "origin", "dev")

	mcRemote := seedRemote("multica", "README.md")
	mcSeed := t.TempDir()
	runGitInDir(t, mcSeed, "clone", mcRemote, "seed")
	mcSeed = filepath.Join(mcSeed, "seed")
	runGitInDir(t, mcSeed, "checkout", "-b", "feat/command-agents")
	if err := os.WriteFile(filepath.Join(mcSeed, "feature.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, mcSeed, "add", ".")
	runGitInDir(t, mcSeed, "commit", "-m", "feature base")
	runGitInDir(t, mcSeed, "push", "origin", "feat/command-agents")
	runGitInDir(t, mcSeed, "checkout", "-b", cardBranch)
	if err := os.WriteFile(filepath.Join(mcSeed, "resolver.go"), []byte("package daemon\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mcSeed, "resolver_test.go"), []byte("package daemon\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, mcSeed, "add", ".")
	runGitInDir(t, mcSeed, "commit", "-m", "card work")
	runGitInDir(t, mcSeed, "push", "origin", cardBranch)
	wantHead := runGitInDirOut(t, mcSeed, "rev-parse", "HEAD")

	kwEnvRoot := filepath.Join(t.TempDir(), "work-581-kw")
	if err := os.MkdirAll(filepath.Join(kwEnvRoot, "workdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, filepath.Join(kwEnvRoot, "workdir"), "clone", "-b", "main", kwRemote, "kernelworx")
	kwCheckout := filepath.Join(kwEnvRoot, "workdir", "kernelworx")

	mcEnvRoot := filepath.Join(t.TempDir(), "work-581-mc")
	if err := os.MkdirAll(filepath.Join(mcEnvRoot, "workdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, filepath.Join(mcEnvRoot, "workdir"), "clone", "-b", cardBranch, mcRemote, "multica")
	mcCheckout := filepath.Join(mcEnvRoot, "workdir", "multica")
	runGitInDir(t, mcCheckout, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/feat/command-agents")

	t.Run("refuses a kernelworx prior checkout when only kernelworx is configured", func(t *testing.T) {
		t.Parallel()
		cache := repocache.New(t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err := cache.Sync(wsID, []repocache.RepoInfo{{URL: kwRemote}}); err != nil {
			t.Fatal(err)
		}
		d := &Daemon{
			repoCache: cache,
			logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
			workspaces: map[string]*workspaceState{
				wsID: {allowedRepoURLs: map[string]struct{}{kwRemote: {}}},
			},
		}
		task := Task{
			ID:              "task-582-mismatch",
			WorkspaceID:     wsID,
			IssueBranchName: cardBranch,
			PriorWorkDir:    kwCheckout,
			Repos:           []RepoData{{URL: kwRemote, Ref: "dev"}},
			ProjectResources: []ProjectResourceData{{
				ID:           "res-kw",
				ResourceType: "github_repo",
				ResourceRef:  json.RawMessage(`{"url":"` + kwRemote + `","default_branch_hint":"dev"}`),
			}},
		}
		envRoot := t.TempDir()
		env := &execenv.Environment{RootDir: envRoot, WorkDir: filepath.Join(envRoot, "workdir")}

		_, gitInfo, _, err := resolveCommandGitContext(context.Background(), d, task, env, nil, "", nil)
		if err == nil {
			t.Fatalf("expected repo/branch mismatch error, got gitInfo=%+v", gitInfo)
		}
		if !strings.Contains(err.Error(), cardBranch) || !strings.Contains(err.Error(), kwRemote) {
			t.Fatalf("error %q should name the missing branch and the checkout repository", err)
		}
		if !strings.Contains(err.Error(), "rejected prior checkout") {
			t.Fatalf("error %q should name the rejected prior checkout", err)
		}
	})

	t.Run("skips the kernelworx checkout and adopts the multica prior checkout", func(t *testing.T) {
		t.Parallel()
		task := Task{
			ID:              "task-582-adopt",
			IssueBranchName: cardBranch,
			IssueWorkDir:    kwCheckout,
			PriorWorkDir:    mcCheckout,
		}
		envRoot := t.TempDir()
		env := &execenv.Environment{RootDir: envRoot, WorkDir: filepath.Join(envRoot, "workdir")}

		execCwd, gitInfo, cleanup, err := resolveCommandGitContext(context.Background(), nil, task, env, nil, "", nil)
		if cleanup != nil {
			defer cleanup()
		}
		if err != nil {
			t.Fatalf("resolveCommandGitContext: %v", err)
		}
		if gitInfo == nil || gitInfo.WorkBranch != cardBranch || gitInfo.BaseBranch != "feat/command-agents" {
			t.Fatalf("unexpected gitInfo: %+v", gitInfo)
		}
		if got := runGitInDirOut(t, execCwd, "rev-parse", "HEAD"); got != wantHead {
			t.Fatalf("HEAD = %q, want card head %q", got, wantHead)
		}
	})

	t.Run("rejects a checkout whose origin differs from IssueRepoURL", func(t *testing.T) {
		t.Parallel()
		task := Task{
			IssueRepoURL:    "https://github.com/dmeiser/multica.git",
			IssueBranchName: cardBranch,
		}
		mismatch := commandCheckoutMismatch(kwCheckout, task)
		if !strings.Contains(mismatch, "origin") || !strings.Contains(mismatch, "dmeiser/multica") {
			t.Fatalf("mismatch = %q, want origin mismatch naming the expected repository", mismatch)
		}
	})
}

// TestResolveCommandGitContext_UnlinkedCardSyntheticBranch reproduces the
// second WORK-582 failure shape: the card has no linked PR and no recorded
// branch_name, so the fallback checkout minted a synthetic per-task agent
// branch at the base tip instead of resolving the card's real branch.
func TestResolveCommandGitContext_UnlinkedCardSyntheticBranch(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	wsRoot := t.TempDir()
	kwEnv := filepath.Join(wsRoot, "work-582-894d90f70bb1", "workdir", "kernelworx")
	mcEnv := filepath.Join(wsRoot, "work-582-cff9e6282f07", "workdir", "multica")
	for _, dir := range []string{kwEnv, mcEnv} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitInDir(t, dir, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitInDir(t, dir, "add", ".")
		runGitInDir(t, dir, "commit", "-m", "base")
		runGitInDir(t, dir, "remote", "add", "origin", "https://github.com/dmeiser/"+filepath.Base(dir)+".git")
	}
	runGitInDir(t, kwEnv, "checkout", "-b", "agent/open-code-review/894d90f70bb1")
	runGitInDir(t, mcEnv, "checkout", "-b", "fix/work-582-command-repo-resolution")
	if err := os.WriteFile(filepath.Join(mcEnv, "card.go"), []byte("package card\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, mcEnv, "add", ".")
	runGitInDir(t, mcEnv, "commit", "-m", "card work")

	t.Run("rejects a synthetic agent checkout when the issue has no branch", func(t *testing.T) {
		t.Parallel()
		task := Task{ID: "task-review", IssueID: "issue-582"}
		if got := commandCheckoutMismatch(kwEnv, task); !strings.Contains(got, "no card branch") {
			t.Fatalf("commandCheckoutMismatch = %q, want no-card-branch rejection", got)
		}
		env := &execenv.Environment{RootDir: t.TempDir(), WorkDir: filepath.Join(t.TempDir(), "workdir")}
		execCwd, gitInfo, cleanup, err := resolveCommandGitContext(context.Background(), nil, Task{
			ID:              "task-review",
			IssueID:         "issue-582",
			IssueIdentifier: "WORK-582",
			IssueWorkDir:    kwEnv,
			PriorWorkDir:    mcEnv,
		}, env, nil, "", nil)
		if cleanup != nil {
			defer cleanup()
		}
		if err != nil {
			t.Fatalf("resolveCommandGitContext: %v", err)
		}
		if gitInfo.WorkBranch != "fix/work-582-command-repo-resolution" {
			t.Fatalf("WorkBranch = %q, want the real card branch", gitInfo.WorkBranch)
		}
		if _, err := os.Stat(filepath.Join(execCwd, "card.go")); err != nil {
			t.Fatalf("expected card.go from multica checkout: %v", err)
		}
	})

	t.Run("rejects a plain default-branch checkout when the issue has no branch", func(t *testing.T) {
		t.Parallel()
		mainEnv := filepath.Join(wsRoot, "work-582-0000-main", "workdir", "kernelworx")
		if err := os.MkdirAll(mainEnv, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitInDir(t, mainEnv, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(mainEnv, "base.txt"), []byte("base\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitInDir(t, mainEnv, "add", ".")
		runGitInDir(t, mainEnv, "commit", "-m", "base")
		runGitInDir(t, mainEnv, "remote", "add", "origin", "https://github.com/dmeiser/kernelworx.git")
		task := Task{ID: "task-review", IssueID: "issue-582"}
		if got := commandCheckoutMismatch(mainEnv, task); !strings.Contains(got, "has no card work") {
			t.Fatalf("commandCheckoutMismatch on main = %q, want no-card-work rejection", got)
		}
		env := &execenv.Environment{RootDir: t.TempDir(), WorkDir: filepath.Join(t.TempDir(), "workdir")}
		execCwd, gitInfo, cleanup, err := resolveCommandGitContext(context.Background(), nil, Task{
			ID:              "task-review",
			IssueID:         "issue-582",
			IssueIdentifier: "WORK-582",
			IssueWorkDir:    mainEnv,
			PriorWorkDir:    mcEnv,
		}, env, nil, "", nil)
		if cleanup != nil {
			defer cleanup()
		}
		if err != nil {
			t.Fatalf("resolveCommandGitContext: %v", err)
		}
		if gitInfo.WorkBranch != "fix/work-582-command-repo-resolution" {
			t.Fatalf("WorkBranch = %q, want the real card branch", gitInfo.WorkBranch)
		}
		if _, err := os.Stat(filepath.Join(execCwd, "card.go")); err != nil {
			t.Fatalf("expected card.go from multica checkout: %v", err)
		}
	})

	t.Run("refuses a fresh fallback checkout that only has a synthetic branch", func(t *testing.T) {
		t.Parallel()
		cache := repocache.New(t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		source := t.TempDir()
		runGitInDir(t, source, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("kw\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitInDir(t, source, "add", ".")
		runGitInDir(t, source, "commit", "-m", "init")
		if err := cache.Sync("ws-582", []repocache.RepoInfo{{URL: source}}); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"repos":[{"url":"` + source + `"}]}`))
		}))
		defer srv.Close()
		d := &Daemon{
			client:    NewClient(srv.URL),
			repoCache: cache,
			logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
			workspaces: map[string]*workspaceState{
				"ws-582": {allowedRepoURLs: map[string]struct{}{source: {}}},
			},
		}
		envRoot := t.TempDir()
		env := &execenv.Environment{RootDir: envRoot, WorkDir: filepath.Join(envRoot, "workdir")}
		_, gitInfo, _, err := resolveCommandGitContext(context.Background(), d, Task{
			ID:          "894d90f70bb1",
			WorkspaceID: "ws-582",
			IssueID:     "issue-582",
			Repos:       []RepoData{{URL: source}},
			Agent:       &AgentData{ID: "agent-review", Name: "Open Code Review"},
		}, env, nil, "", nil)
		if err == nil || !strings.Contains(err.Error(), "cannot resolve a card branch") {
			t.Fatalf("expected synthetic-branch refusal, got err=%v gitInfo=%+v", err, gitInfo)
		}
	})
}

func TestCommandTaskRecordedWorkDir(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	env := &execenv.Environment{RootDir: filepath.Join(root, "new"), WorkDir: filepath.Join(root, "new", "workdir")}
	priorWorkDir := filepath.Join(root, "old", "workdir")
	checkout := filepath.Join(priorWorkDir, "multica")

	t.Run("records the prior workdir when running inside its checkout", func(t *testing.T) {
		t.Parallel()
		if got := commandTaskRecordedWorkDir(Task{PriorWorkDir: priorWorkDir}, env, checkout, ""); got != priorWorkDir {
			t.Fatalf("got %q, want %q", got, priorWorkDir)
		}
	})
	t.Run("records the detached source workdir rather than a stale prior workdir", func(t *testing.T) {
		t.Parallel()
		detached := filepath.Join(env.RootDir, "command-worktree")
		stalePrior := filepath.Join(root, "stale", "workdir")
		task := Task{IssueWorkDir: priorWorkDir, PriorWorkDir: stalePrior}
		if got := commandTaskRecordedWorkDir(task, env, detached, priorWorkDir); got != priorWorkDir {
			t.Fatalf("got %q, want %q (the detached source, not stale PriorWorkDir)", got, priorWorkDir)
		}
	})
	t.Run("keeps the fresh workdir when the command checked out into it", func(t *testing.T) {
		t.Parallel()
		freshCheckout := filepath.Join(env.WorkDir, "multica")
		if got := commandTaskRecordedWorkDir(Task{}, env, freshCheckout, ""); got != env.WorkDir {
			t.Fatalf("got %q, want %q", got, env.WorkDir)
		}
	})
}

func TestRedactCommandErrorText(t *testing.T) {
	t.Parallel()
	rawErr := errors.New("git clone --bare https://user:secretpw@github.com/dmeiser/multica.git failed")
	got := redactCommandErrorText(rawErr)
	if strings.Contains(got, "secretpw") || strings.Contains(got, "user:") {
		t.Fatalf("redactCommandErrorText leaked userinfo: %q", got)
	}
	if !strings.Contains(got, "https://github.com/dmeiser/multica.git") {
		t.Fatalf("redactCommandErrorText dropped the URL: %q", got)
	}
	if got := redactCommandCredentials("fatal: unable to access 'https://user:p@ss@github.com/dmeiser/multica.git'"); strings.Contains(got, "ss@") || strings.Contains(got, "p@ss") {
		t.Fatalf("redactCommandCredentials leaked password with @: %q", got)
	}
	if got := redactCommandCredentials("see https://github.com/dmeiser/multica?email=a@b"); got != "see https://github.com/dmeiser/multica?email=a@b" {
		t.Fatalf("redactCommandCredentials corrupted query @: %q", got)
	}
}

func TestRedactedCommandErrorUnwrap(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("clone https://user:secretpw@github.com/dmeiser/multica.git failed")
	wrapped := fmt.Errorf("prepare repository %s: %w", "https://github.com/dmeiser/multica.git", redactedCommandError{sentinel})
	if !errors.Is(wrapped, sentinel) {
		t.Fatal("errors.Is did not reach the wrapped cause")
	}
	if strings.Contains(wrapped.Error(), "secretpw") {
		t.Fatalf("wrapped error leaked userinfo: %q", wrapped.Error())
	}
}

func TestCommandCheckoutHasCardWork(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runGitInDir(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, dir, "add", ".")
	runGitInDir(t, dir, "commit", "-m", "base")
	runGitInDir(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	// A dangling origin/HEAD symref must fall through to origin/main.
	runGitInDir(t, dir, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/missing")
	if ok, _ := commandCheckoutHasCardWork(dir, "main"); ok {
		t.Fatal("main at the base tip must not count as card work")
	}
	runGitInDir(t, dir, "checkout", "-b", "fix/work-582-card")
	if err := os.WriteFile(filepath.Join(dir, "card.go"), []byte("package card\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, dir, "add", ".")
	runGitInDir(t, dir, "commit", "-m", "card")
	if ok, base := commandCheckoutHasCardWork(dir, "fix/work-582-card"); !ok || base != "origin/main" {
		t.Fatalf("branch ahead of origin/main should count as card work despite dangling origin/HEAD (ok=%v base=%q)", ok, base)
	}
	if ok, _ := commandCheckoutHasCardWork(dir, "fix/work-999-other-card"); ok {
		t.Fatal("missing branch must fail closed")
	}
	if !commandBranchNamesCard("fix/work-582-card", "WORK-582") || commandBranchNamesCard("fix/work-999-other", "WORK-582") {
		t.Fatal("commandBranchNamesCard misclassified card keys")
	}
	if !commandBranchNamesCard("fix/work-582-ocr-gate-exits-2", "WORK-582") {
		t.Fatal("title tokens like exits-2 must not be treated as competing card keys")
	}
	if commandBranchNamesCard("fix/network-582-card", "WORK-582") || commandBranchNamesCard("fix/ework-582", "WORK-582") {
		t.Fatal("embedded substrings like network-582 or ework-582 must not match the card key")
	}
	if !commandBranchNamesCard("fix/v2-123-card", "V2-123") || commandBranchNamesCard("fix/v2-124-card", "V2-123") {
		t.Fatal("digit-bearing workspace prefixes like V2-123 must be matched exactly")
	}
	kwTask := Task{
		IssueIdentifier: "WORK-582",
		Repos:           []RepoData{{URL: "https://github.com/dmeiser/kernelworx.git"}},
	}
	if commandCheckoutAttributable("https://github.com/dmeiser/multica.git", "fix/work-999-other", kwTask) {
		t.Fatal("unattributable other-card branch must be rejected")
	}
	if commandCheckoutAttributable("https://github.com/dmeiser/kernelworx.git", "fix/refactor-cache", kwTask) {
		t.Fatal("an unrelated ahead-of-base branch in the sole configured repo must not beat a card-named checkout")
	}
	if !commandCheckoutAttributable("https://github.com/dmeiser/multica.git", "fix/work-582-card", kwTask) {
		t.Fatal("card-named branch outside the single configured repo should be attributable")
	}
	if !commandCheckoutAttributable("", "fix/work-582-card", kwTask) {
		t.Fatal("origin-less checkout on a card-named branch should fall back to branch evidence")
	}
	if !commandCheckoutAttributable("https://github.com/dmeiser/multica.git", "fix/work-582-card", Task{
		IssueIdentifier: "WORK-582",
		Repos: []RepoData{
			{URL: "https://github.com/dmeiser/kernelworx.git"},
			{URL: "https://github.com/dmeiser/multica.git"},
		},
	}) {
		t.Fatal("multi-repo origin match on a card-named branch should be attributable")
	}
}

func TestCheckoutCommandTaskRepoRedactsLogAndError(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	badURL := "https://user:secretpw@127.0.0.1:1/multica.git"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"repos":[{"url":"` + badURL + `"}]}`))
	}))
	defer srv.Close()
	var logBuf bytes.Buffer
	d := &Daemon{
		client:    NewClient(srv.URL),
		repoCache: repocache.New(t.TempDir(), slog.New(slog.NewTextHandler(&logBuf, nil))),
		logger:    slog.New(slog.NewTextHandler(&logBuf, nil)),
		workspaces: map[string]*workspaceState{
			"ws-582": {allowedRepoURLs: map[string]struct{}{badURL: {}}},
		},
	}
	env := &execenv.Environment{RootDir: t.TempDir(), WorkDir: t.TempDir()}
	env.WorkDir = filepath.Join(env.RootDir, "workdir")
	_, err := d.checkoutCommandTaskRepo(context.Background(), Task{
		ID:          "task-cmd-redact",
		WorkspaceID: "ws-582",
		Repos:       []RepoData{{URL: badURL}},
		Agent:       &AgentData{ID: "agent-review", Name: "Open Code Review"},
	}, env.WorkDir, slog.New(slog.NewTextHandler(&logBuf, nil)))
	if err == nil {
		t.Fatal("expected checkout of unreachable remote to fail")
	}
	if strings.Contains(err.Error(), "secretpw") {
		t.Fatalf("returned error leaked credentials: %q", err.Error())
	}
	if strings.Contains(logBuf.String(), "secretpw") {
		t.Fatalf("daemon log leaked credentials:\n%s", logBuf.String())
	}
}

func TestRedactCommandRepoURL(t *testing.T) {
	t.Parallel()
	token := "ghp_" + strings.Repeat("a", 36)
	cases := []struct {
		in   string
		want string
	}{
		{"https://user:password@github.com/dmeiser/multica.git", "https://github.com/dmeiser/multica.git"},
		{"https://" + token + "@github.com/dmeiser/multica.git", "https://github.com/dmeiser/multica.git"},
		{"user:secretpw@github.com:dmeiser/multica.git", "github.com:dmeiser/multica.git"},
		{"git@github.com:dmeiser/multica.git", "git@github.com:dmeiser/multica.git"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := redactCommandRepoURL(tc.in); got != tc.want {
			t.Errorf("redactCommandRepoURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestRunTaskCommandRecordsReusedCheckoutWorkDir exercises runTask end to end:
// a fresh per-task workdir is prepared, the command executes in the prior
// lane's checkout, and TaskResult.WorkDir names that prior workdir.
func TestRunTaskCommandRecordsReusedCheckoutWorkDir(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	testDir := t.TempDir()
	priorWorkDir := filepath.Join(testDir, "prior", "workdir")
	repoDir := filepath.Join(priorWorkDir, "multica")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "card.go"), []byte("package card\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, repoDir, "add", ".")
	runGitInDir(t, repoDir, "commit", "-m", "card work")
	runGitInDir(t, repoDir, "checkout", "-b", "fix/work-581-command-base-resolution")

	argsFile := filepath.Join(testDir, "command-args.txt")
	fakeBin := filepath.Join(testDir, "gate.sh")
	writeTestExecutable(t, fakeBin, []byte("#!/bin/sh\npwd >> \""+argsFile+"\"\n"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	d := &Daemon{
		client:       NewClient(srv.URL),
		logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		workspaces:   make(map[string]*workspaceState),
		runtimeIndex: map[string]Runtime{"rt-cmd": {ID: "rt-cmd", Provider: "command"}},
		cfg: Config{
			WorkspacesRoot: t.TempDir(),
			AgentTimeout:   5 * time.Second,
			ServerBaseURL:  srv.URL,
			Agents:         map[string]AgentEntry{"command": {Path: fakeBin}},
		},
	}

	res, err := d.runTask(context.Background(), Task{
		ID:              "task-cmd-582",
		WorkspaceID:     "ws-582",
		AgentID:         "agent-review",
		AuthToken:       "mat_test_582",
		RuntimeID:       "rt-cmd",
		IssueID:         "issue-581",
		IssueBranchName: "fix/work-581-command-base-resolution",
		PriorWorkDir:    priorWorkDir,
		Agent: &AgentData{
			ID:            "agent-review",
			Name:          "Open Code Review",
			RuntimeConfig: json.RawMessage(`{"command":"` + fakeBin + `"}`),
		},
	}, "command", 0, d.logger)
	if err != nil {
		t.Fatalf("runTask: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %q, comment = %q, want completed", res.Status, res.Comment)
	}
	if res.WorkDir != priorWorkDir {
		t.Fatalf("result WorkDir = %q, want reused prior workdir %q", res.WorkDir, priorWorkDir)
	}
	logged, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read command cwd log: %v", err)
	}
	if strings.TrimSpace(string(logged)) != repoDir {
		t.Fatalf("command ran in %q, want %q", strings.TrimSpace(string(logged)), repoDir)
	}
}

func runGitInDir(t *testing.T, dir string, args ...string) {
	t.Helper()
	_ = runGitInDirOut(t, dir, args...)
}

func runGitInDirOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestSelectCommandTaskRepo(t *testing.T) {
	t.Parallel()

	repos := []RepoData{
		{URL: "git@github.com:acme/alpha.git"},
		{URL: "git@github.com:acme/beta.git"},
	}

	t.Run("matches HTTPS IssueRepoURL against SSH workspace repo URL via repoIdentity", func(t *testing.T) {
		t.Parallel()
		got, err := selectCommandTaskRepo(Task{
			IssueRepoURL: "https://github.com/acme/beta",
			Repos:        repos,
		}, nil)
		if err != nil || got.URL != "git@github.com:acme/beta.git" {
			t.Fatalf("selectCommandTaskRepo = (%+v, %v), want acme/beta", got, err)
		}
	})

	t.Run("refuses to guess when IssueRepoURL misses", func(t *testing.T) {
		t.Parallel()
		got, err := selectCommandTaskRepo(Task{
			IssueRepoURL: "https://github.com/acme/other-repo",
			Repos:        repos,
		}, nil)
		if err == nil {
			t.Fatalf("selectCommandTaskRepo = (%+v, nil), want error on miss", got)
		}
	})

	t.Run("disambiguates multiple repos by matching IssueBranchName in repo cache", func(t *testing.T) {
		t.Parallel()
		got, err := selectCommandTaskRepo(Task{
			IssueBranchName: "agent/dev/1c5ca77845f5",
			Repos:           repos,
		}, func(repoURL, ref string) bool {
			return repoURL == "git@github.com:acme/beta.git" && ref == "agent/dev/1c5ca77845f5"
		})
		if err != nil || got.URL != "git@github.com:acme/beta.git" {
			t.Fatalf("selectCommandTaskRepo = (%+v, %v), want acme/beta matched by branch", got, err)
		}
	})

	t.Run("refuses to guess when IssueRepoURL is empty and multiple repos remain ambiguous", func(t *testing.T) {
		t.Parallel()
		got, err := selectCommandTaskRepo(Task{
			Repos: repos,
		}, nil)
		if err == nil {
			t.Fatalf("selectCommandTaskRepo = (%+v, nil), want error when ambiguous", got)
		}
	})

	t.Run("selects single candidate when IssueRepoURL is empty", func(t *testing.T) {
		t.Parallel()
		got, err := selectCommandTaskRepo(Task{
			Repos: repos[:1],
		}, nil)
		if err != nil || got.URL != "git@github.com:acme/alpha.git" {
			t.Fatalf("selectCommandTaskRepo = (%+v, %v), want single repo", got, err)
		}
	})

	t.Run("rejects a single configured repo that lacks the card branch", func(t *testing.T) {
		t.Parallel()
		_, err := selectCommandTaskRepo(Task{
			IssueBranchName: "fix/work-581-command-base-resolution",
			Repos:           repos[:1],
		}, func(repoURL, ref string) bool { return false })
		if err == nil || !strings.Contains(err.Error(), "fix/work-581-command-base-resolution") || !strings.Contains(err.Error(), repos[0].URL) {
			t.Fatalf("selectCommandTaskRepo error = %v, want missing-branch mismatch naming the repo", err)
		}
	})

	t.Run("names the branch and candidates when no configured repo carries the branch", func(t *testing.T) {
		t.Parallel()
		_, err := selectCommandTaskRepo(Task{
			IssueBranchName: "fix/work-581-command-base-resolution",
			Repos:           repos,
		}, func(repoURL, ref string) bool { return false })
		if err == nil || !strings.Contains(err.Error(), "fix/work-581-command-base-resolution") {
			t.Fatalf("selectCommandTaskRepo error = %v, want missing-branch mismatch", err)
		}
	})
}

func TestProbeBuiltinRuntime_CommandNeedsNoExternalBinary(t *testing.T) {
	t.Parallel()

	d := &Daemon{
		cfg:           Config{CLIVersion: "0.4.0"},
		logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		agentVersions: map[string]string{},
	}
	res := d.probeBuiltinRuntime(context.Background(), "command", AgentEntry{Command: "command"})
	if res.verdict != builtinProbeOK {
		t.Fatalf("verdict = %v (reason %q), want builtinProbeOK", res.verdict, res.reason)
	}
	if res.version != "0.4.0" {
		t.Errorf("version = %q, want 0.4.0", res.version)
	}
}

func TestLoadConfig_DisableCommandPrecedence(t *testing.T) {
	stageFakeAgent(t)
	homeDir := t.TempDir()
	redirectTestHome(t, homeDir)
	t.Setenv("SHELL", filepath.Join(t.TempDir(), "missing-shell"))
	base := Overrides{ServerURL: "http://localhost:0", WorkspacesRoot: t.TempDir()}

	// Default: command runtime is enabled.
	t.Setenv(agent.CommandDisabledEnv, "")
	cfg, err := LoadConfig(base)
	if err != nil {
		t.Fatalf("LoadConfig default: %v", err)
	}
	if cfg.DisableCommand {
		t.Fatal("DisableCommand = true, want false by default")
	}
	if _, ok := cfg.Agents["command"]; !ok {
		t.Fatal("command runtime missing from default Agents")
	}

	// Persisted config.json disable_command=true disables it when env is unset.
	if err := cli.SaveCLIConfig(cli.CLIConfig{DisableCommand: true}); err != nil {
		t.Fatalf("SaveCLIConfig: %v", err)
	}
	cfg, err = LoadConfig(base)
	if err != nil {
		t.Fatalf("LoadConfig config.json: %v", err)
	}
	if !cfg.DisableCommand {
		t.Fatal("DisableCommand = false, want true from config.json")
	}
	if _, ok := cfg.Agents["command"]; ok {
		t.Fatal("command runtime present despite disable_command=true in config.json")
	}

	// Explicit MULTICA_COMMAND_DISABLED=false overrides config.json.
	t.Setenv(agent.CommandDisabledEnv, "false")
	cfg, err = LoadConfig(base)
	if err != nil {
		t.Fatalf("LoadConfig env false: %v", err)
	}
	if cfg.DisableCommand {
		t.Fatal("DisableCommand = true, want false when MULTICA_COMMAND_DISABLED=false")
	}
	if _, ok := cfg.Agents["command"]; !ok {
		t.Fatal("command runtime missing when MULTICA_COMMAND_DISABLED=false overrides config.json")
	}

	// --no-command CLI override beats MULTICA_COMMAND_DISABLED=false.
	flagOverrides := base
	flagOverrides.DisableCommand = true
	cfg, err = LoadConfig(flagOverrides)
	if err != nil {
		t.Fatalf("LoadConfig --no-command: %v", err)
	}
	if !cfg.DisableCommand {
		t.Fatal("DisableCommand = false, want true when Overrides.DisableCommand=true")
	}
	if _, ok := cfg.Agents["command"]; ok {
		t.Fatal("command runtime present despite Overrides.DisableCommand=true")
	}

	// MULTICA_COMMAND_DISABLED=true overrides default/false config.json.
	if err := cli.SaveCLIConfig(cli.CLIConfig{DisableCommand: false}); err != nil {
		t.Fatalf("SaveCLIConfig false: %v", err)
	}
	t.Setenv(agent.CommandDisabledEnv, "true")
	cfg, err = LoadConfig(base)
	if err != nil {
		t.Fatalf("LoadConfig env true: %v", err)
	}
	if !cfg.DisableCommand {
		t.Fatal("DisableCommand = false, want true when MULTICA_COMMAND_DISABLED=true")
	}
	if _, ok := cfg.Agents["command"]; ok {
		t.Fatal("command runtime present despite MULTICA_COMMAND_DISABLED=true")
	}
}
