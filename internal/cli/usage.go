package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/kislow/kio/internal/ki"
)

// statuslineLimit bounds what `ki statusline` reads from Claude Code.
const statuslineLimit = 1 << 20

// usageReadings is what each agent reports about its subscription. A ledger
// that cannot be read only loses Claude's job readings; the pick goes on.
func (a *App) usageReadings(ctx context.Context, now time.Time) map[string]ki.Reading {
	ledger, err := ki.ReadLedger(filepath.Join(a.jobsDir(), ki.LedgerFile))
	if err != nil {
		fmt.Fprintf(a.Stderr, "ki: reading the job ledger for usage: %v\n", err)
	}
	if a.Readings != nil {
		return a.Readings(ctx, ledger)
	}
	return ki.UsageReadings(ctx, a.jobsDir(), a.codexHome(), ledger, now)
}

// printScores names each enabled provider's effective least-used score and
// what it is made of, so a pick can be followed: `ki: role execution:
// least-used codex -2 (-12 pace, +10 in flight (1)), vibe -26 (-26 pace)`.
// A provider with no reading and no penalty is "no reading".
func printScores(w io.Writer, role string, r ki.Role, in ki.PickInput) {
	parts := make([]string, 0, len(r.Providers))
	for _, p := range ki.Enabled(r.Providers) {
		l := in.Load(p)
		_, read := in.Scores[p.Agent]
		reason := l.Reason()
		if !read && l.InFlight == 0 && l.Failures == 0 {
			reason = "no reading"
		}
		parts = append(parts, fmt.Sprintf("%s %+d (%s)", p.Name(), int(l.Score), reason))
	}
	fmt.Fprintf(w, "ki: role %s: least-used %s (points ahead of pace, plus in-flight jobs and recent failures)\n", role, strings.Join(parts, ", "))
}

// delegateUsage prints each agent's subscription windows: used, how much of
// the window has passed, the points ahead of pace and the reset.
func (a *App) delegateUsage(ctx context.Context, args []string) error {
	asJSON := false
	switch {
	case len(args) == 0:
	case len(args) == 1 && args[0] == "--json":
		asJSON = true
	default:
		return fail("usage: ki delegate usage [--json]")
	}
	now := a.now()
	readings := a.usageReadings(ctx, now)
	in, err := a.loadInput(readings, now)
	if err != nil {
		return err
	}
	if asJSON {
		type agentUsage struct {
			ki.Reading
			Score *float64 `json:"score"`
			// Load is the agent's effective least-used score with in-flight jobs and recent failures.
			Load ki.Load `json:"load"`
			// LoadReason spells the load out.
			LoadReason string `json:"load_reason"`
		}
		out := make([]agentUsage, 0, len(readings))
		for _, agent := range slices.Sorted(maps.Keys(readings)) {
			u := agentUsage{Reading: readings[agent]}
			if s, ok := readings[agent].Score(now); ok {
				u.Score = &s
			}
			u.Load = in.Load(ki.Provider{Agent: agent})
			u.LoadReason = u.Load.Reason()
			out = append(out, u)
		}
		if err := json.NewEncoder(a.Stdout).Encode(out); err != nil {
			return fmt.Errorf("printing usage: %w", err)
		}
		return nil
	}
	if len(readings) == 0 {
		fmt.Fprintln(a.Stdout, "no agent reported its subscription limits yet")
		return nil
	}
	w := tabwriter.NewWriter(a.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "AGENT\tWINDOW\tUSED\tELAPSED\tAHEAD\tRESETS\tSOURCE\tEFFECTIVE")
	for _, agent := range slices.Sorted(maps.Keys(readings)) {
		r := readings[agent]
		for _, win := range r.Windows {
			ahead := "-"
			if win.ResetsAt.After(now) {
				ahead = fmt.Sprintf("%+d", int(math.Round(win.Ahead(now))))
			}
			l := in.Load(ki.Provider{Agent: agent})
			fmt.Fprintf(w, "%s\t%s\t%.0f%%\t%.0f%%\t%s\t%s\t%s\t%+d (%s)\n", agent, win.Name, win.Used, win.Elapsed(now), ahead,
				win.ResetsAt.In(now.Location()).Format("2006-01-02 15:04"), r.Source, int(l.Score), l.Reason())
		}
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("printing usage: %w", err)
	}
	return nil
}

// loadInput is what Load reads besides the readings: the ledger and the
// reservations, as a pick sees them.
func (a *App) loadInput(readings map[string]ki.Reading, now time.Time) (ki.PickInput, error) {
	ledger, err := ki.ReadLedger(filepath.Join(a.jobsDir(), ki.LedgerFile))
	if err != nil {
		return ki.PickInput{}, fmt.Errorf("reading the job ledger: %w", err)
	}
	reserved, err := ki.ReadReservations(a.jobsDir())
	if err != nil {
		return ki.PickInput{}, fmt.Errorf("reading the reservations: %w", err)
	}
	return ki.PickInput{Ledger: ledger, Reserved: reserved, Now: now, Scores: ki.Scores(readings, now)}, nil
}

// statusline is Claude Code's status line command: it keeps the session's
// rate_limits for least-used picks and prints nothing. A session without
// limits (an API key) leaves the file alone.
func (a *App) statusline(args []string) error {
	if len(args) > 0 {
		return fail("usage: ki statusline   (Claude Code runs it with the status JSON on stdin)")
	}
	in := a.Stdin
	if in == nil {
		in = os.Stdin
	}
	data, err := io.ReadAll(io.LimitReader(in, statuslineLimit))
	if err != nil {
		return fmt.Errorf("reading the status line JSON: %w", err)
	}
	r, ok := ki.ClaudeStatuslineReading(data, a.now())
	if !ok {
		return nil
	}
	out, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("encoding the limits: %w", err)
	}
	file := ki.StatuslineFile(a.jobsDir())
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return fmt.Errorf("creating %s: %w", filepath.Dir(file), err)
	}
	if err := writeFile(file, string(out)+"\n", 0o600); err != nil {
		return fmt.Errorf("writing %s: %w", file, err)
	}
	return nil
}
