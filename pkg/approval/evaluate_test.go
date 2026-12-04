package approval

import (
	"slices"
	"testing"
)

const head = "0123456789abcdef0123456789abcdef01234567"

func botPolicy(mode Mode) Policy {
	return Policy{
		Mode: mode,
		Reviewers: []Reviewer{{
			Name: "review-bot", Logins: []string{"review-bot[bot]"}, Marker: "<!-- review -->",
			Clear: `(?i)no blocking issues`, NeedsPerson: `(?i)needs a person: (.+)`, Commit: `reviewed ([0-9a-f]{7,40})`,
		}},
	}
}

func botComment(body string) Comment {
	return Comment{Login: "review-bot[bot]", Body: "<!-- review -->\n" + body}
}

// greenFacts is a pull request nothing stops, reviewed clear at the head.
func greenFacts() Facts {
	return Facts{
		PR: "acme/app#7", HeadSHA: head, ChecksGreen: true, Files: []string{"main.go", "docs/a.md"},
		Comments: []Comment{botComment("No blocking issues. reviewed " + head[:12])},
	}
}

func codes(d Decision) []string {
	out := make([]string, 0, len(d.Stops))
	for _, s := range d.Stops {
		out = append(out, s.Code)
	}
	return out
}

func TestEvaluate(t *testing.T) {
	zero := 0
	tests := []struct {
		name   string
		mode   Mode
		mutate func(*Facts, *Policy)
		action Action
		stops  []string
		reason string
	}{
		{name: "trusted approves a clear reviewer", mode: Trusted, action: ActionApprove},
		{name: "assisted is ready, never approve", mode: Assisted, action: ActionReady},
		{name: "manual only reports", mode: Manual, action: ActionReport},
		{name: "empty mode is manual", mode: "", action: ActionReport},
		{
			name: "a stale reviewer sha does not count", mode: Trusted, action: ActionStop, stops: []string{StopNoClear},
			mutate: func(f *Facts, _ *Policy) {
				f.Comments = []Comment{botComment("No blocking issues. reviewed deadbeef1234")}
			},
		},
		{
			name: "a comment without a commit does not count", mode: Trusted, action: ActionStop, stops: []string{StopNoClear},
			mutate: func(f *Facts, _ *Policy) { f.Comments = []Comment{botComment("No blocking issues.")} },
		},
		{
			name: "an abbreviation under seven characters does not count", mode: Trusted, action: ActionStop, stops: []string{StopNoClear},
			mutate: func(f *Facts, p *Policy) {
				p.Reviewers[0].Commit = `reviewed ([0-9a-f]+)`
				f.Comments = []Comment{botComment("No blocking issues. reviewed 01234")}
			},
		},
		{
			name: "no comment at all", mode: Trusted, action: ActionStop, stops: []string{StopNoClear},
			mutate: func(f *Facts, _ *Policy) { f.Comments = nil },
		},
		{
			name: "a comment without the marker is not the source's", mode: Trusted, action: ActionStop, stops: []string{StopNoClear},
			mutate: func(f *Facts, _ *Policy) {
				f.Comments = []Comment{{Login: "review-bot[bot]", Body: "No blocking issues. reviewed " + head}}
			},
		},
		{
			name: "someone else's comment is not the source's", mode: Trusted, action: ActionStop, stops: []string{StopNoClear},
			mutate: func(f *Facts, _ *Policy) {
				f.Comments = []Comment{{Login: "mallory", Body: "<!-- review -->\nNo blocking issues. reviewed " + head}}
			},
		},
		{
			name: "the latest comment wins", mode: Trusted, action: ActionStop, stops: []string{StopNeedsPerson},
			mutate: func(f *Facts, _ *Policy) {
				f.Comments = append(f.Comments, botComment("Needs a person: touches billing. reviewed "+head))
			},
		},
		{
			name: "needs a person stops trusted", mode: Trusted, action: ActionStop, stops: []string{StopNeedsPerson},
			mutate: func(f *Facts, _ *Policy) {
				f.Comments = []Comment{botComment("Needs a person: schema change. reviewed " + head)}
			},
		},
		{
			name: "needs a person beats clear in the same comment", mode: Trusted, action: ActionStop, stops: []string{StopNeedsPerson},
			mutate: func(f *Facts, _ *Policy) {
				f.Comments = []Comment{botComment("No blocking issues. Needs a person: schema change. reviewed " + head)}
			},
		},
		{
			name: "a later comment without a commit does not hide a needs-person", mode: Trusted, action: ActionStop, stops: []string{StopNeedsPerson},
			mutate: func(f *Facts, _ *Policy) {
				f.Comments = []Comment{botComment("reviewed " + head[:12] + " needs a person: iam"), botComment("")}
			},
		},
		{
			name: "model dont_approve stops trusted", mode: Trusted, action: ActionStop, stops: []string{StopDontApprove},
			mutate: func(f *Facts, _ *Policy) { f.Model = &ModelVerdict{Reason: "missing a nil check"} },
		},
		{
			name: "a model approve is one more source", mode: Trusted, action: ActionApprove,
			mutate: func(f *Facts, p *Policy) { f.Comments = nil; p.Reviewers = nil; f.Model = &ModelVerdict{Approve: true} },
		},
		{
			name: "a hard-stop path stops", mode: Trusted, action: ActionStop, stops: []string{StopHardPath},
			mutate: func(f *Facts, p *Policy) {
				p.HardStops.Paths = []string{"**/iam/**"}
				f.Files = []string{"infra/iam/role.tf"}
			},
		},
		{
			name: "a hard-stop reason in a clear comment stops", mode: Trusted, action: ActionStop, stops: []string{StopHardReason},
			mutate: func(f *Facts, p *Policy) {
				p.HardStops.Reasons = []string{`(?i)security`}
				f.Comments = []Comment{botComment("No blocking issues, security sensitive. reviewed " + head)}
			},
		},
		{
			name: "the daily cap stops", mode: Trusted, action: ActionStop, stops: []string{StopCap},
			mutate: func(f *Facts, _ *Policy) { f.ApprovedToday = DefaultDailyCap },
		},
		{
			name: "a cap of zero allows none", mode: Trusted, action: ActionStop, stops: []string{StopCap},
			mutate: func(_ *Facts, p *Policy) { p.DailyCap = &zero },
		},
		{
			name: "the kill switch stops", mode: Trusted, action: ActionStop, stops: []string{StopKillSwitch},
			mutate: func(f *Facts, _ *Policy) { f.KillSwitch = "KI_APPROVE_KILL is set" },
		},
		{
			name: "the kill switch stops assisted too", mode: Assisted, action: ActionStop, stops: []string{StopKillSwitch},
			mutate: func(f *Facts, _ *Policy) { f.KillSwitch = "file exists" },
		},
		{name: "draft", mode: Trusted, action: ActionStop, stops: []string{StopDraft}, mutate: func(f *Facts, _ *Policy) { f.Draft = true }},
		{name: "own pull request", mode: Trusted, action: ActionStop, stops: []string{StopOwnPR}, mutate: func(f *Facts, _ *Policy) { f.Own = true }},
		{name: "red checks", mode: Trusted, action: ActionStop, stops: []string{StopChecks}, mutate: func(f *Facts, _ *Policy) { f.ChecksGreen = false }},
		{name: "conflict", mode: Trusted, action: ActionStop, stops: []string{StopConflict}, mutate: func(f *Facts, _ *Policy) { f.Conflict = true }},
		{
			name: "changes requested", mode: Assisted, action: ActionStop, stops: []string{StopChangesRequested},
			mutate: func(f *Facts, _ *Policy) { f.ChangesRequested = true },
		},
		{name: "no head", mode: Trusted, action: ActionStop, stops: []string{StopNoHead, StopNoClear}, mutate: func(f *Facts, _ *Policy) { f.HeadSHA = "" }},
		{
			name: "files not all listed", mode: Trusted, action: ActionStop, stops: []string{StopFiles},
			mutate: func(f *Facts, _ *Policy) { f.FilesTruncated = true },
		},
		{
			name: "a gate with only warnings approves", mode: Trusted, action: ActionApprove,
			mutate: func(f *Facts, p *Policy) {
				p.Gate = &Gate{Command: []string{"gate"}}
				f.Gate = &GateResult{Ran: true, Findings: []Finding{{Severity: "warn", Message: "long file"}}}
			},
		},
		{
			name: "a blocking gate finding stops", mode: Trusted, action: ActionStop, stops: []string{StopGateBlock},
			mutate: func(f *Facts, p *Policy) {
				p.Gate = &Gate{Command: []string{"gate"}}
				f.Gate = &GateResult{Ran: true, Findings: []Finding{{Severity: "BLOCK", Message: "secret in diff"}}}
			},
		},
		{
			name: "a gate that did not run stops", mode: Trusted, action: ActionStop, stops: []string{StopGateError},
			mutate: func(_ *Facts, p *Policy) { p.Gate = &Gate{Command: []string{"gate"}} },
		},
		{
			name: "a gate that errored stops", mode: Trusted, action: ActionStop, stops: []string{StopGateError},
			mutate: func(f *Facts, p *Policy) {
				p.Gate = &Gate{Command: []string{"gate"}}
				f.Gate = &GateResult{Error: "exit status 2"}
			},
		},
		{
			name: "a gate that errored carries its reason", mode: Trusted, action: ActionStop, stops: []string{StopGateError},
			mutate: func(f *Facts, p *Policy) {
				p.Gate = &Gate{Command: []string{"gate"}}
				f.Gate = &GateResult{Error: "gate g: exit status 2"}
			},
			reason: "gate g: exit status 2",
		},
		{
			name: "an invalid policy stops", mode: Trusted, action: ActionStop, stops: []string{StopPolicy},
			mutate: func(_ *Facts, p *Policy) { p.Reviewers[0].Clear = "(" },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, p := greenFacts(), botPolicy(tt.mode)
			if tt.mutate != nil {
				tt.mutate(&f, &p)
			}
			d := Evaluate(f, p)
			if d.Action != tt.action {
				t.Fatalf("action = %s, want %s (stops %v)", d.Action, tt.action, d.Stops)
			}
			if got := codes(d); !slices.Equal(got, append([]string{}, tt.stops...)) {
				t.Fatalf("stops = %v, want %v", got, tt.stops)
			}
			if tt.reason != "" && d.Stops[0].Detail != tt.reason {
				t.Fatalf("detail = %q, want %q", d.Stops[0].Detail, tt.reason)
			}
		})
	}
}

