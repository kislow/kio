package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kislow/kio/internal/ki"
)

type gcEnv struct {
	*env
	n int
}

func newGCEnv(t *testing.T) *gcEnv {
	t.Helper()
	origin := filepath.Join(t.TempDir(), "origin.git")
	e := newEnv(t, origin)
	gitIn(t, filepath.Dir(origin), "init", "-q", "--bare", origin)
	gitIn(t, e.repo, "config", "user.name", "Alice")
	gitIn(t, e.repo, "commit", "-q", "--allow-empty", "-m", "init")
	gitIn(t, e.repo, "push", "-q", "origin", "HEAD:refs/heads/main")
	return &gcEnv{env: e}
}

func (g *gcEnv) jobsDir() string { return filepath.Join(g.vars["KI_CONFIG_DIR"], "jobs") }

// job makes a worktree on its own pushed branch and records a job that ended with status.
func (g *gcEnv) job(t *testing.T, status, detail string) (ki.Result, string) {
	t.Helper()
	g.n++
	id := fmt.Sprintf("j-20261129-0900%02d-aaaa", g.n)
	branch := fmt.Sprintf("chore/%d-x", g.n)
	wt := filepath.Join(filepath.Dir(g.repo), filepath.Base(g.repo)+"-worktrees", id)
	gitIn(t, g.repo, "worktree", "add", "-q", "-b", branch, wt, "HEAD")
	gitIn(t, wt, "push", "-q", "-u", "origin", branch)
	r := ki.Result{ID: id, Provider: "claude", Repo: g.repo, Branch: branch, Worktree: wt, Status: status, Detail: detail, Started: time.Now().Add(-48 * time.Hour)}
	if err := ki.AppendLedger(filepath.Join(g.jobsDir(), ki.LedgerFile), r); err != nil {
		t.Fatal(err)
	}
	return r, wt
}

