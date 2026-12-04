package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kislow/kio/pkg/approval"
)

const policyProjects = `identities:
  work: {github_user: alice-work, email: alice@work.example, credential: work, vault: false, ingest: true}
projects:
  - name: app
    repo: https://github.com/work/app
    identity: work
    brains: [app]
    approve:
      mode: %s
      daily_cap: %d
      reviewers:
        - name: review-bot
          logins: ["review-bot[bot]"]
          marker: "<!-- review -->"
          clear: '(?i)no blocking issues'
          needs_person: '(?i)needs a person: (.+)'
          commit: 'reviewed ([0-9a-f]{7,40})'
      hard_stops:
        paths: ["**/iam/**"]
`

// policyGH adds what the policy reads on top of the fake pull request: files,
// comments and reviews, and a head that can move between reads.
type policyGH struct {
	*pullGH
	files    string
	comments string
	reviewsG string
	// moveAt is the read of the pull request from which the head is another commit, 0 for never.
	moveAt int
	pulls  int
}

func botBody(body string) string {
	b, _ := json.Marshal(body)
	return string(b)
}

func newPolicyGH() *policyGH {
	f := newPullGH()
	return &policyGH{
		pullGH: f, files: "main.go\n", reviewsG: "[[]]",
		comments: `[[{"user":{"login":"review-bot[bot]"},"body":` + botBody("<!-- review -->\nNo blocking issues. reviewed "+headSHA[:12]) + `,"created_at":"2026-01-01T00:00:00Z"}]]`,
	}
}

func (f *policyGH) run(ctx context.Context, token string, stdin []byte, args ...string) ([]byte, error) {
	path := args[len(args)-1]
	if args[len(args)-2] == "--jq" {
		path = args[len(args)-3]
	}
	switch {
	case strings.Contains(path, "pulls/5/files"):
		return []byte(f.files), nil
	case strings.Contains(path, "issues/5/comments"):
		return []byte(f.comments), nil
	case strings.Contains(path, "pulls/5/reviews") && len(stdin) == 0:
		return []byte(f.reviewsG), nil
	case strings.HasSuffix(path, "/pulls/5") && len(args) == 2:
		f.pulls++
		if f.moveAt > 0 && f.pulls >= f.moveAt {
			f.sha = "fedcba9876543210fedcba9876543210fedcba98"
		}
	}
	return f.pullGH.run(ctx, token, stdin, args...)
}

func policyEnv(t *testing.T, f *policyGH, mode string, cap int) *env {
	t.Helper()
	e := newEnv(t, "")
	write(t, filepath.Join(e.harness, "deploy", "config", "projects.yaml"), fmt.Sprintf(policyProjects, mode, cap))
	e.app.GH = f.run
	e.app.GitHubToken = func(_ context.Context, user string) string { return "token-of-" + user }
	e.app.pollDelay = time.Nanosecond
	return e
}

func logLines(t *testing.T, e *env) []approval.Entry {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(e.app.jobsDir(), approval.LogFile))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []approval.Entry
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var en approval.Entry
		if err := json.Unmarshal([]byte(l), &en); err != nil {
			t.Fatalf("log line %q: %v", l, err)
		}
		out = append(out, en)
	}
	return out
}

