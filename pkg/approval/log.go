package approval

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Names of the files and the variable that live in a state directory.
const (
	// LogFile is the decision log: one JSON line per decision.
	LogFile = "approvals.jsonl"
	// KillFile stops every approval while it exists.
	KillFile = "approve.kill"
	// KillEnv stops every approval while it is set to anything.
	KillEnv = "KI_APPROVE_KILL"
)

// Done is what became of a decision, as its log entry records it.
const (
	DoneApproved = "approved"
	DoneNone     = "none"
	DoneRefused  = "refused"
)

// Entry is one line of the decision log.
type Entry struct {
	Time time.Time `json:"time"`
	Decision
	// Done is what the caller did with the decision.
	Done string `json:"done"`
	// Detail is why a decision ended in no approval, or the review's address once approved.
	Detail string `json:"detail,omitempty"`
}

// Append adds one entry to the decision log at path, creating it as needed.
func Append(path string, e Entry) error {
	line, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("encoding the decision: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("creating %s: %w", filepath.Dir(path), err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) // #nosec G304 -- path is ki's own state file
	if err != nil {
		return fmt.Errorf("opening %s: %w", path, err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		return fmt.Errorf("writing %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("closing %s: %w", path, err)
	}
	return nil
}

// ApprovedToday counts the approvals the log records on the UTC day of now. A
// log that does not exist yet counts none; one that cannot be read is an error,
// so the cap cannot be skipped by damaging the log.
func ApprovedToday(path string, now time.Time) (int, error) {
	f, err := os.Open(path) // #nosec G304 -- path is ki's own state file
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reading %s: %w", path, err)
	}
	defer f.Close()
	day := now.UTC().Format(time.DateOnly)
	n := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var e Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return 0, fmt.Errorf("%s has a line that is not a decision: %w", path, err)
		}
		if e.Done == DoneApproved && e.Time.UTC().Format(time.DateOnly) == day {
			n++
		}
	}
	if err := sc.Err(); err != nil {
		return 0, fmt.Errorf("reading %s: %w", path, err)
	}
	return n, nil
}

// KillSwitch says why approvals are stopped, "" when they are not: the
// environment variable is set, or the kill file exists in dir.
func KillSwitch(getenv func(string) string, dir string) string {
	if getenv(KillEnv) != "" {
		return KillEnv + " is set"
	}
	kill := filepath.Join(dir, KillFile)
	if _, err := os.Stat(kill); err == nil {
		return kill + " exists"
	} else if !errors.Is(err, os.ErrNotExist) {
		return kill + " cannot be read: " + err.Error()
	}
	return ""
}
