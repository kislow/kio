package approval

import (
	"fmt"
	"regexp"
	"strings"
)

// Comment is one comment or review body on the pull request, oldest first.
type Comment struct {
	Login string `json:"login"`
	Body  string `json:"body"`
}

// Finding is one line of a gate's output.
type Finding struct {
	Severity string `json:"severity"`
	Message  string `json:"message,omitempty"`
	Path     string `json:"path,omitempty"`
}

// GateResult is what running the gate produced. Error is set when the gate
// could not run or its output could not be read.
type GateResult struct {
	Ran      bool      `json:"ran"`
	Findings []Finding `json:"findings,omitempty"`
	Error    string    `json:"error,omitempty"`
}

// ModelVerdict is the verdict of a model review run for this decision.
type ModelVerdict struct {
	Approve bool
	Reason  string
	// Security names the security surface the review found, "" when none.
	Security string
}

// Facts is everything Evaluate looks at. Gather reads most of it; the caller
// adds the kill switch, the day's approvals and a model verdict.
type Facts struct {
	PR      string
	HeadSHA string

	Draft            bool
	Own              bool
	Conflict         bool
	ChangesRequested bool
	ChecksGreen      bool
	ChecksDetail     string

	Files          []string
	FilesTruncated bool
	Comments       []Comment

	Gate  *GateResult
	Model *ModelVerdict

	ApprovedToday int
	// KillSwitch is the reason every approval is stopped, "" when it is off.
	KillSwitch string
}

// Action is what the decision comes to.
type Action string

const (
	// ActionReport is a manual-mode decision: nothing is approved.
	ActionReport Action = "report"
	// ActionReady is a clear decision in assisted mode: one approve click.
	ActionReady Action = "ready"
	// ActionApprove is a clear decision in trusted mode.
	ActionApprove Action = "approve"
	// ActionStop is a decision with at least one stop, in assisted or trusted mode.
	ActionStop Action = "stop"
)

// Stop codes.
const (
	StopDraft            = "draft"
	StopOwnPR            = "own_pr"
	StopChecks           = "checks"
	StopConflict         = "conflict"
	StopChangesRequested = "changes_requested"
	StopNeedsPerson      = "needs_person"
	StopDontApprove      = "dont_approve"
	StopHardPath         = "hard_stop_path"
	StopHardReason       = "hard_stop_reason"
	StopGateBlock        = "gate_block"
	StopGateError        = "gate_error"
	StopCap              = "daily_cap"
	StopKillSwitch       = "kill_switch"
	StopNoClear          = "no_clear_reviewer"
	StopFiles            = "files_truncated"
	StopPolicy           = "invalid_policy"
	StopNoHead           = "no_head"
)

// Stop is one reason the change needs a person.
type Stop struct {
	Code   string `json:"code"`
	Detail string `json:"detail,omitempty"`
}

// Source states.
const (
	SourceClear       = "clear"
	SourceNeedsPerson = "needs_person"
	SourceDontApprove = "dont_approve"
	// SourceStale is a comment that reviewed another commit than the head.
	SourceStale = "stale"
	// SourceUndecided is a current comment that is neither clear nor a request for a person.
	SourceUndecided = "undecided"
	// SourceSilent is a source with no comment at all.
	SourceSilent = "silent"
)

// ModelSource is the name the model review goes by in a decision's sources.
const ModelSource = "model"

