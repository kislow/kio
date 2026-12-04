package approval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

const defaultGateTimeout = 5 * time.Minute

func (g Gate) timeout() (time.Duration, error) {
	if g.Timeout == "" {
		return defaultGateTimeout, nil
	}
	d, err := time.ParseDuration(g.Timeout)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("timeout %q: use a duration like 2m", g.Timeout)
	}
	return d, nil
}

// Ref names a pull request.
type Ref struct {
	Owner  string
	Repo   string
	Number int
}

func (r Ref) String() string { return fmt.Sprintf("%s/%s#%d", r.Owner, r.Repo, r.Number) }

// RunGate runs the gate command in a fresh empty folder against the pull
// request at sha and reads its findings. Never the caller's folder: after a
// checkout of the pull request, a relative script there is the change's own
// code, which could clear itself. A gate that cannot start, exits non-zero, times out or
// prints anything but JSON findings is an Error, which stops the decision.
// The output is either an array of findings or {"findings": [...]}.
func RunGate(ctx context.Context, g Gate, ref Ref, sha string) GateResult {
	timeout, err := g.timeout()
	if err != nil {
		return GateResult{Error: err.Error()}
	}
	dir, err := os.MkdirTemp("", "ki-gate-")
	if err != nil {
		return GateResult{Error: fmt.Sprintf("gate folder: %v", err)}
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	repl := strings.NewReplacer("{pr}", ref.String(), "{repo}", ref.Owner+"/"+ref.Repo, "{number}", fmt.Sprint(ref.Number), "{sha}", sha)
	args := make([]string, len(g.Command)-1)
	for i, a := range g.Command[1:] {
		args[i] = repl.Replace(a)
	}
	cmd := exec.CommandContext(ctx, g.Command[0], args...) // #nosec G204 -- the command is the project's own configuration
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return GateResult{Error: fmt.Sprintf("gate %s: %v: %s", g.Command[0], err, firstLine(stderr.String()))}
	}
	findings, err := ParseFindings(stdout.Bytes())
	if err != nil {
		return GateResult{Error: fmt.Sprintf("gate %s: %v", g.Command[0], err)}
	}
	return GateResult{Ran: true, Findings: findings}
}

// ParseFindings reads a gate's output.
func ParseFindings(raw []byte) ([]Finding, error) {
	raw = bytes.TrimSpace(raw)
	var list []Finding
	if bytes.HasPrefix(raw, []byte("[")) {
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, fmt.Errorf("output is not JSON findings: %w", err)
		}
	} else {
		var wrapped struct {
			Findings *[]Finding `json:"findings"`
		}
		if err := json.Unmarshal(raw, &wrapped); err != nil || wrapped.Findings == nil {
			return nil, errors.New("output is not JSON findings: want an array or an object with findings")
		}
		list = *wrapped.Findings
	}
	for i, f := range list {
		if strings.TrimSpace(f.Severity) == "" {
			return nil, fmt.Errorf("finding %d has no severity", i+1)
		}
	}
	return list, nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}
