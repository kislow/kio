// Package approval decides whether a pull request may be approved: a pure
// Evaluate over facts and a per-project policy, and a Gather step that reads
// those facts with gh. Callers (ki approve, dashboards, scripts) share the one
// decision and post the approval themselves.
package approval

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// ErrInvalid wraps every policy validation failure.
var ErrInvalid = errors.New("invalid approve policy")

// Mode is how far a clear decision goes.
type Mode string

const (
	// Manual reports the decision and never approves.
	Manual Mode = "manual"
	// Assisted turns a clear decision into "ready for one approve click".
	Assisted Mode = "assisted"
	// Trusted approves on a clear decision without a person.
	Trusted Mode = "trusted"
)

// DefaultDailyCap is the approvals a day allowed when the policy sets none.
const DefaultDailyCap = 10

// ParseMode reads a mode name; the empty string is Manual.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(s); m {
	case "":
		return Manual, nil
	case Manual, Assisted, Trusted:
		return m, nil
	}
	return "", fmt.Errorf("%w: mode %q is not manual, assisted or trusted", ErrInvalid, s)
}

// Policy is the `approve:` block of a project in projects.yaml. Patterns are
// Go (RE2) regular expressions.
type Policy struct {
	Mode      Mode       `yaml:"mode"`
	Reviewers []Reviewer `yaml:"reviewers"`
	Gate      *Gate      `yaml:"gate"`
	HardStops HardStops  `yaml:"hard_stops"`
	// DailyCap is the approvals allowed per UTC day; nil means DefaultDailyCap, 0 allows none.
	DailyCap *int `yaml:"daily_cap"`
}

// Reviewer is one source of review comments: a bot or an agent that comments
// on the pull request. Its latest matching comment counts only when the commit
// it names is the current head.
type Reviewer struct {
	Name   string   `yaml:"name"`
	Logins []string `yaml:"logins"`
	// Marker, when set, must appear in a comment for it to come from this source.
	Marker string `yaml:"marker"`
	// Clear matches a comment that found nothing to stop the change.
	Clear string `yaml:"clear"`
	// NeedsPerson matches a comment that asks for a person; its first capture
	// group, else the whole match, is the reason.
	NeedsPerson string `yaml:"needs_person"`
	// Commit matches the commit the comment reviewed; its first capture group is the sha
	// or an abbreviation of at least seven characters.
	Commit string `yaml:"commit"`
}

// Gate is a command run against the pull request that prints JSON findings.
type Gate struct {
	// Command is the program and its arguments, run without a shell. The program
	// is an absolute path or a bare name on PATH, never relative to the checkout. {pr}, {repo},
	// {number} and {sha} in an argument are replaced.
	Command []string `yaml:"command"`
	// Timeout is a duration such as 2m; empty means 5m.
	Timeout string `yaml:"timeout"`
}

// HardStops always need a person, in every mode.
type HardStops struct {
	// Paths are globs on changed files: * stays inside a folder, ** crosses folders.
	Paths []string `yaml:"paths"`
	// Reasons are patterns matched against reviewer comments and the model review's security note.
	Reasons []string `yaml:"reasons"`
}

// Cap is the daily approval limit.
func (p Policy) Cap() int {
	if p.DailyCap == nil {
		return DefaultDailyCap
	}
	return *p.DailyCap
}

// Validate collects every problem of the policy.
func (p Policy) Validate() error {
	var errs []error
	bad := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...)))
	}
	if _, err := ParseMode(string(p.Mode)); err != nil {
		errs = append(errs, err)
	}
	if p.DailyCap != nil && *p.DailyCap < 0 {
		bad("daily_cap must not be negative")
	}
	names := map[string]bool{}
	for i, r := range p.Reviewers {
		where := fmt.Sprintf("reviewers[%d]", i)
		if r.Name == "" || names[r.Name] {
			bad("%s: name is required and must be unique", where)
		}
		names[r.Name] = true
		if len(r.Logins) == 0 || slicesHasEmpty(r.Logins) {
			bad("%s: logins must be a non-empty list of logins", where)
		}
		for field, pattern := range map[string]string{"clear": r.Clear, "needs_person": r.NeedsPerson, "commit": r.Commit} {
			re, err := regexp.Compile(pattern)
			switch {
			case pattern == "":
				bad("%s: %s is required", where, field)
			case err != nil:
				bad("%s: %s is not a valid pattern: %v", where, field, err)
			case field == "commit" && re.NumSubexp() < 1:
				bad("%s: commit needs a capture group around the sha", where)
			}
		}
	}
	if g := p.Gate; g != nil {
		switch {
		case len(g.Command) == 0 || g.Command[0] == "":
			bad("gate: command is required")
		case !filepath.IsAbs(g.Command[0]) && strings.Contains(g.Command[0], "/"):
			// After gh pr checkout a relative path would run the pull request's own code as its gate.
			bad("gate: command %q must be an absolute path or a bare name looked up on PATH, not a relative path", g.Command[0])
		}
		if _, err := g.timeout(); err != nil {
			bad("gate: %v", err)
		}
	}
	for _, glob := range p.HardStops.Paths {
		if strings.TrimSpace(glob) == "" {
			bad("hard_stops: paths must not hold an empty glob")
		}
	}
	for _, pattern := range p.HardStops.Reasons {
		if _, err := regexp.Compile(pattern); err != nil || pattern == "" {
			bad("hard_stops: reason %q is not a valid pattern", pattern)
		}
	}
	return errors.Join(errs...)
}

func slicesHasEmpty(s []string) bool {
	for _, v := range s {
		if strings.TrimSpace(v) == "" {
			return true
		}
	}
	return false
}
