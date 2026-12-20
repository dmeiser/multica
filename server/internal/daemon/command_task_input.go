package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/internal/daemon/repocache"
	"github.com/multica-ai/multica/server/pkg/redact"
)

// CommandTaskInputVersion is the schema version of the JSON payload delivered
// to Command Agents over stdin.
const CommandTaskInputVersion = 1

// CommandTaskInput is the bounded, deterministic JSON payload passed over stdin
// when the daemon executes a Command Agent (`provider == "command"`).
type CommandTaskInput struct {
	SchemaVersion int                        `json:"schema_version"`
	TaskID        string                     `json:"task_id"`
	WorkspaceID   string                     `json:"workspace_id"`
	WorkspaceSlug string                     `json:"workspace_slug,omitempty"`
	AgentID       string                     `json:"agent_id"`
	AgentName     string                     `json:"agent_name,omitempty"`
	RuntimeID     string                     `json:"runtime_id"`
	Kind          string                     `json:"kind"`
	WorkDir       string                     `json:"work_dir"`
	Git           *CommandTaskGitInput       `json:"git,omitempty"`
	Workflow      *ProjectWorkflowData       `json:"workflow,omitempty"`
	Issue         *CommandTaskIssueInput     `json:"issue,omitempty"`
	Trigger       *CommandTaskTriggerInput   `json:"trigger,omitempty"`
	Autopilot     *CommandTaskAutopilotInput `json:"autopilot,omitempty"`
	Chat          *CommandTaskChatInput      `json:"chat,omitempty"`
	Project       *CommandTaskProjectInput   `json:"project,omitempty"`
	Repos         []RepoData                 `json:"repos,omitempty"`
	Initiator     *CommandTaskActorInput     `json:"initiator,omitempty"`
}

type CommandTaskGitInput struct {
	RepoDir    string `json:"repo_dir,omitempty"`
	WorkBranch string `json:"work_branch,omitempty"`
	BaseBranch string `json:"base_branch,omitempty"`
	BaseCommit string `json:"base_commit,omitempty"`
	// SourceWorkDir is the checkout directory that supplied a disposable
	// detached worktree (daemon-internal; never serialized to the agent).
	SourceWorkDir string `json:"-"`
}

type CommandTaskIssueInput struct {
	ID            string           `json:"id"`
	Identifier    string           `json:"identifier,omitempty"`
	Status        string           `json:"status,omitempty"`
	AssigneeType  string           `json:"assignee_type,omitempty"`
	AssigneeID    string           `json:"assignee_id,omitempty"`
	BranchName    string           `json:"branch_name,omitempty"`
	ChangedFields []string         `json:"changed_fields,omitempty"`
	Parent        *ParentIssueData `json:"parent,omitempty"`
}

type CommandTaskTriggerInput struct {
	CommentID         string                 `json:"comment_id,omitempty"`
	ThreadID          string                 `json:"thread_id,omitempty"`
	Content           string                 `json:"content,omitempty"`
	AuthorType        string                 `json:"author_type,omitempty"`
	AuthorName        string                 `json:"author_name,omitempty"`
	EditedAt          string                 `json:"edited_at,omitempty"`
	Revision          int64                  `json:"revision,omitempty"`
	CoalescedComments []CoalescedCommentData `json:"coalesced_comments,omitempty"`
	WakeupID          string                 `json:"wakeup_id,omitempty"`
	WakeupSystemRule  string                 `json:"wakeup_system_rule,omitempty"`
	HandoffNote       string                 `json:"handoff_note,omitempty"`
}

type CommandTaskAutopilotInput struct {
	ID             string          `json:"id,omitempty"`
	RunID          string          `json:"run_id,omitempty"`
	Title          string          `json:"title,omitempty"`
	Description    string          `json:"description,omitempty"`
	Source         string          `json:"source,omitempty"`
	TriggerPayload json.RawMessage `json:"trigger_payload,omitempty"`
}

type CommandTaskChatInput struct {
	SessionID   string               `json:"session_id"`
	ChannelType string               `json:"channel_type,omitempty"`
	ChatType    string               `json:"chat_type,omitempty"`
	InThread    bool                 `json:"in_thread,omitempty"`
	Message     string               `json:"message,omitempty"`
	Attachments []ChatAttachmentMeta `json:"attachments,omitempty"`
}

type CommandTaskProjectInput struct {
	ID          string                `json:"id"`
	Title       string                `json:"title,omitempty"`
	Description string                `json:"description,omitempty"`
	Archived    bool                  `json:"archived,omitempty"`
	Resources   []ProjectResourceData `json:"resources,omitempty"`
}

type CommandTaskActorInput struct {
	Type  string `json:"type,omitempty"`
	ID    string `json:"id,omitempty"`
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
}