func TestApprovePolicyModes(t *testing.T) {
	tests := []struct {
		name       string
		mode       string
		args       []string
		setup      func(*policyGH)
		vars       map[string]string
		wantErr    string
		wantAction string
		wantReview bool
		wantDone   string
		wantStatus string
	}{
		{name: "trusted approves a clear reviewer", mode: "trusted", wantAction: "approved", wantReview: true, wantDone: "approved"},
		{name: "assisted approves on the person's run", mode: "assisted", wantAction: "approved", wantReview: true, wantDone: "approved"},
		{name: "manual reports only", mode: "manual", wantAction: "none", wantDone: "none"},
		{name: "mode flag overrides the policy", mode: "manual", args: []string{"--mode", "trusted"}, wantAction: "approved", wantReview: true, wantDone: "approved"},
		{name: "mode flag can lower it", mode: "trusted", args: []string{"--mode", "manual"}, wantAction: "none", wantDone: "none"},
		{
			name: "a stale reviewer sha stops", mode: "trusted", wantErr: "no_clear_reviewer", wantDone: "refused",
			setup: func(f *policyGH) { f.comments = strings.ReplaceAll(f.comments, headSHA[:12], "deadbeef1234") },
		},
		{
			name: "a reviewer needing a person stops", mode: "trusted", wantErr: "needs_person: review-bot: schema change", wantDone: "refused",
			setup: func(f *policyGH) {
				f.comments = `[[{"user":{"login":"review-bot[bot]"},"body":` + botBody("<!-- review -->\nNeeds a person: schema change\nreviewed "+headSHA) + `,"created_at":"2026-01-01T00:00:00Z"}]]`
			},
		},
		{name: "a hard-stop path stops", mode: "trusted", wantErr: "hard_stop_path", wantDone: "refused", setup: func(f *policyGH) { f.files = "infra/iam/role.tf\n" }},
		{name: "changes requested stops", mode: "trusted", wantErr: "changes_requested", wantDone: "refused", setup: func(f *policyGH) {
			f.reviewsG = `[[{"user":{"login":"carol"},"state":"CHANGES_REQUESTED","submitted_at":"2026-01-01T00:00:00Z"}]]`
		}},
		{name: "a conflict stops", mode: "trusted", wantErr: "conflict", wantDone: "refused", setup: func(f *policyGH) { f.mergeStates = []string{"dirty"} }},
		{name: "the kill switch stops", mode: "trusted", wantErr: "kill_switch", wantDone: "refused", vars: map[string]string{approval.KillEnv: "1"}},
		{name: "the head moving before the post stops", mode: "trusted", wantErr: "head moved before approving", wantDone: "refused", setup: func(f *policyGH) { f.moveAt = 3 }},
		{name: "red checks are still refused first", mode: "trusted", wantErr: "checks are failing", setup: func(f *policyGH) { f.runs[0]["conclusion"] = "failure" }},
		{name: "a draft is still refused first", mode: "trusted", wantErr: "is a draft", setup: func(f *policyGH) { f.draft = true }},
		{name: "an own pull request is still refused", mode: "trusted", wantErr: "own PR; approval needs another account", setup: func(f *policyGH) { f.author = "alice-work" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newPolicyGH()
			if tt.setup != nil {
				tt.setup(f)
			}
			e := policyEnv(t, f, tt.mode, 10)
			for k, v := range tt.vars {
				e.vars[k] = v
			}
			res, err := runApprove(t, e, tt.args...)
			if tt.wantErr != "" {
				if !isUserError(err) || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("want refusal %q, got %v", tt.wantErr, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if res.Action != orDefault(tt.wantAction, "none") {
				t.Errorf("action %q, want %q", res.Action, tt.wantAction)
			}
			if (len(f.reviews) == 1) != tt.wantReview || len(f.reviews) > 1 {
				t.Fatalf("reviews posted: %v", f.reviews)
			}
			if tt.wantReview && (f.reviews[0]["commit_id"] != headSHA || f.reviews[0]["event"] != "APPROVE") {
				t.Errorf("review: %v", f.reviews[0])
			}
			lines := logLines(t, e)
			switch {
			case tt.wantDone == "":
				if len(lines) != 0 {
					t.Fatalf("a refusal before the policy must not be logged: %+v", lines)
				}
			case len(lines) != 1 || lines[0].Done != tt.wantDone || lines[0].SHA != headSHA || lines[0].PR != "work/app#5":
				t.Fatalf("log: %+v", lines)
			}
		})
	}
}

func TestApprovePolicyDecisionInResult(t *testing.T) {
	f := newPolicyGH()
	e := policyEnv(t, f, "trusted", 10)
	res, err := runApprove(t, e)
	if err != nil {
		t.Fatal(err)
	}
	d := res.Decision
	if d == nil || d.Action != approval.ActionApprove || d.Mode != approval.Trusted || len(d.Sources) != 1 || d.Sources[0].State != approval.SourceClear {
		t.Fatalf("decision: %+v", d)
	}
}

func TestApprovePolicyDryRunPrintsTheDecision(t *testing.T) {
	f := newPolicyGH()
	e := policyEnv(t, f, "trusted", 10)
	e.out.Reset()
	if err := e.app.Run(t.Context(), []string{"approve", "work/app#5", "--dry-run"}); err != nil {
		t.Fatal(err)
	}
	var d approval.Decision
	if err := json.Unmarshal(e.out.Bytes(), &d); err != nil {
		t.Fatalf("not a decision: %v\n%s", err, e.out.String())
	}
	if d.Action != approval.ActionApprove || d.SHA != headSHA || d.PR != "work/app#5" {
		t.Fatalf("decision: %+v", d)
	}
	if f.writes() != 0 || len(logLines(t, e)) != 0 {
		t.Fatalf("a dry run wrote: %d writes, log %+v", f.writes(), logLines(t, e))
	}
}

func TestApprovePolicyDryRunShowsStops(t *testing.T) {
	f := newPolicyGH()
	f.files = "infra/iam/role.tf\n"
	e := policyEnv(t, f, "trusted", 10)
	e.out.Reset()
	if err := e.app.Run(t.Context(), []string{"approve", "work/app#5", "--dry-run"}); err != nil {
		t.Fatal(err)
	}
	var d approval.Decision
	if err := json.Unmarshal(e.out.Bytes(), &d); err != nil || d.Action != approval.ActionStop || len(d.Stops) != 1 || d.Stops[0].Code != approval.StopHardPath {
		t.Fatalf("decision: %+v, %v", d, err)
	}
}

func TestApprovePolicyDailyCap(t *testing.T) {
	f := newPolicyGH()
	e := policyEnv(t, f, "trusted", 2)
	log := filepath.Join(e.app.jobsDir(), approval.LogFile)
	for i := 0; i < 2; i++ {
		if err := approval.Append(log, approval.Entry{Time: time.Now(), Done: approval.DoneApproved}); err != nil {
			t.Fatal(err)
		}
	}
	_, err := runApprove(t, e)
	if !isUserError(err) || !strings.Contains(err.Error(), approval.StopCap) || f.writes() != 0 {
		t.Fatalf("want the cap to stop it, got %v (writes %d)", err, f.writes())
	}
}

func TestApprovePolicyCountsItsOwnApprovals(t *testing.T) {
	f := newPolicyGH()
	e := policyEnv(t, f, "trusted", 1)
	if _, err := runApprove(t, e); err != nil {
		t.Fatal(err)
	}
	_, err := runApprove(t, e)
	if !isUserError(err) || !strings.Contains(err.Error(), approval.StopCap) || len(f.reviews) != 1 {
		t.Fatalf("the second approval must hit the cap of 1, got %v (reviews %d)", err, len(f.reviews))
	}
}

func TestApprovePolicyKillFile(t *testing.T) {
	f := newPolicyGH()
	e := policyEnv(t, f, "trusted", 10)
	write(t, filepath.Join(e.app.jobsDir(), approval.KillFile), "")
	_, err := runApprove(t, e)
	if !isUserError(err) || !strings.Contains(err.Error(), approval.StopKillSwitch) || f.writes() != 0 {
		t.Fatalf("want the kill file to stop it, got %v", err)
	}
}

func TestKillSwitchStopsThePlainFlowToo(t *testing.T) {
	f := newPullGH()
	e := approveEnv(t, f)
	e.vars[approval.KillEnv] = "1"
	_, err := runApprove(t, e)
	if !isUserError(err) || !strings.Contains(err.Error(), "approvals are stopped") || f.writes() != 0 {
		t.Fatalf("want the kill switch to stop it, got %v", err)
	}
}

func TestApproveModeFlag(t *testing.T) {
	f := newPolicyGH()
	e := approveEnv(t, f.pullGH)
	e.app.GH = f.run
	if _, err := runApprove(t, e, "--mode", "auto"); !isUserError(err) || !strings.Contains(err.Error(), "use manual, assisted or trusted") {
		t.Fatalf("bad mode: %v", err)
	}
	// With no approve block, --mode sets the policy for the run: no source has cleared the head.
	if _, err := runApprove(t, e, "--mode", "trusted"); !isUserError(err) || !strings.Contains(err.Error(), approval.StopNoClear) || f.writes() != 0 {
		t.Fatalf("trusted without a source must stop: %v", err)
	}
}

func TestApproveWithoutPolicyIsUnchanged(t *testing.T) {
	f := newPullGH()
	e := approveEnv(t, f)
	res, err := runApprove(t, e)
	if err != nil || res.Action != "approved" || res.Decision != nil || len(logLines(t, e)) != 0 {
		t.Fatalf("plain approve: %+v, %v", res, err)
	}
}
