package ki

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// LimitWindow is one subscription limit as an agent reports it: how much of it is
// used, how long it is and when it resets.
type LimitWindow struct {
	Name     string    `json:"name"`
	Used     float64   `json:"used"`
	LengthS  float64   `json:"length_s"`
	ResetsAt time.Time `json:"resets_at"`
}

func (w LimitWindow) length() time.Duration { return time.Duration(w.LengthS * float64(time.Second)) }

// Elapsed is the share of the window that has passed at now, in percent.
func (w LimitWindow) Elapsed(now time.Time) float64 {
	l := w.length()
	if l <= 0 {
		return 0
	}
	start := w.ResetsAt.Add(-l)
	return math.Max(0, math.Min(100, float64(now.Sub(start))*100/float64(l)))
}

// Ahead is how many points the window's use runs ahead of an even pace: used
// percent minus the percent of the window gone. 40% used half way through is
// -10; 40% used a fifth of the way is +20.
func (w LimitWindow) Ahead(now time.Time) float64 { return w.Used - w.Elapsed(now) }

// Reading is one agent's limit windows and when they were read.
type Reading struct {
	Agent   string        `json:"agent"`
	At      time.Time     `json:"at"`
	Windows []LimitWindow `json:"windows"`
	// Source says where the reading came from, for `ki delegate usage`.
	Source string `json:"source"`
}

// Score is the reading's worst window in points ahead of pace; windows past
// their reset say nothing about now and are left out. ok is false when no
// window is current.
func (r Reading) Score(now time.Time) (score float64, ok bool) {
	for _, w := range r.Windows {
		if !w.ResetsAt.After(now) || w.LengthS <= 0 {
			continue
		}
		if a := w.Ahead(now); !ok || a > score {
			score, ok = a, true
		}
	}
	return score, ok
}

// mergeReadings keeps, per window name, the newest reading of it.
func mergeReadings(agent, source string, readings ...Reading) (Reading, bool) {
	newest := map[string]struct {
		w  LimitWindow
		at time.Time
	}{}
	var at time.Time
	for _, r := range readings {
		for _, w := range r.Windows {
			if cur, ok := newest[w.Name]; !ok || r.At.After(cur.at) {
				newest[w.Name] = struct {
					w  LimitWindow
					at time.Time
				}{w, r.At}
			}
		}
		if r.At.After(at) {
			at = r.At
		}
	}
	if len(newest) == 0 {
		return Reading{}, false
	}
	out := Reading{Agent: agent, At: at, Source: source}
	for _, name := range slices.Sorted(maps.Keys(newest)) {
		out.Windows = append(out.Windows, newest[name].w)
	}
	return out, true
}

// claudeWindowLength is the length of a Claude Code window by its name.
func claudeWindowLength(name string) time.Duration {
	switch {
	case name == "five_hour":
		return 5 * time.Hour
	case strings.HasPrefix(name, "seven_day"):
		return 7 * 24 * time.Hour
	}
	return 0
}

// epochOrTime reads a reset time given as epoch seconds (number or digits) or RFC 3339.
func epochOrTime(v any) time.Time {
	switch t := v.(type) {
	case float64:
		return time.Unix(int64(t), 0).UTC()
	case string:
		if n, err := strconv.ParseInt(t, 10, 64); err == nil {
			return time.Unix(n, 0).UTC()
		}
		if p, err := time.Parse(time.RFC3339, t); err == nil {
			return p.UTC()
		}
	}
	return time.Time{}
}