func commandTaskKind(task Task) string {
	switch {
	case task.AutopilotRunID != "" || task.AutopilotID != "":
		return "autopilot"
	case task.ChatSessionID != "":
		return "chat"
	case task.QuickCreatePrompt != "":
		return "quick_create"
	case task.TriggerCommentID != "":
		return "comment"
	default:
		return "direct"
	}
}

func buildCommandTaskInput(task Task, workDir string, gitInfo ...*CommandTaskGitInput) CommandTaskInput {
	var agentName string
	if task.Agent != nil {
		agentName = task.Agent.Name
	}
	var resolvedGit *CommandTaskGitInput
	if len(gitInfo) > 0 {
		resolvedGit = gitInfo[0]
	}
	input := CommandTaskInput{
		SchemaVersion: CommandTaskInputVersion,
		TaskID:        task.ID,
		WorkspaceID:   task.WorkspaceID,
		WorkspaceSlug: task.WorkspaceSlug,
		AgentID:       task.AgentID,
		AgentName:     agentName,
		RuntimeID:     task.RuntimeID,
		Kind:          commandTaskKind(task),
		WorkDir:       workDir,
		Git:           resolvedGit,
		Workflow:      task.ProjectWorkflow,
		Repos:         task.Repos,
	}
	if task.IssueID != "" {
		branchName := task.IssueBranchName
		if branchName == "" && resolvedGit != nil {
			branchName = resolvedGit.WorkBranch
		}
		input.Issue = &CommandTaskIssueInput{
			ID:            task.IssueID,
			Identifier:    task.IssueIdentifier,
			Status:        task.IssueStatus,
			AssigneeType:  task.IssueAssigneeType,
			AssigneeID:    task.IssueAssigneeID,
			BranchName:    branchName,
			ChangedFields: task.IssueChangedFields,
			Parent:        task.ParentIssue,
		}
	}
	if task.TriggerCommentID != "" || task.TriggerCommentContent != "" || len(task.CoalescedComments) > 0 || task.WakeupID != "" || task.HandoffNote != "" {
		input.Trigger = &CommandTaskTriggerInput{
			CommentID:         task.TriggerCommentID,
			ThreadID:          task.TriggerThreadID,
			Content:           task.TriggerCommentContent,
			AuthorType:        task.TriggerAuthorType,
			AuthorName:        task.TriggerAuthorName,
			EditedAt:          task.TriggerCommentEditedAt,
			Revision:          task.TriggerCommentRevision,
			CoalescedComments: task.CoalescedComments,
			WakeupID:          task.WakeupID,
			WakeupSystemRule:  task.WakeupSystemRule,
			HandoffNote:       task.HandoffNote,
		}
	}
	if task.AutopilotID != "" || task.AutopilotRunID != "" {
		var payload json.RawMessage
		if trimmed := strings.TrimSpace(string(task.AutopilotTriggerPayload)); trimmed != "" && trimmed != "null" && json.Valid([]byte(trimmed)) {
			payload = json.RawMessage(trimmed)
		}
		input.Autopilot = &CommandTaskAutopilotInput{
			ID:             task.AutopilotID,
			RunID:          task.AutopilotRunID,
			Title:          task.AutopilotTitle,
			Description:    task.AutopilotDescription,
			Source:         task.AutopilotSource,
			TriggerPayload: payload,
		}
	}
	if task.ChatSessionID != "" {
		input.Chat = &CommandTaskChatInput{
			SessionID:   task.ChatSessionID,
			ChannelType: task.ChatChannelType,
			ChatType:    task.ChatType,
			InThread:    task.ChatInThread,
			Message:     task.ChatMessage,
			Attachments: task.ChatMessageAttachments,
		}
	}
	if task.ProjectID != "" {
		input.Project = &CommandTaskProjectInput{
			ID:          task.ProjectID,
			Title:       task.ProjectTitle,
			Description: task.ProjectDescription,
			Archived:    task.ProjectArchived,
			Resources:   task.ProjectResources,
		}
	}
	if task.InitiatorID != "" || task.InitiatorName != "" || task.InitiatorEmail != "" {
		input.Initiator = &CommandTaskActorInput{
			Type:  task.InitiatorType,
			ID:    task.InitiatorID,
			Name:  task.InitiatorName,
			Email: task.InitiatorEmail,
		}
	}
	return input
}

func buildCommandTaskInputJSON(task Task, workDir string, gitInfo ...*CommandTaskGitInput) (string, error) {
	raw, err := json.Marshal(buildCommandTaskInput(task, workDir, gitInfo...))
	if err != nil {
		return "", err
	}
	return string(raw) + "\n", nil
}

