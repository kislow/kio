package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/kislow/kio/internal/ki"
	"github.com/kislow/kio/pkg/projects"
)

// gcRow is what `ki delegate gc` decided for one worktree.
type gcRow struct {
	Job       string `json:"job"`
	Repo      string `json:"repo"`
	Branch    string `json:"branch,omitempty"`
	Worktree  string `json:"worktree"`
	SizeBytes int64  `json:"size_bytes"`
	// Action is "remove" (dry run), "removed" or "skip"; Reason says why a skip, or what failed.
	Action string `json:"action"`
	Reason string `json:"reason,omitempty"`
}

// generatedChurn are tracked files a build rewrites on its own (Flutter's plugin
// registrants and Xcode settings), which never count as work.
var generatedChurn = regexp.MustCompile(`(^|/)(ios|macos)/.*(GeneratedPluginRegistrant\.[a-z]+|Generated\.xcconfig|flutter_export_environment\.sh|/ephemeral/)`)

const gcUsage = "usage: ki delegate gc [--dry-run] [--older-than DURATION] [--repo NAME|PATH] [--json]"

// gcResumeWindow is how long gc keeps a QUOTA or STALLED job, which
// `ki delegate resume` can still continue, unless --older-than says otherwise.
const gcResumeWindow = 24 * time.Hour

// delegateGC removes the worktree and local branch of every finished job whose
// work is safe on the remote, and says why it kept each of the others.
func (a *App) delegateGC(ctx context.Context, args []string) error {
	dry, asJSON, repo := false, false, ""
	olderThan := gcResumeWindow
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--dry-run":
			dry = true
		case args[i] == "--json":
			asJSON = true
		case args[i] == "--older-than" && i+1 < len(args):
			d, err := time.ParseDuration(args[i+1])
			if err != nil || d < 0 {
				return fail("--older-than %q: use a duration like 24h", args[i+1])
			}
			olderThan = d
			i++
		case args[i] == "--repo" && i+1 < len(args):
			repo = args[i+1]
			i++
		default:
			return fail("%s", gcUsage)
		}
	}
	rows, err := a.gcPlan(ctx, repo, olderThan)
	if err != nil {
		return err
	}
	for i := range rows {
		if rows[i].Action != "remove" || dry {
			continue
		}
		if err := a.gcRemove(ctx, &rows[i]); err != nil {
			rows[i].Action, rows[i].Reason = "skip", err.Error()
		} else {
			rows[i].Action = "removed"
		}
	}
	return a.printGC(rows, asJSON, dry)
}