func (g *gcEnv) gc(t *testing.T, args ...string) []gcRow {
	t.Helper()
	g.out.Reset()
	if err := g.app.Run(context.Background(), append([]string{"delegate", "gc", "--json"}, args...)); err != nil {
		t.Fatal(err)
	}
	var rows []gcRow
	if err := json.Unmarshal(g.out.Bytes(), &rows); err != nil {
		t.Fatalf("not rows: %v\n%s", err, g.out.String())
	}
	return rows
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func rowOf(t *testing.T, rows []gcRow, id string) gcRow {
	t.Helper()
	for _, r := range rows {
		if r.Job == id {
			return r
		}
	}
	t.Fatalf("no row for %s in %+v", id, rows)
	return gcRow{}
}

func TestGCRemovesAPushedWorktreeAndItsBranch(t *testing.T) {
	g := newGCEnv(t)
	r, wt := g.job(t, ki.JobDone, "done")
	write(t, filepath.Join(wt, "build", "out.bin"), strings.Repeat("x", 4096))
	write(t, filepath.Join(wt, ".gitignore"), "build/\n")
	gitIn(t, wt, "add", ".gitignore")
	gitIn(t, wt, "commit", "-q", "-m", "ignore build")
	gitIn(t, wt, "push", "-q")

	dry := g.gc(t, "--dry-run")
	if row := rowOf(t, dry, r.ID); row.Action != "remove" || row.SizeBytes < 4096 || !exists(wt) {
		t.Fatalf("dry run %+v, worktree exists %v", row, exists(wt))
	}
	rows := g.gc(t)
	if row := rowOf(t, rows, r.ID); row.Action != "removed" {
		t.Fatalf("%+v", row)
	}
	if exists(wt) {
		t.Fatal("worktree still there")
	}
	if got := gitShow(t, g.repo, "branch", "--list", r.Branch); got != "" {
		t.Fatalf("local branch kept: %q", got)
	}
}

func TestGCKeepsWhatIsNotSafe(t *testing.T) {
	tests := []struct {
		name   string
		status string
		detail string
		setup  func(t *testing.T, g *gcEnv, r ki.Result, wt string)
		state  string
		want   string
	}{
		{name: "unpushed commit", status: ki.JobDone, want: "1 commits not pushed", setup: func(t *testing.T, _ *gcEnv, _ ki.Result, wt string) {
			gitIn(t, wt, "commit", "-q", "--allow-empty", "-m", "more")
		}},
		{name: "dirty tracked file", status: ki.JobFailed, want: "1 uncommitted files (a.txt)", setup: func(t *testing.T, _ *gcEnv, _ ki.Result, wt string) {
			write(t, filepath.Join(wt, "a.txt"), "1")
			gitIn(t, wt, "add", "a.txt")
			gitIn(t, wt, "commit", "-q", "-m", "a")
			gitIn(t, wt, "push", "-q")
			write(t, filepath.Join(wt, "a.txt"), "2")
		}},
		{name: "new source file", status: ki.JobStalled, want: "1 uncommitted files (new.go)", setup: func(t *testing.T, _ *gcEnv, _ ki.Result, wt string) {
			write(t, filepath.Join(wt, "new.go"), "package x")
		}},
		{name: "branch never pushed", status: ki.JobQuota, want: "branch is not on origin", setup: func(t *testing.T, _ *gcEnv, r ki.Result, wt string) {
			gitIn(t, wt, "push", "-q", "origin", "--delete", r.Branch)
			gitIn(t, wt, "update-ref", "-d", "refs/remotes/origin/"+r.Branch)
		}},
		{name: "open pull request", status: ki.JobPR, detail: "https://github.com/o/r/pull/1", state: "OPEN", want: "pull request is open"},
		{name: "unreadable pull request", status: ki.JobPR, detail: "https://github.com/o/r/pull/1", state: "ERR", want: "cannot read the pull request"},
		{name: "blocked", status: ki.JobBlocked, want: "job is BLOCKED"},
		{name: "closed pull request with the branch gone", status: ki.JobPR, detail: "https://github.com/o/r/pull/1", state: "CLOSED", want: "branch is not on origin", setup: func(t *testing.T, _ *gcEnv, r ki.Result, wt string) {
			gitIn(t, wt, "push", "-q", "origin", "--delete", r.Branch)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newGCEnv(t)
			r, wt := g.job(t, tc.status, tc.detail)
			if tc.setup != nil {
				tc.setup(t, g, r, wt)
			}
			g.app.PRState = func(context.Context, string, string) (string, error) {
				if tc.state == "ERR" {
					return "", errors.New("offline")
				}
				return tc.state, nil
			}
			for _, args := range [][]string{{"--dry-run"}, {}} {
				row := rowOf(t, g.gc(t, args...), r.ID)
				if row.Action != "skip" || !strings.Contains(row.Reason, tc.want) {
					t.Fatalf("%v: %+v, want a skip for %q", args, row, tc.want)
				}
				if !exists(wt) {
					t.Fatalf("%v: worktree removed", args)
				}
			}
			if gitShow(t, g.repo, "branch", "--list", r.Branch) == "" {
				t.Fatal("branch deleted")
			}
		})
	}
}

func TestGCFetchesBeforeJudgingWhatIsPushed(t *testing.T) {
	g := newGCEnv(t)
	r, wt := g.job(t, ki.JobPR, "https://github.com/o/r/pull/3")
	// The remote loses the branch without this clone hearing of it: the tracking ref is stale.
	origin := gitShow(t, g.repo, "remote", "get-url", "origin")
	gitIn(t, origin, "branch", "-D", r.Branch)
	if gitShow(t, wt, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+r.Branch) == "" {
		t.Fatal("tracking ref not stale")
	}
	g.app.PRState = func(context.Context, string, string) (string, error) { return "CLOSED", nil }
	for _, args := range [][]string{{"--dry-run"}, {}} {
		row := rowOf(t, g.gc(t, args...), r.ID)
		if row.Action != "skip" || !strings.Contains(row.Reason, "branch is not on origin") || !exists(wt) {
			t.Fatalf("%v: %+v", args, row)
		}
	}
}

func TestGCKeepsEveryWorktreeOfARepoItCannotFetch(t *testing.T) {
	g := newGCEnv(t)
	a, wa := g.job(t, ki.JobDone, "done")
	b, wb := g.job(t, ki.JobDone, "done")
	gitIn(t, g.repo, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing.git"))
	rows := g.gc(t)
	for _, id := range []string{a.ID, b.ID} {
		if row := rowOf(t, rows, id); row.Action != "skip" || !strings.Contains(row.Reason, "cannot fetch origin") {
			t.Fatalf("%+v", row)
		}
	}
	if !exists(wa) || !exists(wb) {
		t.Fatal("worktree removed")
	}
}

func TestGCIgnoresGeneratedChurn(t *testing.T) {
	g := newGCEnv(t)
	r, wt := g.job(t, ki.JobDone, "done")
	reg := filepath.Join(wt, "ios", "Runner", "GeneratedPluginRegistrant.m")
	write(t, reg, "a")
	gitIn(t, wt, "add", ".")
	gitIn(t, wt, "commit", "-q", "-m", "registrant")
	gitIn(t, wt, "push", "-q")
	write(t, reg, "b")
	write(t, filepath.Join(wt, "macos", "Flutter", "ephemeral", "x"), "c")
	if row := rowOf(t, g.gc(t), r.ID); row.Action != "removed" {
		t.Fatalf("%+v", row)
	}
}

func TestGCRemovesAMergedPullRequestWhoseBranchIsGone(t *testing.T) {
	g := newGCEnv(t)
	r, wt := g.job(t, ki.JobPR, "https://github.com/o/r/pull/9")
	gitIn(t, wt, "commit", "-q", "--allow-empty", "-m", "squashed away")
	gitIn(t, wt, "push", "-q")
	gitIn(t, wt, "push", "-q", "origin", "--delete", r.Branch)
	gitIn(t, wt, "update-ref", "-d", "refs/remotes/origin/"+r.Branch)
	var asked string
	g.app.PRState = func(_ context.Context, _, url string) (string, error) { asked = url; return "MERGED", nil }
	if row := rowOf(t, g.gc(t), r.ID); row.Action != "removed" || asked != r.Detail {
		t.Fatalf("%+v asked %q", row, asked)
	}
}

func TestGCNeverTouchesAWorktreeARunningJobUses(t *testing.T) {
	g := newGCEnv(t)
	r, wt := g.job(t, ki.JobDone, "done")
	// A --here job runs inside the finished job's worktree.
	run := ki.Result{ID: "j-20261129-095959-bbbb", Provider: "claude", Repo: g.repo, Worktree: wt, Status: ki.JobRunning, Started: time.Now(), Pid: os.Getpid(), KiPid: os.Getpid()}
	if err := ki.WritePrivate(filepath.Join(g.jobsDir(), run.ID, "result.json"), run); err != nil {
		t.Fatal(err)
	}
	row := rowOf(t, g.gc(t), r.ID)
	if row.Action != "skip" || !strings.Contains(row.Reason, "running job "+run.ID) || !exists(wt) {
		t.Fatalf("%+v", row)
	}
}

func TestGCTakesALostJobAndLeavesTheCheckoutAlone(t *testing.T) {
	g := newGCEnv(t)
	r, wt := g.job(t, ki.JobDone, "x")
	if err := os.Remove(filepath.Join(g.jobsDir(), ki.LedgerFile)); err != nil {
		t.Fatal(err)
	}
	dead := exec.CommandContext(t.Context(), "true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	lost := ki.Result{ID: r.ID, Provider: "claude", Repo: g.repo, Branch: r.Branch, Worktree: wt, Status: ki.JobRunning, Started: time.Now(), Pid: dead.Process.Pid}
	if err := ki.WritePrivate(filepath.Join(g.jobsDir(), r.ID, "result.json"), lost); err != nil {
		t.Fatal(err)
	}
	here := ki.Result{ID: "j-20261129-095958-cccc", Provider: "claude", Repo: g.repo, Worktree: g.repo, Status: ki.JobDone, Started: time.Now()}
	if err := ki.AppendLedger(filepath.Join(g.jobsDir(), ki.LedgerFile), here); err != nil {
		t.Fatal(err)
	}
	rows := g.gc(t)
	if len(rows) != 1 || rows[0].Job != r.ID || rows[0].Action != "removed" || !exists(g.repo) {
		t.Fatalf("%+v", rows)
	}
}

func TestGCFiltersByRepoAndRejectsBadFlags(t *testing.T) {
	g := newGCEnv(t)
	r, wt := g.job(t, ki.JobDone, "done")
	if rows := g.gc(t, "--repo", "other", "--dry-run"); len(rows) != 0 {
		t.Fatalf("%+v", rows)
	}
	if rows := g.gc(t, "--repo", filepath.Base(g.repo), "--dry-run"); len(rows) != 1 || rows[0].Job != r.ID || !exists(wt) {
		t.Fatalf("%+v", rows)
	}
	if err := g.app.Run(context.Background(), []string{"delegate", "gc", "--bogus"}); !isUserError(err) {
		t.Fatalf("got %v", err)
	}
	g.out.Reset()
	if err := g.app.Run(context.Background(), []string{"delegate", "gc", "--dry-run"}); err != nil || !strings.Contains(g.out.String(), "would remove") || !strings.Contains(g.out.String(), "would free") {
		t.Fatalf("%v\n%s", err, g.out.String())
	}
}

func TestDelegateRefusesWhenTheDiskIsFull(t *testing.T) {
	d := newDelegateEnv(t)
	d.app.FreeBytes = func(string) (uint64, error) { return 1 << 30, nil }
	err := d.delegate("--task", "x", "--force", "--json")
	if !isUserError(err) || !strings.Contains(err.Error(), "under the 2 GB minimum") {
		t.Fatalf("got %v", err)
	}
	write(t, filepath.Join(d.vars["KI_CONFIG_DIR"], "machine.yaml"), "identities: [work]\ndelegate:\n  min_free_gb: 1\n")
	d.app.FreeBytes = func(string) (uint64, error) { return 1<<30 - 1, nil }
	if err := d.delegate("--task", "x", "--force", "--json"); !isUserError(err) || !strings.Contains(err.Error(), "under the 1 GB minimum") {
		t.Fatalf("got %v", err)
	}
	if exists(d.cwdFile) {
		t.Fatal("the worker ran")
	}
}

func TestGCKeepsAResumableJobUntilItIsOlder(t *testing.T) {
	for _, status := range []string{ki.JobQuota, ki.JobStalled} {
		t.Run(status, func(t *testing.T) {
			g := newGCEnv(t)
			r, wt := g.job(t, status, "")
			now := time.Now()
			g.app.Now = func() time.Time { return now }
			r.Started = now.Add(-time.Hour)
			if err := ki.AppendLedger(filepath.Join(g.jobsDir(), ki.LedgerFile), r); err != nil {
				t.Fatal(err)
			}
			row := rowOf(t, g.gc(t, "--dry-run"), r.ID)
			if row.Action != "skip" || !strings.Contains(row.Reason, "can still be resumed") || !strings.Contains(row.Reason, status) {
				t.Fatalf("%+v", row)
			}
			if row := rowOf(t, g.gc(t, "--dry-run", "--older-than", "30m"), r.ID); row.Action != "remove" {
				t.Fatalf("older than the cut-off: %+v", row)
			}
			if row := rowOf(t, g.gc(t, "--older-than", "0"), r.ID); row.Action != "removed" || exists(wt) {
				t.Fatalf("%+v", row)
			}
		})
	}
}

func TestGCOlderThanLeavesOtherStatesAlone(t *testing.T) {
	g := newGCEnv(t)
	r, _ := g.job(t, ki.JobDone, "done")
	r.Started = time.Now()
	if err := ki.AppendLedger(filepath.Join(g.jobsDir(), ki.LedgerFile), r); err != nil {
		t.Fatal(err)
	}
	if row := rowOf(t, g.gc(t, "--dry-run", "--older-than", "72h"), r.ID); row.Action != "remove" {
		t.Fatalf("%+v", row)
	}
	if err := g.app.Run(context.Background(), []string{"delegate", "gc", "--older-than", "soon"}); !isUserError(err) {
		t.Fatalf("got %v", err)
	}
}

func TestGCReadsAPullRequestAsTheIdentityOfItsRepo(t *testing.T) {
	g := newGCEnv(t)
	r, wt := g.job(t, ki.JobPR, "https://github.com/work/app/pull/3")
	gitIn(t, g.repo, "remote", "set-url", "origin", "https://github.com/work/app")
	var tokenSeen string
	g.app.GitHubToken = func(_ context.Context, user string) string { return "token-of-" + user }
	g.app.PRState = func(_ context.Context, token, _ string) (string, error) { tokenSeen = token; return "OPEN", nil }
	ids := &gcIdentities{app: g.app, tokens: map[string]string{}}
	got := g.app.gcReason(context.Background(), r, wt, nil, ids, time.Now(), 0)
	if got != "pull request is open" || tokenSeen != "token-of-alice-work" {
		t.Fatalf("reason %q, token %q", got, tokenSeen)
	}

	g.app.GitHubToken = func(context.Context, string) string { return "" }
	ids = &gcIdentities{app: g.app, tokens: map[string]string{}}
	tokenSeen = ""
	got = g.app.gcReason(context.Background(), r, wt, nil, ids, time.Now(), 0)
	if !strings.Contains(got, `no gh token for identity "work"`) || tokenSeen != "" {
		t.Fatalf("reason %q, token %q", got, tokenSeen)
	}
}

func TestGCReadsAnUnmappedRepoAsGHsActiveAccount(t *testing.T) {
	g := newGCEnv(t)
	r, _ := g.job(t, ki.JobPR, "https://github.com/o/r/pull/1")
	g.app.GitHubToken = func(context.Context, string) string { t.Fatal("no identity, no token"); return "" }
	tokenSeen := "unset"
	g.app.PRState = func(_ context.Context, token, _ string) (string, error) { tokenSeen = token; return "OPEN", nil }
	if row := rowOf(t, g.gc(t, "--dry-run"), r.ID); row.Reason != "pull request is open" || tokenSeen != "" {
		t.Fatalf("%+v token %q", row, tokenSeen)
	}
}