// Source is what one reviewer source said about the head.
type Source struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	SHA    string `json:"sha,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// Decision is the outcome for one pull request at one head.
type Decision struct {
	PR      string      `json:"pr"`
	SHA     string      `json:"sha"`
	Mode    Mode        `json:"mode"`
	Action  Action      `json:"action"`
	Sources []Source    `json:"sources"`
	Gate    *GateResult `json:"gate,omitempty"`
	Stops   []Stop      `json:"stops"`
}

// Evaluate decides a pull request from its facts and the project's policy. It
// does no I/O. The floor (no draft, own pull request, red checks, conflict,
// requested changes, a reviewer needing a person, a model dont_approve, hard
// stops, the daily cap, the kill switch) holds in every mode; modes differ only
// in what a clear decision turns into. A policy that does not validate stops.
func Evaluate(f Facts, p Policy) Decision {
	mode, err := ParseMode(string(p.Mode))
	if err != nil {
		mode = Manual
	}
	d := Decision{PR: f.PR, SHA: f.HeadSHA, Mode: mode, Sources: []Source{}, Stops: []Stop{}, Gate: f.Gate}
	stop := func(code, format string, args ...any) {
		d.Stops = append(d.Stops, Stop{Code: code, Detail: fmt.Sprintf(format, args...)})
	}

	if err := p.Validate(); err != nil {
		stop(StopPolicy, "%v", err)
		return d.finish()
	}
	if f.KillSwitch != "" {
		stop(StopKillSwitch, "%s", f.KillSwitch)
	}
	if f.HeadSHA == "" {
		stop(StopNoHead, "the head commit is unknown")
	}
	floor(f, stop)
	if cap := p.Cap(); f.ApprovedToday >= cap {
		stop(StopCap, "%d approved today, the cap is %d", f.ApprovedToday, cap)
	}

	texts := evaluateSources(f, p, &d, stop)
	hardStops(f, p, texts, stop)
	gate(f, p, stop)

	if !hasClear(d.Sources) && !hasStop(d.Stops, StopNeedsPerson, StopDontApprove) {
		stop(StopNoClear, "no reviewer has cleared the head commit")
	}
	return d.finish()
}

func (d Decision) finish() Decision {
	switch {
	case d.Mode == Manual:
		d.Action = ActionReport
	case len(d.Stops) > 0:
		d.Action = ActionStop
	case d.Mode == Assisted:
		d.Action = ActionReady
	default:
		d.Action = ActionApprove
	}
	return d
}

func floor(f Facts, stop func(string, string, ...any)) {
	if f.Draft {
		stop(StopDraft, "the pull request is a draft")
	}
	if f.Own {
		stop(StopOwnPR, "approval needs another account")
	}
	if !f.ChecksGreen {
		stop(StopChecks, "%s", orDefault(f.ChecksDetail, "checks are not all green"))
	}
	if f.Conflict {
		stop(StopConflict, "the branch conflicts with its base")
	}
	if f.ChangesRequested {
		stop(StopChangesRequested, "a reviewer requested changes")
	}
	if f.FilesTruncated {
		stop(StopFiles, "the changed files are not all listed, so hard stops cannot be checked")
	}
}

// evaluateSources classifies each reviewer source and the model verdict, and
// returns the text of the current ones for the reason hard stops.
func evaluateSources(f Facts, p Policy, d *Decision, stop func(string, string, ...any)) []string {
	var texts []string
	for _, r := range p.Reviewers {
		src, body := r.read(f)
		d.Sources = append(d.Sources, src)
		switch src.State {
		case SourceNeedsPerson:
			stop(StopNeedsPerson, "%s: %s", r.Name, orDefault(src.Reason, "a person is needed"))
			texts = append(texts, body)
		case SourceClear, SourceUndecided:
			texts = append(texts, body)
		}
	}
	if m := f.Model; m != nil {
		src := Source{Name: ModelSource, State: SourceClear, SHA: f.HeadSHA}
		if !m.Approve {
			src.State, src.Reason = SourceDontApprove, m.Reason
			stop(StopDontApprove, "the model review: %s", orDefault(m.Reason, "do not approve"))
		}
		d.Sources = append(d.Sources, src)
		texts = append(texts, m.Security, m.Reason)
	}
	return texts
}

// read is the latest comment of the source that names a commit and what it
// says about the head. A later comment without a commit, such as an empty
// review body from a thread reply, must not hide an earlier verdict.
func (r Reviewer) read(f Facts) (Source, string) {
	src := Source{Name: r.Name, State: SourceSilent}
	commit := regexp.MustCompile(r.Commit)
	var body, sha string
	found := false
	for _, c := range f.Comments {
		if !r.owns(c) {
			continue
		}
		if m := commit.FindStringSubmatch(c.Body); m != nil {
			body, sha, found = c.Body, strings.ToLower(m[1]), true
		}
	}
	if !found {
		return src, ""
	}
	src.SHA = sha
	if len(sha) < 7 || f.HeadSHA == "" || !strings.HasPrefix(strings.ToLower(f.HeadSHA), sha) {
		src.State = SourceStale
		return src, ""
	}
	if m := regexp.MustCompile(r.NeedsPerson).FindStringSubmatch(body); m != nil {
		reason := m[0]
		if len(m) > 1 {
			reason = m[1]
		}
		src.State, src.Reason = SourceNeedsPerson, strings.TrimSpace(reason)
		return src, body
	}
	src.State = SourceUndecided
	if regexp.MustCompile(r.Clear).MatchString(body) {
		src.State = SourceClear
	}
	return src, body
}

func (r Reviewer) owns(c Comment) bool {
	if r.Marker != "" && !strings.Contains(c.Body, r.Marker) {
		return false
	}
	for _, l := range r.Logins {
		if strings.EqualFold(l, c.Login) {
			return true
		}
	}
	return false
}

func hardStops(f Facts, p Policy, texts []string, stop func(string, string, ...any)) {
	for _, glob := range p.HardStops.Paths {
		re := globRegexp(glob)
		for _, file := range f.Files {
			if re.MatchString(file) {
				stop(StopHardPath, "%s matches %s", file, glob)
				break
			}
		}
	}
	for _, pattern := range p.HardStops.Reasons {
		re := regexp.MustCompile(pattern)
		for _, t := range texts {
			if re.MatchString(t) {
				stop(StopHardReason, "a review matches %q", pattern)
				break
			}
		}
	}
}

func gate(f Facts, p Policy, stop func(string, string, ...any)) {
	if p.Gate == nil {
		return
	}
	switch g := f.Gate; {
	case g != nil && g.Error != "":
		stop(StopGateError, "%s", g.Error)
	case g == nil || !g.Ran:
		stop(StopGateError, "the gate did not run")
	default:
		for _, fd := range g.Findings {
			if strings.EqualFold(fd.Severity, "block") {
				stop(StopGateBlock, "%s", orDefault(fd.Message, "a finding blocks"))
			}
		}
	}
}

// globRegexp turns a path glob into an anchored pattern: * and ? stay inside a
// folder, ** crosses folders, and "**/" also matches no folder at all.
func globRegexp(glob string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(glob); i++ {
		switch c := glob[i]; {
		case c == '*' && strings.HasPrefix(glob[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case c == '*' && strings.HasPrefix(glob[i:], "**"):
			b.WriteString(".*")
			i++
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}

func hasClear(srcs []Source) bool {
	for _, s := range srcs {
		if s.State == SourceClear {
			return true
		}
	}
	return false
}

func hasStop(stops []Stop, codes ...string) bool {
	for _, s := range stops {
		for _, c := range codes {
			if s.Code == c {
				return true
			}
		}
	}
	return false
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