// gcPlan decides, per worktree, whether it may go. A worktree is judged by its
// newest job, and never while a running job uses it (a --here job runs inside
// another job's worktree). A QUOTA or STALLED job that ended less than olderThan
// ago stays, because it can still be resumed.
func (a *App) gcPlan(ctx context.Context, repo string, olderThan time.Duration) ([]gcRow, error) {
	ledger, err := ki.ReadLedger(filepath.Join(a.jobsDir(), ki.LedgerFile))
	if err != nil {
		return nil, fmt.Errorf("reading the job ledger: %w", err)
	}
	live, err := ki.ReadRunning(a.jobsDir())
	if err != nil {
		return nil, fmt.Errorf("reading running jobs: %w", err)
	}
	inUse := map[string]string{}
	var lost []ki.Result
	for _, j := range live {
		if j.Status == ki.JobRunning {
			inUse[filepath.Clean(j.Worktree)] = j.ID
		} else {
			lost = append(lost, j)
		}
	}
	jobs := append(slices.Clone(ledger), lost...)
	newest := map[string]ki.Result{}
	var order []string
	for _, j := range jobs {
		if j.Worktree == "" || j.Repo == "" || j.Kind == ki.KindAsk || j.Kind == ki.KindSkill {
			continue
		}
		wt := filepath.Clean(j.Worktree)
		if _, seen := newest[wt]; !seen {
			order = append(order, wt)
		}
		newest[wt] = j
	}
	var cands []string
	for _, wt := range order {
		j := newest[wt]
		if !gcRepoMatches(j.Repo, repo) || !ownWorktree(j.Repo, wt) {
			continue
		}
		if _, err := os.Stat(wt); err != nil {
			continue
		}
		cands = append(cands, wt)
	}
	// A tracking ref can be stale (a branch deleted on the remote), so refresh
	// each repo once before judging what is pushed.
	fetched := map[string]string{}
	ids := &gcIdentities{app: a, tokens: map[string]string{}}
	now := a.now()
	var rows []gcRow
	for _, wt := range cands {
		j := newest[wt]
		if _, done := fetched[j.Repo]; !done {
			fetched[j.Repo] = fetchOrigin(ctx, j.Repo)
		}
		row := gcRow{Job: j.ID, Repo: j.Repo, Branch: j.Branch, Worktree: wt, Action: "remove"}
		row.SizeBytes = dirSize(wt)
		reason := fetched[j.Repo]
		if reason == "" {
			reason = a.gcReason(ctx, j, wt, inUse, ids, now, olderThan)
		}
		if reason != "" {
			row.Action, row.Reason = "skip", reason
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// fetchOrigin refreshes origin's branches in root and drops the ones the remote
// deleted. It returns why that failed, "" on success.
func fetchOrigin(ctx context.Context, root string) string {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "fetch", "--prune", "origin") // #nosec G204 -- fixed binary and arguments
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := firstLine(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return "cannot fetch origin: " + msg
	}
	return ""
}

func gcRepoMatches(root, want string) bool {
	return want == "" || want == root || want == filepath.Base(root)
}

// ownWorktree is whether wt is one of the worktrees ki made for repo root,
// which sit in <root>-worktrees. A --here job records the checkout itself.
func ownWorktree(root, wt string) bool {
	return filepath.Dir(wt) == filepath.Join(filepath.Dir(root), filepath.Base(root)+"-worktrees")
}

// gcReason is why the worktree must stay, "" when removing it loses nothing.
func (a *App) gcReason(ctx context.Context, j ki.Result, wt string, inUse map[string]string, ids *gcIdentities, now time.Time, olderThan time.Duration) string {
	if id, ok := inUse[wt]; ok {
		return "in use by running job " + id
	}
	switch j.Status {
	case ki.JobStalled, ki.JobQuota:
		if age := now.Sub(j.Ended()); age < olderThan {
			return fmt.Sprintf("%s %s ago, can still be resumed (kept for %s, see --older-than)", j.Status, ki.Age(max(age, 0)), ki.Age(olderThan))
		}
	case ki.JobPR, ki.JobDone, ki.JobFailed, ki.JobLost:
	default:
		return "job is " + j.Status
	}
	branch := git(ctx, wt, "rev-parse", "--abbrev-ref", "HEAD")
	if branch == "" {
		return "cannot read the worktree's branch"
	}
	merged := false
	if j.Status == ki.JobPR {
		token, problem := ids.token(ctx, j.Repo)
		if problem != "" {
			return problem
		}
		state, err := a.prState(ctx, token, j.Detail)
		switch {
		case err != nil:
			return fmt.Sprintf("cannot read the pull request: %v", err)
		case state == "OPEN":
			return "pull request is open"
		case state == "MERGED":
			merged = true
		case state != "CLOSED":
			return "pull request is " + strings.ToLower(state)
		}
	}
	if reason := unpushed(ctx, wt, branch, merged); reason != "" {
		return reason
	}
	if dirty := dirtyFiles(ctx, wt); len(dirty) > 0 {
		return fmt.Sprintf("%d uncommitted files (%s)", len(dirty), dirty[0])
	}
	return ""
}

// unpushed is why the commits of wt are not all on the remote. A merged pull
// request whose branch the remote deleted counts as pushed: it is in the base.
func unpushed(ctx context.Context, wt, branch string, merged bool) string {
	if branch == "HEAD" {
		if git(ctx, wt, "branch", "-r", "--contains", "HEAD") == "" {
			return "detached HEAD is on no remote branch"
		}
		return ""
	}
	remote := "origin/" + branch
	if git(ctx, wt, "rev-parse", "--verify", "--quiet", "refs/remotes/"+remote) == "" {
		if merged {
			return ""
		}
		return "branch is not on origin"
	}
	out := git(ctx, wt, "rev-list", "--count", remote+"..HEAD")
	n, err := strconv.Atoi(out)
	if err != nil {
		return "cannot compare with " + remote
	}
	if n > 0 {
		return fmt.Sprintf("%d commits not pushed", n)
	}
	return ""
}

// dirtyFiles lists the changed or new files of wt that a build did not write.
// Ignored files (build output) do not show in status.
func dirtyFiles(ctx context.Context, wt string) []string {
	cmd := exec.CommandContext(ctx, "git", "status", "--porcelain", "-z", "--untracked-files=all") // #nosec G204 -- fixed binary and arguments
	cmd.Dir = wt
	out, err := cmd.Output()
	if err != nil {
		return []string{"git status failed"}
	}
	var files []string
	entries := strings.Split(string(out), "\x00")
	for i := 0; i < len(entries); i++ {
		e := entries[i]
		if len(e) < 4 {
			continue
		}
		if e[0] == 'R' || e[0] == 'C' {
			i++ // the source path of a rename follows as its own entry
		}
		if path := e[3:]; !generatedChurn.MatchString(path) {
			files = append(files, path)
		}
	}
	return files
}

// gcRemove drops the worktree, then its local branch.
func (a *App) gcRemove(ctx context.Context, r *gcRow) error {
	// --force: ignored build output is not "clean"; the plan already ruled out real changes.
	cmd := exec.CommandContext(ctx, "git", "worktree", "remove", "--force", r.Worktree) // #nosec G204 -- fixed binary, path from the job's record
	cmd.Dir = r.Repo
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git worktree remove: %s", firstLine(string(out)))
	}
	if r.Branch == "" || r.Branch == "HEAD" || r.Branch == git(ctx, r.Repo, "rev-parse", "--abbrev-ref", "HEAD") {
		return nil
	}
	if def := strings.TrimPrefix(git(ctx, r.Repo, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"), "origin/"); r.Branch == def {
		return nil
	}
	cmd = exec.CommandContext(ctx, "git", "branch", "-D", r.Branch) // #nosec G204 -- fixed binary, branch from the worktree
	cmd.Dir = r.Repo
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("worktree removed, but git branch -D: %s", firstLine(string(out)))
	}
	return nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// prState asks GitHub for the pull request at url, as the account of token ("" is
// gh's active one).
func (a *App) prState(ctx context.Context, token, url string) (string, error) {
	if a.PRState != nil {
		return a.PRState(ctx, token, url)
	}
	out, err := a.ghRunner()(ctx, token, nil, "pr", "view", url, "--json", "state", "--jq", ".state")
	if err != nil {
		return "", fmt.Errorf("gh pr view: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// gcIdentities finds the gh token of the identity a repo belongs to, once per repo.
type gcIdentities struct {
	app    *App
	cfg    *projects.Config
	loaded bool
	err    error
	tokens map[string]string
}

// token is the gh token of the identity projects.yaml gives the repo at root.
// A repo it does not list reads as gh's active account (""); an identity with
// no token is a problem that keeps the worktree.
func (g *gcIdentities) token(ctx context.Context, root string) (token, problem string) {
	if !g.loaded {
		g.loaded = true
		g.cfg, g.err = g.app.projectsConfig()
	}
	if g.err != nil {
		return "", fmt.Sprintf("cannot read projects.yaml to choose the gh account: %v", g.err)
	}
	s := ki.Resolve(g.cfg, git(ctx, root, "remote", "get-url", "origin"), nil)
	if s.Identity == nil {
		return "", ""
	}
	user := s.Identity.GitHubUser
	if t, ok := g.tokens[user]; ok {
		token = t
	} else {
		tokenFor := g.app.GitHubToken
		if tokenFor == nil {
			tokenFor = ghToken
		}
		token = tokenFor(ctx, user)
		g.tokens[user] = token
	}
	if token == "" {
		return "", fmt.Sprintf("no gh token for identity %q (%s); run `gh auth login` for that account", s.Identity.Name, user)
	}
	return token, ""
}

// projectsConfig loads projects.yaml from the configuration directory.
func (a *App) projectsConfig() (*projects.Config, error) {
	h, err := a.harness()
	if err != nil {
		return nil, err
	}
	dir, _, err := a.configDir(h)
	if err != nil {
		return nil, err
	}
	cfg, err := projects.Load(filepath.Join(dir, ki.ProjectsFile))
	if err != nil {
		return nil, fmt.Errorf("loading %s: %w", filepath.Join(dir, ki.ProjectsFile), err)
	}
	return cfg, nil
}

// dirSize is the bytes of the regular files under dir; unreadable ones count as 0.
func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil //nolint:nilerr // an unreadable entry counts as 0 bytes, the walk goes on
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			n += info.Size()
		}
		return nil
	})
	return n
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGT"[exp])
}

func (a *App) printGC(rows []gcRow, asJSON, dry bool) error {
	if asJSON {
		if rows == nil {
			rows = []gcRow{}
		}
		if err := json.NewEncoder(a.Stdout).Encode(rows); err != nil {
			return fmt.Errorf("printing gc: %w", err)
		}
		return nil
	}
	if len(rows) == 0 {
		fmt.Fprintln(a.Stdout, "no job worktrees to clean up")
		return nil
	}
	w := tabwriter.NewWriter(a.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "JOB\tREPO\tBRANCH\tSIZE\tACTION\tREASON")
	var freed int64
	for _, r := range rows {
		action := r.Action
		if dry && action == "remove" {
			action = "would remove"
		}
		if r.Action == "removed" || r.Action == "remove" {
			freed += r.SizeBytes
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Job, repoLabel(r.Repo), orDefault(r.Branch, "-"), humanSize(r.SizeBytes), action, r.Reason)
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("printing gc: %w", err)
	}
	verb := "freed"
	if dry {
		verb = "would free"
	}
	fmt.Fprintf(a.Stdout, "%s %s\n", verb, humanSize(freed))
	return nil
}

// freeBytes is the disk space left for an unprivileged user at path.
func (a *App) freeBytes(path string) (uint64, error) {
	if a.FreeBytes != nil {
		return a.FreeBytes(path)
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", path, err)
	}
	return st.Bavail * uint64(st.Bsize), nil // #nosec G115 -- block counts and sizes are positive
}

// checkDisk refuses a job when the disk under the repo has less free than the
// machine's minimum, instead of letting the worker die mid-run.
func (a *App) checkDisk(root string, m *ki.Machine) error {
	free, err := a.freeBytes(root)
	if err != nil {
		return nil //nolint:nilerr // an unreadable disk is not a reason to refuse
	}
	min := uint64(m.MinFreeGB()) << 30 // #nosec G115 -- validated non-negative
	if free < min {
		return fail("only %s free where %s lives, under the %d GB minimum (delegate.min_free_gb): free space with ki delegate gc, then retry", humanSize(int64(free)), root, m.MinFreeGB()) // #nosec G115 -- a disk size fits int64
	}
	return nil
}