// expandCommandString expands ${VAR} and $VAR placeholders against env,
// falling back to os.Getenv when a key is not present in env.
func expandCommandString(s string, env map[string]string) string {
	if !strings.Contains(s, "$") {
		return s
	}
	return os.Expand(s, func(key string) string {
		if env != nil {
			if v, ok := env[key]; ok {
				return v
			}
		}
		return os.Getenv(key)
	})
}

// expandCommandArgs returns a copy of args with ${VAR} and $VAR placeholders
// expanded against env.
func expandCommandArgs(args []string, env map[string]string) []string {
	if len(args) == 0 {
		return nil
	}
	out := make([]string, len(args))
	for i, arg := range args {
		out[i] = expandCommandString(arg, env)
	}
	return out
}

func runCommandGitTrimmed(dir string, args ...string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", fmt.Errorf("empty git directory")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fullArgs := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func isCommandGitWorkTree(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	out, err := runCommandGitTrimmed(dir, "rev-parse", "--is-inside-work-tree")
	return err == nil && out == "true"
}

func commandGitRefExists(dir, ref string) bool {
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(ref) == "" {
		return false
	}
	_, err := runCommandGitTrimmed(dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	return err == nil
}

// findCommandGitRepoInDir returns dir if it is itself a git worktree, or the
// first immediate child directory of dir that is a git worktree (such as a
// `<workdir>/<repo-name>` checkout created by an earlier task's `multica repo checkout`).
func findCommandGitRepoInDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	if isCommandGitWorkTree(dir) {
		return dir
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		candidate := filepath.Join(dir, entry.Name())
		if isCommandGitWorkTree(candidate) {
			return candidate
		}
	}
	return ""
}

// selectCommandTaskRepo picks the repository from task.Repos that matches
// task.IssueRepoURL using daemon.repoIdentity.
//
//   - When task.IssueRepoURL is set, it matches by canonical repoIdentity and
//     returns an error on a miss rather than guessing task.Repos[0].
//   - When task.IssueRepoURL is empty and there is a single candidate repo, it
//     selects that repo.
//   - When task.IssueRepoURL is empty across multiple candidate repos and
//     task.IssueBranchName is set, it consults hasRefInRepo (when provided) and
//     selects the unique repository containing that branch.
func selectCommandTaskRepo(task Task, hasRefInRepo func(repoURL, ref string) bool) (RepoData, error) {
	if len(task.Repos) == 0 {
		return RepoData{}, nil
	}
	if strings.TrimSpace(task.IssueRepoURL) != "" {
		target := repoIdentity(task.IssueRepoURL)
		if target != "" {
			for _, r := range task.Repos {
				if strings.EqualFold(repoIdentity(r.URL), target) {
					return r, nil
				}
			}
		}
		return RepoData{}, fmt.Errorf("issue repository %q is not among the %d configured task repositories", redactCommandRepoURL(task.IssueRepoURL), len(task.Repos))
	}
	branch := strings.TrimSpace(task.IssueBranchName)
	if len(task.Repos) == 1 && strings.TrimSpace(task.Repos[0].URL) != "" {
		// Even with a single configured repository, never silently fall back to
		// its default branch when the card's branch is absent from it.
		if branch != "" && hasRefInRepo != nil && !hasRefInRepo(task.Repos[0].URL, branch) {
			return RepoData{}, fmt.Errorf("configured repository %s does not contain branch %q", redactCommandRepoURL(task.Repos[0].URL), branch)
		}
		return task.Repos[0], nil
	}
	if branch != "" && hasRefInRepo != nil {
		var matches []RepoData
		var candidates []string
		for _, r := range task.Repos {
			if strings.TrimSpace(r.URL) == "" {
				continue
			}
			candidates = append(candidates, redactCommandRepoURL(r.URL))
			if hasRefInRepo(r.URL, branch) {
				matches = append(matches, r)
			}
		}
		if len(matches) == 1 {
			return matches[0], nil
		}
		if len(matches) > 1 {
			return RepoData{}, fmt.Errorf("branch %q exists in %d configured repositories; attach a repository resource to the project or link a pull request to disambiguate", branch, len(matches))
		}
		return RepoData{}, fmt.Errorf("branch %q was not found in any configured repository (%s)", branch, strings.Join(candidates, ", "))
	}
	return RepoData{}, fmt.Errorf("cannot select an unambiguous repository among %d configured repositories (issue_repo_url=%q, issue_branch_name=%q)", len(task.Repos), redactCommandRepoURL(task.IssueRepoURL), branch)
}

