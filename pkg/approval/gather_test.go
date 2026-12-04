package approval

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeGH answers the gh calls Gather makes for acme/app#7.
func fakeGH(t *testing.T, mutate func(path string) (string, bool)) Runner {
	t.Helper()
	return func(_ context.Context, args ...string) ([]byte, error) {
		path := args[len(args)-1]
		if args[len(args)-2] == "--jq" {
			path = args[len(args)-3]
		}
		if mutate != nil {
			if out, ok := mutate(path); ok {
				return []byte(out), nil
			}
		}
		switch {
		case strings.HasSuffix(path, "pulls/7"):
			return []byte(`{"draft":false,"mergeable_state":"clean","user":{"login":"bob"},"head":{"sha":"` + head + `"}}`), nil
		case strings.Contains(path, "/check-runs"):
			return []byte(`{"total_count":1,"check_runs":[{"name":"build","status":"completed","conclusion":"success"}]}`), nil
		case strings.Contains(path, "/status"):
			return []byte(`{"total_count":0,"statuses":[]}`), nil
		case strings.Contains(path, "pulls/7/files"):
			return []byte("main.go\ndocs/a.md\n"), nil
		case strings.Contains(path, "issues/7/comments"):
			return []byte(`[[{"user":{"login":"review-bot[bot]"},"body":"<!-- review -->\nNo blocking issues. reviewed ` + head + `","created_at":"2026-01-02T10:00:00Z"}]]`), nil
		case strings.Contains(path, "pulls/7/reviews"):
			return []byte(`[[{"user":{"login":"carol"},"body":"","state":"APPROVED","submitted_at":"2026-01-02T09:00:00Z"}]]`), nil
		}
		t.Errorf("unexpected gh call %v", args)
		return nil, errors.New("unexpected")
	}
}

func TestGather(t *testing.T) {
	f, err := Gather(t.Context(), fakeGH(t, nil), Request{Ref: Ref{"acme", "app", 7}, Login: "me"}, botPolicy(Trusted))
	if err != nil {
		t.Fatal(err)
	}
	if f.PR != "acme/app#7" || f.HeadSHA != head || !f.ChecksGreen || f.Draft || f.Own || f.Conflict || f.ChangesRequested {
		t.Fatalf("facts: %+v", f)
	}
	if !slices.Equal(f.Files, []string{"main.go", "docs/a.md"}) {
		t.Fatalf("files: %v", f.Files)
	}
	// Comments come oldest first: the review at 09:00, then the bot at 10:00.
	if len(f.Comments) != 2 || f.Comments[1].Login != "review-bot[bot]" {
		t.Fatalf("comments: %+v", f.Comments)
	}
	if d := Evaluate(f, botPolicy(Trusted)); d.Action != ActionApprove {
		t.Fatalf("decision: %+v", d)
	}
}

func TestGatherFlags(t *testing.T) {
	tests := []struct {
		name   string
		answer func(string) (string, bool)
		login  string
		check  func(Facts) bool
	}{
		{
			name: "own pull request", login: "BOB",
			check: func(f Facts) bool { return f.Own },
		},
		{
			name: "draft and conflict", login: "me",
			answer: func(p string) (string, bool) {
				if strings.HasSuffix(p, "pulls/7") {
					return `{"draft":true,"mergeable_state":"dirty","user":{"login":"bob"},"head":{"sha":"` + head + `"}}`, true
				}
				return "", false
			},
			check: func(f Facts) bool { return f.Draft && f.Conflict },
		},
		{
			name: "a failing check", login: "me",
			answer: func(p string) (string, bool) {
				if strings.Contains(p, "/check-runs") {
					return `{"total_count":1,"check_runs":[{"name":"build","status":"completed","conclusion":"failure"}]}`, true
				}
				return "", false
			},
			check: func(f Facts) bool { return !f.ChecksGreen && strings.Contains(f.ChecksDetail, "build") },
		},
		{
			name: "a pending status", login: "me",
			answer: func(p string) (string, bool) {
				if strings.Contains(p, "/status") {
					return `{"total_count":1,"statuses":[{"context":"ci","state":"pending"}]}`, true
				}
				return "", false
			},
			check: func(f Facts) bool { return !f.ChecksGreen },
		},
		{
			name: "more checks than read", login: "me",
			answer: func(p string) (string, bool) {
				if strings.Contains(p, "/check-runs") {
					return `{"total_count":150,"check_runs":[{"name":"build","status":"completed","conclusion":"success"}]}`, true
				}
				return "", false
			},
			check: func(f Facts) bool { return !f.ChecksGreen },
		},
		{
			name: "changes requested stays until the same reviewer approves", login: "me",
			answer: func(p string) (string, bool) {
				if strings.Contains(p, "pulls/7/reviews") {
					return `[[{"user":{"login":"carol"},"state":"CHANGES_REQUESTED","submitted_at":"2026-01-02T08:00:00Z"}],[{"user":{"login":"dave"},"state":"CHANGES_REQUESTED","submitted_at":"2026-01-02T08:30:00Z"},{"user":{"login":"dave"},"state":"APPROVED","submitted_at":"2026-01-02T09:30:00Z"}]]`, true
				}
				return "", false
			},
			check: func(f Facts) bool { return f.ChangesRequested },
		},
		{
			name: "a re-approval clears the request", login: "me",
			answer: func(p string) (string, bool) {
				if strings.Contains(p, "pulls/7/reviews") {
					return `[[{"user":{"login":"carol"},"state":"CHANGES_REQUESTED","submitted_at":"2026-01-02T08:00:00Z"},{"user":{"login":"carol"},"state":"APPROVED","submitted_at":"2026-01-02T09:00:00Z"}]]`, true
				}
				return "", false
			},
			check: func(f Facts) bool { return !f.ChangesRequested },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := Gather(t.Context(), fakeGH(t, tt.answer), Request{Ref: Ref{"acme", "app", 7}, Login: tt.login}, Policy{})
			if err != nil {
				t.Fatal(err)
			}
			if !tt.check(f) {
				t.Fatalf("facts: %+v", f)
			}
		})
	}
}