func TestEvaluateSourcesAndFloorInManual(t *testing.T) {
	f := greenFacts()
	f.Draft = true
	d := Evaluate(f, botPolicy(Manual))
	if d.Action != ActionReport || !slices.Equal(codes(d), []string{StopDraft}) {
		t.Fatalf("manual must still report the floor: %+v", d)
	}
	if len(d.Sources) != 1 || d.Sources[0].State != SourceClear || d.Sources[0].SHA != head[:12] {
		t.Fatalf("sources: %+v", d.Sources)
	}
}

func TestEvaluateNeedsPersonReason(t *testing.T) {
	f := greenFacts()
	f.Comments = []Comment{botComment("Needs a person: schema change. reviewed " + head)}
	d := Evaluate(f, botPolicy(Trusted))
	if len(d.Sources) != 1 || d.Sources[0].State != SourceNeedsPerson || d.Sources[0].Reason != "schema change. reviewed "+head {
		t.Fatalf("sources: %+v", d.Sources)
	}
}

func TestEvaluateStaleIsNotCounted(t *testing.T) {
	f := greenFacts()
	f.Comments = []Comment{botComment("Needs a person: old concern. reviewed deadbeef1234")}
	d := Evaluate(f, botPolicy(Trusted))
	if d.Sources[0].State != SourceStale || hasStop(d.Stops, StopNeedsPerson) {
		t.Fatalf("a stale comment must not stop or clear: %+v", d)
	}
}