// commandRemoteHasBranch asks the repository's remote whether refs/heads/<ref>
// exists, using a bounded git ls-remote so a stale bare cache cannot rule out
// a freshly pushed card branch.
func commandRemoteHasBranch(ctx context.Context, repoURL, branch string) bool {
	repoURL = strings.TrimSpace(repoURL)
	branch = strings.TrimSpace(branch)
	if repoURL == "" || branch == "" || strings.ContainsAny(branch, " \t\n~^:?*[\\") || strings.HasPrefix(branch, "-") {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "ls-remote", "--exit-code", "--heads", repoURL, "refs/heads/"+branch).Output()
	return err == nil && strings.TrimSpace(string(out)) != ""
}

var commandCardKeyRE = regexp.MustCompile(`[a-z0-9]+-[0-9]+`)

// redactedCommandError scrubs credentials from Error() while preserving the
// wrapped cause for errors.Is / errors.As classification by callers.
type redactedCommandError struct {
	err error
}

func (e redactedCommandError) Error() string { return redactCommandErrorText(e.err) }
func (e redactedCommandError) Unwrap() error { return e.err }

// redactCommandCredentials strips URL userinfo (user[:password]@) anywhere in
// a message and scrubs token patterns, so wrapped git errors (git clone/fetch
// stderr echoes the remote URL) cannot leak credentials into logs or comments.
func redactCommandCredentials(s string) string {
	return redact.Credentials(s)
}

func redactCommandErrorText(err error) string {
	if err == nil {
		return ""
	}
	return redactCommandCredentials(err.Error())
}

// redactCommandRepoURL strips URL userinfo (user[:password]@) and scrubs
// token patterns before a repository URL is written to logs or task errors.
func redactCommandRepoURL(raw string) string {
	return redact.URL(raw)
}

func commandCheckoutOrigin(dir string) string {
	out, err := runCommandGitTrimmed(dir, "config", "--get", "remote.origin.url")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func commandCheckoutHasBranch(dir, branch string) bool {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return false
	}
	return commandGitRefExists(dir, "refs/heads/"+branch) ||
		commandGitRefExists(dir, "refs/remotes/origin/"+branch) ||
		commandGitRefExists(dir, branch)
}

func isPerTaskAgentBranch(branch string) bool {
	return strings.HasPrefix(branch, "agent/") || strings.HasPrefix(branch, "code-review/")
}

// commandBranchNamesCard reports whether branch carries the issue identifier
// slug (e.g. fix/work-582-...). A branch naming a different card key with the
// same prefix (work-999) is not this card's branch; unrelated hyphenated
// words such as exits-2 or cve-2024 are ignored.
func commandBranchNamesCard(branch, identifier string) bool {
	slug := strings.ToLower(strings.TrimSpace(identifier))
	if slug == "" {
		return false
	}
	prefix, _, _ := strings.Cut(slug, "-")
	matched := false
	for _, key := range commandCardKeyRE.FindAllString(strings.ToLower(branch), -1) {
		if key == slug {
			matched = true
		} else if strings.HasPrefix(key, prefix+"-") {
			return false
		}
	}
	return matched
}

// commandCheckoutAttributable reports whether an ahead-of-base checkout can be
// positively attributed to the card when no branch/PR is linked on the issue.
func commandCheckoutAttributable(origin, headRef string, task Task) bool {
	if origin == "" {
		return commandBranchNamesCard(headRef, task.IssueIdentifier)
	}
	if len(task.Repos) > 1 {
		originID := repoIdentity(origin)
		for _, repo := range task.Repos {
			if want := repoIdentity(repo.URL); want != "" && strings.EqualFold(originID, want) {
				if task.IssueIdentifier != "" {
					return commandBranchNamesCard(headRef, task.IssueIdentifier)
				}
				return !commandCardKeyRE.MatchString(strings.ToLower(headRef))
			}
		}
		return commandBranchNamesCard(headRef, task.IssueIdentifier)
	}
	if len(task.Repos) == 1 {
		if want := repoIdentity(task.Repos[0].URL); want != "" && strings.EqualFold(repoIdentity(origin), want) {
			if task.IssueIdentifier != "" {
				return commandBranchNamesCard(headRef, task.IssueIdentifier)
			}
			return !commandCardKeyRE.MatchString(strings.ToLower(headRef))
		}
		return commandBranchNamesCard(headRef, task.IssueIdentifier)
	}
	if task.IssueIdentifier != "" {
		return commandBranchNamesCard(headRef, task.IssueIdentifier)
	}
	return !commandCardKeyRE.MatchString(strings.ToLower(headRef))
}