func TestGatherError(t *testing.T) {
	run := func(context.Context, ...string) ([]byte, error) { return nil, errors.New("rate limited") }
	if _, err := Gather(t.Context(), run, Request{Ref: Ref{"acme", "app", 7}}, Policy{}); err == nil || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("err = %v", err)
	}
}

func TestGatherRunsTheGate(t *testing.T) {
	p := Policy{Gate: &Gate{Command: []string{"sh", "-c", `printf '[{"severity":"block","message":"%s"}]' "$0"`, "{pr}@{sha}"}}}
	f, err := Gather(t.Context(), fakeGH(t, nil), Request{Ref: Ref{"acme", "app", 7}}, p)
	if err != nil {
		t.Fatal(err)
	}
	if f.Gate == nil || !f.Gate.Ran || len(f.Gate.Findings) != 1 || f.Gate.Findings[0].Message != "acme/app#7@"+head {
		t.Fatalf("gate: %+v", f.Gate)
	}
}

func TestRunGate(t *testing.T) {
	sh := func(script string) Gate { return Gate{Command: []string{"sh", "-c", script}} }
	ref := Ref{"acme", "app", 7}
	tests := []struct {
		name    string
		gate    Gate
		wantErr bool
		want    int
	}{
		{"array", sh(`echo '[{"severity":"warn"},{"severity":"block"}]'`), false, 2},
		{"object", sh(`echo '{"findings":[{"severity":"block"}]}'`), false, 1},
		{"no findings", sh(`echo '[]'`), false, 0},
		{"not json", sh(`echo oops`), true, 0},
		{"object without findings", sh(`echo '{}'`), true, 0},
		{"finding without severity", sh(`echo '[{"message":"x"}]'`), true, 0},
		{"non-zero exit", sh(`echo '[]'; exit 3`), true, 0},
		{"missing program", Gate{Command: []string{"/nonexistent/gate"}}, true, 0},
		{"bad timeout", Gate{Command: []string{"true"}, Timeout: "soon"}, true, 0},
		{"timeout", Gate{Command: []string{"sleep", "5"}, Timeout: "50ms"}, true, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := time.Now()
			r := RunGate(t.Context(), tt.gate, ref, head)
			if (r.Error != "") != tt.wantErr || r.Ran == tt.wantErr || len(r.Findings) != tt.want {
				t.Fatalf("result: %+v", r)
			}
			if time.Since(start) > 3*time.Second {
				t.Fatal("the gate was not stopped by its timeout")
			}
		})
	}
}

func TestLogAndCap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", LogFile)
	now := time.Date(2026, 5, 4, 23, 30, 0, 0, time.UTC)
	if n, err := ApprovedToday(path, now); err != nil || n != 0 {
		t.Fatalf("no log yet: %d, %v", n, err)
	}
	d := Evaluate(greenFacts(), botPolicy(Trusted))
	for _, e := range []Entry{
		{Time: now, Decision: d, Done: DoneApproved},
		{Time: now.Add(-time.Hour), Decision: d, Done: DoneApproved},
		{Time: now, Decision: d, Done: DoneRefused, Detail: "the head moved"},
		{Time: now.Add(-24 * time.Hour), Decision: d, Done: DoneApproved},
		{Time: now.Add(2 * time.Hour), Decision: d, Done: DoneApproved},
	} {
		if err := Append(path, e); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := ApprovedToday(path, now); err != nil || n != 2 {
		t.Fatalf("approved today = %d, %v", n, err)
	}
	raw, _ := os.ReadFile(path)
	if lines := strings.Count(string(raw), "\n"); lines != 5 {
		t.Fatalf("want one line per decision, got %d", lines)
	}
	for _, key := range []string{`"pr":"acme/app#7"`, `"sha":"` + head, `"mode":"trusted"`, `"sources":[`, `"stops":[]`, `"action":"approve"`, `"done":"approved"`} {
		if !strings.Contains(string(raw), key) {
			t.Errorf("log line lacks %s:\n%s", key, raw)
		}
	}
}

func TestApprovedTodayRefusesDamagedLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), LogFile)
	if err := os.WriteFile(path, []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ApprovedToday(path, time.Now()); err == nil {
		t.Fatal("a damaged log must not read as zero approvals")
	}
}

func TestKillSwitch(t *testing.T) {
	dir := t.TempDir()
	none := func(string) string { return "" }
	if got := KillSwitch(none, dir); got != "" {
		t.Fatalf("off: %q", got)
	}
	if got := KillSwitch(func(k string) string { return map[string]string{KillEnv: "1"}[k] }, dir); !strings.Contains(got, KillEnv) {
		t.Fatalf("env: %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, KillFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := KillSwitch(none, dir); !strings.Contains(got, KillFile) {
		t.Fatalf("file: %q", got)
	}
}

func TestRunGateIgnoresCallerFolder(t *testing.T) {
	caller := t.TempDir()
	if err := os.WriteFile(filepath.Join(caller, "gate.sh"), []byte("echo '[]'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(caller)
	r := RunGate(t.Context(), Gate{Command: []string{"sh", "gate.sh"}}, Ref{"acme", "app", 7}, head)
	if r.Ran || r.Error == "" {
		t.Fatalf("a script in the caller's folder ran as the gate: %+v", r)
	}
}