func TestGlob(t *testing.T) {
	tests := []struct {
		glob, file string
		want       bool
	}{
		{"*.tf", "main.tf", true},
		{"*.tf", "infra/main.tf", false},
		{"**/*.tf", "main.tf", true},
		{"**/*.tf", "a/b/main.tf", true},
		{"infra/**", "infra/a/b.tf", true},
		{"infra/**", "other/infra/a.tf", false},
		{".github/workflows/**", ".github/workflows/ci.yml", true},
		{"docs/?.md", "docs/a.md", true},
		{"docs/?.md", "docs/ab.md", false},
		{"a.b", "axb", false},
	}
	for _, tt := range tests {
		if got := globRegexp(tt.glob).MatchString(tt.file); got != tt.want {
			t.Errorf("%s on %s = %v, want %v", tt.glob, tt.file, got, tt.want)
		}
	}
}

func TestValidate(t *testing.T) {
	neg := -1
	tests := []struct {
		name   string
		policy Policy
		ok     bool
	}{
		{"empty", Policy{}, true},
		{"full", botPolicy(Trusted), true},
		{"bad mode", Policy{Mode: "auto"}, false},
		{"negative cap", Policy{DailyCap: &neg}, false},
		{"reviewer without logins", Policy{Reviewers: []Reviewer{{Name: "x", Clear: "a", NeedsPerson: "b", Commit: "(c)"}}}, false},
		{"commit without a group", Policy{Reviewers: []Reviewer{{Name: "x", Logins: []string{"x"}, Clear: "a", NeedsPerson: "b", Commit: "c"}}}, false},
		{"bad pattern", Policy{Reviewers: []Reviewer{{Name: "x", Logins: []string{"x"}, Clear: "(", NeedsPerson: "b", Commit: "(c)"}}}, false},
		{"duplicate reviewer", Policy{Reviewers: append(botPolicy("").Reviewers, botPolicy("").Reviewers...)}, false},
		{"gate without command", Policy{Gate: &Gate{}}, false},
		{"gate with an absolute command", Policy{Gate: &Gate{Command: []string{"/usr/local/bin/gate", "{pr}"}}}, true},
		{"gate with a bare command", Policy{Gate: &Gate{Command: []string{"pr-gate"}}}, true},
		{"gate with a relative command", Policy{Gate: &Gate{Command: []string{"scripts/gate"}}}, false},
		{"gate with a dot-relative command", Policy{Gate: &Gate{Command: []string{"./gate"}}}, false},
		{"gate with bad timeout", Policy{Gate: &Gate{Command: []string{"g"}, Timeout: "soon"}}, false},
		{"empty glob", Policy{HardStops: HardStops{Paths: []string{" "}}}, false},
		{"bad reason pattern", Policy{HardStops: HardStops{Reasons: []string{"("}}}, false},
	}
	for _, tt := range tests {
		err := tt.policy.Validate()
		if (err == nil) != tt.ok {
			t.Errorf("%s: err = %v", tt.name, err)
		}
	}
}