// commandCheckoutHasCardWork reports whether a checkout whose branch was not
// recorded on the issue actually sits on a card branch ahead of the base tip,
// along with the resolved base ref (empty when no base ref could be found).
func commandCheckoutHasCardWork(dir, headRef string) (bool, string) {
	switch headRef {
	case "main", "master", "dev", "trunk", "develop":
		return false, headRef
	}
	baseRef := ""
	if out, err := runCommandGitTrimmed(dir, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil && out != "" && commandGitRefExists(dir, out) {
		baseRef = out
	}
	if baseRef == "" {
		for _, candidate := range []string{
			"origin/main", "origin/master", "origin/dev", "origin/trunk", "origin/develop",
			"main", "master", "dev", "trunk", "develop",
		} {
			if commandGitRefExists(dir, candidate) {
				baseRef = candidate
				break
			}
		}
	}
	if baseRef == "" {
		return false, ""
	}
	out, err := runCommandGitTrimmed(dir, "rev-list", "--count", baseRef+".."+headRef)
	if err != nil {
		return false, ""
	}
	return out != "" && out != "0", baseRef
}

// commandCheckoutMismatch explains why a checkout discovered in an issue or
// prior task workdir must not be adopted for this card. A checkout of another
// repository, or one that carries neither the card's branch nor its remote,
// would otherwise be reviewed as an empty diff against the wrong repository.
func commandCheckoutMismatch(dir string, task Task) string {
	origin := commandCheckoutOrigin(dir)
	if repoURL := strings.TrimSpace(task.IssueRepoURL); repoURL != "" && origin != "" {
		if !strings.EqualFold(repoIdentity(origin), repoIdentity(repoURL)) {
			return fmt.Sprintf("checkout %s has origin %s, want %s", dir, redactCommandRepoURL(origin), redactCommandRepoURL(repoURL))
		}
	}
	branch := strings.TrimSpace(task.IssueBranchName)
	if branch == "" {
		if task.IssueID == "" {
			return ""
		}
		// An unlinked issue with no recorded branch must not adopt a checkout
		// left on a synthetic per-task agent branch from an earlier fallback.
		headRef, err := runCommandGitTrimmed(dir, "rev-parse", "--abbrev-ref", "HEAD")
		if err != nil || headRef == "" || headRef == "HEAD" || isPerTaskAgentBranch(headRef) {
			return fmt.Sprintf("checkout %s (origin %s) has no card branch (HEAD %q and no linked branch on the issue)", dir, redactCommandRepoURL(origin), headRef)
		}
		if hasWork, baseRef := commandCheckoutHasCardWork(dir, headRef); !hasWork {
			if baseRef == "" {
				return fmt.Sprintf("checkout %s (origin %s) has unknown base (no base ref resolved for HEAD %q and no linked branch on the issue)", dir, redactCommandRepoURL(origin), headRef)
			}
			return fmt.Sprintf("checkout %s (origin %s) has no card work (HEAD %q is at the base tip and no linked branch on the issue)", dir, redactCommandRepoURL(origin), headRef)
		}
		if !commandCheckoutAttributable(origin, headRef, task) {
			return fmt.Sprintf("checkout %s (origin %s) cannot be attributed to card %s (branch %q, no linked branch on the issue)", dir, redactCommandRepoURL(origin), task.IssueIdentifier, headRef)
		}
		return ""
	}
	if commandCheckoutHasBranch(dir, branch) {
		return ""
	}
	if origin != "" {
		// A prior lane may have pushed the branch after this checkout last
		// fetched; try once to fetch the exact branch before rejecting it.
		_, _ = runCommandGitTrimmed(dir, "fetch", "--no-tags", "--quiet", "origin",
			"+refs/heads/"+branch+":refs/remotes/origin/"+branch)
		if commandCheckoutHasBranch(dir, branch) {
			return ""
		}
		return fmt.Sprintf("checkout %s (origin %s) does not carry branch %q", dir, redactCommandRepoURL(origin), branch)
	}
	return fmt.Sprintf("checkout %s does not carry branch %q", dir, branch)
}

// commandTaskRecordedWorkDir returns the workdir a Command Agent task should
// report on completion. A command task may prepare a fresh, empty per-task
// workdir and then run inside a prior lane's checkout (or a detached worktree
// of it); recording the empty per-task workdir hides the checkout that holds
// the card's branch from the next command lane. sourceWorkDir identifies the
// checkout that actually supplied a detached worktree.
func commandTaskRecordedWorkDir(task Task, env *execenv.Environment, execCwd, sourceWorkDir string) string {
	if env == nil {
		return ""
	}
	if strings.TrimSpace(execCwd) == "" || sameExistingDir(execCwd, env.WorkDir) {
		return env.WorkDir
	}
	if rel, relErr := filepath.Rel(env.WorkDir, execCwd); relErr == nil && rel != ".." &&
		!filepath.IsAbs(rel) && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return env.WorkDir
	}
	if sourceWorkDir = strings.TrimSpace(sourceWorkDir); sourceWorkDir != "" {
		return sourceWorkDir
	}
	for _, prior := range []string{task.PriorWorkDir, task.IssueWorkDir} {
		prior = strings.TrimSpace(prior)
		if prior == "" {
			continue
		}
		if sameExistingDir(execCwd, prior) {
			return prior
		}
		if rel, relErr := filepath.Rel(prior, execCwd); relErr == nil && rel != ".." &&
			!filepath.IsAbs(rel) && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return prior
		}
	}
	return execCwd
}