// claudeStreamLimits reads the last rate_limit_event of a Claude Code stream:
// unifiedWindows maps a window name to its utilization (0 to 1) and reset.
func claudeStreamLimits(stdout []byte) []LimitWindow {
	var last []LimitWindow
	sc := bufio.NewScanner(bytes.NewReader(stdout))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.Contains(line, []byte(`"rate_limit_event"`)) {
			continue
		}
		var e struct {
			Type string `json:"type"`
			Info struct {
				Windows map[string]struct {
					Utilization float64 `json:"utilization"`
					ResetsAt    any     `json:"resetsAt"`
				} `json:"unifiedWindows"`
			} `json:"rate_limit_info"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "rate_limit_event" {
			continue
		}
		var ws []LimitWindow
		for _, name := range slices.Sorted(maps.Keys(e.Info.Windows)) {
			w := e.Info.Windows[name]
			if l := claudeWindowLength(name); l > 0 {
				ws = append(ws, LimitWindow{Name: name, Used: w.Utilization * 100, LengthS: l.Seconds(), ResetsAt: epochOrTime(w.ResetsAt)})
			}
		}
		if len(ws) > 0 {
			last = ws
		}
	}
	return last
}

// StatuslineFile is where `ki statusline` keeps the newest Claude Code limits.
func StatuslineFile(jobsDir string) string { return filepath.Join(jobsDir, "limits", "claude.json") }

// ClaudeStatuslineReading is the reading in the status line JSON Claude Code
// pipes to its status line command: rate_limits.<name>.used_percentage and
// resets_at. ok is false when the JSON has no limits (an API-key session).
func ClaudeStatuslineReading(data []byte, now time.Time) (Reading, bool) {
	var in struct {
		RateLimits map[string]struct {
			Used     *float64 `json:"used_percentage"`
			ResetsAt any      `json:"resets_at"`
		} `json:"rate_limits"`
	}
	if json.Unmarshal(data, &in) != nil {
		return Reading{}, false
	}
	r := Reading{Agent: "claude", At: now.UTC(), Source: "status line"}
	for _, name := range slices.Sorted(maps.Keys(in.RateLimits)) {
		w := in.RateLimits[name]
		reset, l := epochOrTime(w.ResetsAt), claudeWindowLength(name)
		if w.Used == nil || reset.IsZero() || l == 0 {
			continue
		}
		r.Windows = append(r.Windows, LimitWindow{Name: name, Used: *w.Used, LengthS: l.Seconds(), ResetsAt: reset})
	}
	return r, len(r.Windows) > 0
}

// ClaudeReading merges the limits the latest Claude jobs recorded with the
// status line's, newest per window.
func ClaudeReading(jobsDir string, ledger []Result) (Reading, bool) {
	var readings []Reading
	for i := len(ledger) - 1; i >= 0; i-- {
		if r := ledger[i]; r.Provider == "claude" && len(r.Limits) > 0 {
			readings = append(readings, Reading{At: r.Started.Add(time.Duration(r.DurationS * float64(time.Second))), Windows: r.Limits})
			break
		}
	}
	if data, err := os.ReadFile(StatuslineFile(jobsDir)); err == nil { // #nosec G304 -- ki's own jobs folder
		var r Reading
		if json.Unmarshal(data, &r) == nil {
			readings = append(readings, r)
		}
	}
	source := "jobs and status line"
	return mergeReadings("claude", source, readings...)
}

// codexSessionLimits reads the last rate_limits of one Codex session log:
// primary (5 hours) and secondary (a week), used_percent and resets_at.
func codexSessionLimits(path string) (Reading, bool) {
	data, err := os.ReadFile(path) // #nosec G304 -- a file under the user's Codex home
	if err != nil {
		return Reading{}, false
	}
	lines := bytes.Split(data, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		if !bytes.Contains(lines[i], []byte(`"rate_limits"`)) {
			continue
		}
		var e struct {
			Timestamp time.Time `json:"timestamp"`
			Payload   struct {
				RateLimits *struct {
					Primary   *codexWindow `json:"primary"`
					Secondary *codexWindow `json:"secondary"`
				} `json:"rate_limits"`
			} `json:"payload"`
		}
		if json.Unmarshal(lines[i], &e) != nil || e.Payload.RateLimits == nil {
			continue
		}
		r := Reading{Agent: "codex", At: e.Timestamp, Source: filepath.Base(path)}
		for _, w := range []struct {
			name string
			w    *codexWindow
		}{{"five_hour", e.Payload.RateLimits.Primary}, {"weekly", e.Payload.RateLimits.Secondary}} {
			if w.w != nil && w.w.WindowMinutes > 0 && w.w.ResetsAt > 0 {
				r.Windows = append(r.Windows, LimitWindow{Name: w.name, Used: w.w.UsedPercent, LengthS: float64(w.w.WindowMinutes) * 60, ResetsAt: time.Unix(w.w.ResetsAt, 0).UTC()})
			}
		}
		if len(r.Windows) > 0 {
			return r, true
		}
	}
	return Reading{}, false
}

type codexWindow struct {
	UsedPercent   float64 `json:"used_percent"`
	WindowMinutes int     `json:"window_minutes"`
	ResetsAt      int64   `json:"resets_at"`
}

// CodexReading is the newest rate_limits among the latest session logs under
// codexHome/sessions (YYYY/MM/DD/*.jsonl). A session that has not finished a
// turn yet has none, so a few logs are tried, newest first.
func CodexReading(codexHome string, now time.Time) (Reading, bool) {
	var files []string
	for d := 0; d < 8 && len(files) < 5; d++ {
		day := now.AddDate(0, 0, -d)
		dir := filepath.Join(codexHome, "sessions", day.Format("2006"), day.Format("01"), day.Format("02"))
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		var names []string
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".jsonl") {
				names = append(names, e.Name())
			}
		}
		// rollout-<RFC 3339 start>-<id>.jsonl sorts by start time.
		slices.Sort(names)
		for i := len(names) - 1; i >= 0 && len(files) < 5; i-- {
			files = append(files, filepath.Join(dir, names[i]))
		}
	}
	var readings []Reading
	for _, f := range files {
		if r, ok := codexSessionLimits(f); ok {
			readings = append(readings, r)
		}
	}
	if len(readings) == 0 {
		return Reading{}, false
	}
	// The newest reading, not the newest file: a long session may have read last.
	newest := readings[0]
	for _, r := range readings[1:] {
		if r.At.After(newest.At) {
			newest = r
		}
	}
	return newest, true
}

// vibeBudgetScript asks Mistral's billing API for the Vibe Code budget with
// Vibe's own client and login (vibe 3.1), printing the JSON of the budget or
// nothing. It is run by Vibe's Python, so no key passes through ki.
const vibeBudgetScript = `import asyncio, json
from vibe.app_server._billing import HttpBillingGateway
from vibe.core.platform_auth._api_key import ApiKeyPlatformCredentialProvider
async def main():
    r = await HttpBillingGateway().read(api_base="https://api.mistral.ai/v1", credentials=ApiKeyPlatformCredentialProvider("MISTRAL_API_KEY"))
    b = r.budget.vibe_budget if r.budget else None
    if b is not None and b.reset_at:
        print(json.dumps({"used": b.usage_percentage, "reset_at": b.reset_at}))
asyncio.run(main())
`

// VibeCacheTTL is how long a Vibe budget reading is reused before Mistral is asked again.
const VibeCacheTTL = 10 * time.Minute

// vibeCacheFile holds the last Vibe budget reading.
func vibeCacheFile(jobsDir string) string { return filepath.Join(jobsDir, "limits", "vibe.json") }

// VibeReading is the Vibe Code monthly budget: from the cache while it is
// younger than VibeCacheTTL, else from Mistral through Vibe's Python. Any
// failure (no vibe, a Vibe that moved its module, no network) is no reading.
func VibeReading(ctx context.Context, jobsDir string, now time.Time) (Reading, bool) {
	file := vibeCacheFile(jobsDir)
	if data, err := os.ReadFile(file); err == nil { // #nosec G304 -- ki's own jobs folder
		var r Reading
		if json.Unmarshal(data, &r) == nil && now.Sub(r.At) < VibeCacheTTL {
			return r, true
		}
	}
	python, err := vibePython()
	if err != nil {
		return Reading{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, "-I", "-c", vibeBudgetScript) // #nosec G204 -- vibe's own interpreter and a fixed script
	cmd.Dir = os.TempDir()
	out, err := cmd.Output()
	if err != nil {
		return Reading{}, false
	}
	r, ok := parseVibeBudget(out, now)
	if !ok {
		return Reading{}, false
	}
	if data, err := json.Marshal(r); err == nil {
		_ = os.MkdirAll(filepath.Dir(file), 0o700)
		_ = os.WriteFile(file, data, 0o600) // a cache: a failed write only costs the next pick a call
	}
	return r, true
}

// parseVibeBudget reads the script's line: the month's use and when it resets.
// The window is the calendar month before the reset.
func parseVibeBudget(out []byte, now time.Time) (Reading, bool) {
	var b struct {
		Used    float64 `json:"used"`
		ResetAt string  `json:"reset_at"`
	}
	if json.Unmarshal(bytes.TrimSpace(out), &b) != nil {
		return Reading{}, false
	}
	reset, err := time.Parse(time.RFC3339, b.ResetAt)
	if err != nil {
		return Reading{}, false
	}
	length := reset.Sub(reset.AddDate(0, -1, 0))
	return Reading{Agent: "vibe", At: now.UTC(), Source: "Mistral billing", Windows: []LimitWindow{
		{Name: "monthly", Used: b.Used, LengthS: length.Seconds(), ResetsAt: reset.UTC()},
	}}, true
}

// vibePython is the interpreter on the first line of the vibe script on PATH.
func vibePython() (string, error) {
	bin, err := exec.LookPath("vibe")
	if err != nil {
		return "", fmt.Errorf("finding vibe: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(bin); err == nil {
		bin = resolved
	}
	f, err := os.Open(bin) // #nosec G304 -- the vibe executable on PATH
	if err != nil {
		return "", fmt.Errorf("reading vibe: %w", err)
	}
	defer func() { _ = f.Close() }()
	line, err := bufio.NewReader(f).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("reading vibe: %w", err)
	}
	python, ok := strings.CutPrefix(strings.TrimSpace(line), "#!")
	if !ok || !filepath.IsAbs(python) || strings.Contains(python, " ") {
		return "", errors.New("vibe is not a Python script with an absolute interpreter")
	}
	return python, nil
}

// UsageReadings reads every agent ki can: Claude from its jobs and the status
// line, Codex from its session logs, Vibe from Mistral. An agent without a
// reading is missing from the map.
func UsageReadings(ctx context.Context, jobsDir, codexHome string, ledger []Result, now time.Time) map[string]Reading {
	out := map[string]Reading{}
	if r, ok := ClaudeReading(jobsDir, ledger); ok {
		out["claude"] = r
	}
	if r, ok := CodexReading(codexHome, now); ok {
		out["codex"] = r
	}
	if r, ok := VibeReading(ctx, jobsDir, now); ok {
		out["vibe"] = r
	}
	return out
}

// Scores is each agent's points ahead of pace; an agent with no current
// window is left out and counts as on pace (0).
func Scores(readings map[string]Reading, now time.Time) map[string]float64 {
	out := map[string]float64{}
	for agent, r := range readings {
		if s, ok := r.Score(now); ok {
			out[agent] = s
		}
	}
	return out
}