func (d *Daemon) checkoutCommandTaskRepo(ctx context.Context, task Task, workDir string, taskLog *slog.Logger) (string, error) {
	if d == nil || d.repoCache == nil || len(task.Repos) == 0 || strings.TrimSpace(workDir) == "" {
		return "", nil
	}
	hasRefInRepo := func(rawURL, ref string) bool {
		registeredURL := d.resolveWorkspaceRepoURL(task.WorkspaceID, strings.TrimSpace(rawURL))
		if registeredURL == "" {
			registeredURL = strings.TrimSpace(rawURL)
		}
		if barePath := d.repoCache.Lookup(task.WorkspaceID, registeredURL); barePath != "" &&
			(commandGitRefExists(barePath, "refs/heads/"+ref) ||
				commandGitRefExists(barePath, "refs/remotes/origin/"+ref) ||
				commandGitRefExists(barePath, ref)) {
			return true
		}
		// The bare cache may predate the branch push; ask the remote before
		// ruling the branch out of this repository.
		return commandRemoteHasBranch(ctx, registeredURL, ref)
	}
	selectedRepo, selErr := selectCommandTaskRepo(task, hasRefInRepo)
	if selErr != nil {
		if taskLog != nil {
			taskLog.Warn("command agent: could not select unambiguous repository for task",
				"issue_repo_url", redactCommandRepoURL(task.IssueRepoURL),
				"issue_branch_name", task.IssueBranchName,
				"candidate_repos", len(task.Repos),
				"error", selErr,
			)
		}
		return "", selErr
	}
	repoURL := strings.TrimSpace(selectedRepo.URL)
	if repoURL == "" {
		return "", nil
	}
	registeredURL, err := d.ensureRepoReady(ctx, task.WorkspaceID, repoURL)
	if err != nil {
		if taskLog != nil {
			taskLog.Warn("command agent: automatic repo readiness failed", "url", redactCommandRepoURL(repoURL), "error", redactCommandErrorText(err))
		}
		return "", fmt.Errorf("prepare repository %s: %w", redactCommandRepoURL(repoURL), redactedCommandError{err})
	}
	checkoutRef := strings.TrimSpace(task.IssueBranchName)
	if checkoutRef == "" {
		checkoutRef = strings.TrimSpace(selectedRepo.Ref)
	}
	if checkoutRef == "" {
		checkoutRef = d.taskRepoDefaultRef(task.WorkspaceID, task.ID, registeredURL)
	}
	var agentName string
	if task.Agent != nil {
		agentName = task.Agent.Name
	}
	params := repocache.WorktreeParams{
		WorkspaceID:         task.WorkspaceID,
		RepoURL:             registeredURL,
		WorkDir:             workDir,
		Ref:                 checkoutRef,
		AgentName:           agentName,
		TaskID:              task.ID,
		CoAuthoredByEnabled: d.workspaceCoAuthoredByEnabled(task.WorkspaceID),
		LockWaitTimeout:     repoCheckoutLockWaitTimeout,
	}
	var result *repocache.WorktreeResult
	if cache, ok := d.repoCache.(interface {
		CreateWorktreeContext(context.Context, repocache.WorktreeParams) (*repocache.WorktreeResult, error)
	}); ok {
		result, err = cache.CreateWorktreeContext(ctx, params)
	} else {
		result, err = d.repoCache.CreateWorktree(params)
	}
	if err != nil || result == nil {
		if taskLog != nil {
			taskLog.Warn("command agent: automatic repo checkout failed", "url", redactCommandRepoURL(registeredURL), "ref", checkoutRef, "error", redactCommandErrorText(err))
		}
		if err != nil {
			return "", fmt.Errorf("check out repository %s (ref %q): %w", redactCommandRepoURL(registeredURL), checkoutRef, redactedCommandError{err})
		}
		return "", fmt.Errorf("check out repository %s (ref %q): empty worktree result", redactCommandRepoURL(registeredURL), checkoutRef)
	}
	return result.Path, nil
}

// prepareDetachedCommandWorktree creates a disposable detached git worktree
// inside envRoot checked out at targetRef (or HEAD when targetRef is empty or
// not found), without creating any `agent/<command-agent>/...` branch in the
// source repository. The returned cleanup function removes the worktree on exit.
func prepareDetachedCommandWorktree(sourceRepoDir, envRoot, targetRef string) (worktreeCwd string, cleanup func(), ok bool) {
	if !isCommandGitWorkTree(sourceRepoDir) || strings.TrimSpace(envRoot) == "" {
		return "", nil, false
	}
	gitRoot, err := runCommandGitTrimmed(sourceRepoDir, "rev-parse", "--show-toplevel")
	if err != nil || gitRoot == "" {
		return "", nil, false
	}
	sourceCanonical := sourceRepoDir
	if resolved, evalErr := filepath.EvalSymlinks(sourceRepoDir); evalErr == nil {
		sourceCanonical = resolved
	}
	rel, relErr := filepath.Rel(gitRoot, sourceCanonical)
	if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		rel = "."
	}

	wtPath := filepath.Join(envRoot, "command-worktree")
	_ = os.RemoveAll(wtPath)
	_, _ = runCommandGitTrimmed(gitRoot, "worktree", "prune")

	checkoutTarget := "HEAD"
	if trimmedRef := strings.TrimSpace(targetRef); trimmedRef != "" {
		switch {
		case commandGitRefExists(gitRoot, "refs/heads/"+trimmedRef):
			checkoutTarget = "refs/heads/" + trimmedRef
		case commandGitRefExists(gitRoot, "refs/remotes/origin/"+trimmedRef):
			checkoutTarget = "refs/remotes/origin/" + trimmedRef
		case commandGitRefExists(gitRoot, trimmedRef):
			checkoutTarget = trimmedRef
		}
	}

	if _, err := runCommandGitTrimmed(gitRoot, "worktree", "add", "--detach", wtPath, checkoutTarget); err != nil {
		return "", nil, false
	}
	cleanup = func() {
		_, _ = runCommandGitTrimmed(gitRoot, "worktree", "remove", "--force", wtPath)
		_ = os.RemoveAll(wtPath)
		_, _ = runCommandGitTrimmed(gitRoot, "worktree", "prune")
	}
	return filepath.Join(wtPath, rel), cleanup, true
}

// resolveCommandGitContext locates or prepares the git working tree for a
// Command Agent task and resolves MULTICA_WORK_BRANCH, MULTICA_BASE_BRANCH,
// and MULTICA_BASE_COMMIT.
//
// When the project has a local_directory resource in worktree mode (or a prior
// issue checkout on disk), it creates a disposable detached worktree directly
// at the issue's active branch without creating a new `agent/<command-agent>/...`
// branch or auto-committing tool cache artifacts.
func resolveCommandGitContext(
	ctx context.Context,
	d *Daemon,
	task Task,
	env *execenv.Environment,
	localAssignment *localDirectoryAssignment,
	configuredWorkDir string,
	taskLog *slog.Logger,
) (execCwd string, gitInfo *CommandTaskGitInput, cleanup func(), err error) {
	var baseDir string
	var envRoot string
	if env != nil {
		baseDir = env.WorkDir
		envRoot = env.RootDir
	}

	var sourceRepoDir string
	var sourceWorkDir string
	if localAssignment != nil && isCommandGitWorkTree(localAssignment.AbsPath) {
		sourceRepoDir = localAssignment.AbsPath
		if !localAssignment.UsesWorktree() {
			baseDir = localAssignment.AbsPath
		} else if wtCwd, wtCleanup, ok := prepareDetachedCommandWorktree(localAssignment.AbsPath, envRoot, task.IssueBranchName); ok {
			baseDir = wtCwd
			cleanup = wtCleanup
			sourceWorkDir = localAssignment.AbsPath
		} else {
			baseDir = localAssignment.AbsPath
		}
	} else if !isCommandGitWorkTree(baseDir) {
		var rejected []string
		for _, dir := range []string{task.IssueWorkDir, task.PriorWorkDir} {
			found := findCommandGitRepoInDir(dir)
			if found == "" {
				continue
			}
			if mismatch := commandCheckoutMismatch(found, task); mismatch != "" {
				rejected = append(rejected, mismatch)
				if taskLog != nil {
					taskLog.Warn("command agent: ignoring prior checkout that does not carry the card's repository/branch",
						"checkout", found,
						"issue_repo_url", redactCommandRepoURL(task.IssueRepoURL),
						"issue_branch_name", task.IssueBranchName,
					)
				}
				continue
			}
			sourceRepoDir = found
			if dir == task.IssueWorkDir {
				if wtCwd, wtCleanup, ok := prepareDetachedCommandWorktree(found, envRoot, task.IssueBranchName); ok {
					baseDir = wtCwd
					cleanup = wtCleanup
					sourceWorkDir = dir
				} else {
					baseDir = found
				}
			} else {
				baseDir = found
			}
			break
		}
		if sourceRepoDir == "" {
			if checkedOut, checkoutErr := d.checkoutCommandTaskRepo(ctx, task, baseDir, taskLog); checkoutErr != nil {
				if len(rejected) > 0 {
					return baseDir, nil, nil, fmt.Errorf("%w (rejected prior checkout: %s)", checkoutErr, strings.Join(rejected, "; "))
				}
				return baseDir, nil, nil, checkoutErr
			} else if checkedOut != "" {
				if task.IssueBranchName == "" && task.IssueID != "" {
					// CreateWorktree always mints agent/<agent>/<taskKey>; without a
					// linked PR or recorded branch that placeholder sits at the base
					// tip and would be reviewed as an empty range.
					headRef, headErr := runCommandGitTrimmed(checkedOut, "rev-parse", "--abbrev-ref", "HEAD")
					if headErr != nil || headRef == "" || headRef == "HEAD" || isPerTaskAgentBranch(headRef) {
						return baseDir, nil, nil, fmt.Errorf("cannot resolve a card branch for issue %s in repository %s: no linked pull request or recorded branch (checkout is on synthetic branch %q)", task.IssueID, redactCommandRepoURL(commandCheckoutOrigin(checkedOut)), headRef)
					}
				}
				sourceRepoDir = checkedOut
				baseDir = checkedOut
			}
		}
	}

	execCwd = baseDir
	if trimmedCfgDir := strings.TrimSpace(configuredWorkDir); trimmedCfgDir != "" {
		if filepath.IsAbs(trimmedCfgDir) {
			execCwd = trimmedCfgDir
		} else if baseDir != "" {
			execCwd = filepath.Join(baseDir, trimmedCfgDir)
		} else {
			execCwd = trimmedCfgDir
		}
	}

	if !isCommandGitWorkTree(execCwd) {
		return execCwd, nil, cleanup, nil
	}

	repoRoot, err := runCommandGitTrimmed(execCwd, "rev-parse", "--show-toplevel")
	if err != nil || repoRoot == "" {
		repoRoot = execCwd
	}

	workBranch := strings.TrimSpace(task.IssueBranchName)
	if workBranch != "" && !commandGitRefExists(execCwd, "refs/heads/"+workBranch) && commandGitRefExists(execCwd, "refs/remotes/origin/"+workBranch) {
		_, _ = runCommandGitTrimmed(execCwd, "branch", "-f", workBranch, "refs/remotes/origin/"+workBranch)
	}

	var baseBranch string
	if originHead, err := runCommandGitTrimmed(execCwd, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil && originHead != "" {
		baseBranch = strings.TrimPrefix(originHead, "origin/")
	}
	if baseBranch == "" && sourceRepoDir != "" {
		if rootBranch, err := runCommandGitTrimmed(sourceRepoDir, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil && rootBranch != "" && rootBranch != workBranch {
			baseBranch = rootBranch
		}
	}
	if baseBranch == "" {
		for _, candidate := range []string{"main", "master", "trunk", "develop"} {
			if commandGitRefExists(execCwd, "refs/heads/"+candidate) || commandGitRefExists(execCwd, "refs/remotes/origin/"+candidate) {
				baseBranch = candidate
				break
			}
		}
	}
	if baseBranch == "" {
		baseBranch = "main"
	}

	if workBranch == "" {
		if headRef, err := runCommandGitTrimmed(execCwd, "rev-parse", "--abbrev-ref", "HEAD"); err == nil && headRef != "" && headRef != "HEAD" {
			workBranch = headRef
		} else if sourceRepoDir != "" {
			if srcHeadRef, err := runCommandGitTrimmed(sourceRepoDir, "rev-parse", "--abbrev-ref", "HEAD"); err == nil && srcHeadRef != "" && srcHeadRef != "HEAD" {
				workBranch = srcHeadRef
			}
		}
		if workBranch == "" {
			if headSHA, err := runCommandGitTrimmed(execCwd, "rev-parse", "--verify", "HEAD"); err == nil {
				workBranch = headSHA
			}
		}
	}

	var baseCommit string
	if baseBranch != "" && workBranch != "" {
		if mb, err := runCommandGitTrimmed(execCwd, "merge-base", "origin/"+baseBranch, workBranch); err == nil && mb != "" {
			baseCommit = mb
		} else if mb, err := runCommandGitTrimmed(execCwd, "merge-base", baseBranch, workBranch); err == nil && mb != "" {
			baseCommit = mb
		}
	}
	if baseCommit == "" && baseBranch != "" {
		if sha, err := runCommandGitTrimmed(execCwd, "rev-parse", "--verify", baseBranch); err == nil {
			baseCommit = sha
		}
	}

	return execCwd, &CommandTaskGitInput{
		RepoDir:       repoRoot,
		WorkBranch:    workBranch,
		BaseBranch:    baseBranch,
		BaseCommit:    baseCommit,
		SourceWorkDir: sourceWorkDir,
	}, cleanup, nil
}
