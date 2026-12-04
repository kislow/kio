package ki

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

var usageNow = time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)

func near(a, b float64) bool { return math.Abs(a-b) < 0.01 }

func TestLimitWindowPace(t *testing.T) {
	t.Parallel()
	week := (7 * 24 * time.Hour).Seconds()
	tests := []struct {
		name          string
		w             LimitWindow
		elapsed, ahea float64
	}{
		{"half way, 40% used, is under pace", LimitWindow{Used: 40, LengthS: week, ResetsAt: usageNow.Add(84 * time.Hour)}, 50, -10},
		{"a fifth of the way, 40% used, is over", LimitWindow{Used: 40, LengthS: week, ResetsAt: usageNow.Add(time.Duration(0.8 * float64(7*24*time.Hour)))}, 20, 20},
		{"just reset", LimitWindow{Used: 0, LengthS: week, ResetsAt: usageNow.Add(7 * 24 * time.Hour)}, 0, 0},
		{"no length", LimitWindow{Used: 10, ResetsAt: usageNow.Add(time.Hour)}, 0, 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if e, a := tt.w.Elapsed(usageNow), tt.w.Ahead(usageNow); !near(e, tt.elapsed) || !near(a, tt.ahea) {
				t.Errorf("elapsed %v ahead %v, want %v %v", e, a, tt.elapsed, tt.ahea)
			}
		})
	}
}

func TestReadingScoreIsTheWorstCurrentWindow(t *testing.T) {
	t.Parallel()
	r := Reading{Windows: []LimitWindow{
		{Name: "five_hour", Used: 90, LengthS: (5 * time.Hour).Seconds(), ResetsAt: usageNow.Add(-time.Minute)}, // reset: says nothing now
		{Name: "weekly", Used: 27, LengthS: (7 * 24 * time.Hour).Seconds(), ResetsAt: usageNow.Add(84 * time.Hour)},
		{Name: "seven_day", Used: 70, LengthS: (7 * 24 * time.Hour).Seconds(), ResetsAt: usageNow.Add(84 * time.Hour)},
	}}
	if s, ok := r.Score(usageNow); !ok || !near(s, 20) {
		t.Errorf("score %v %v, want +20 from the 70%% window half way", s, ok)
	}
	if _, ok := (Reading{Windows: r.Windows[:1]}).Score(usageNow); ok {
		t.Error("a reading with only a window past its reset has no score")
	}
	scores := Scores(map[string]Reading{"codex": r, "vibe": {Windows: r.Windows[:1]}}, usageNow)
	if len(scores) != 1 || !near(scores["codex"], 20) {
		t.Errorf("Scores = %v", scores)
	}
}

func TestClaudeStreamLimits(t *testing.T) {
	t.Parallel()
	// The event as Claude Code 2.1 prints it in a headless stream (2026-11-15).
	stream := `{"type":"system","subtype":"init"}
{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1795273200,"rateLimitType":"seven_day","overageStatus":"rejected","isUsingOverage":false,"unifiedWindows":{"seven_day":{"utilization":0.02,"resetsAt":1795273200,"status":"allowed"}}},"session_id":"6b8c"}
{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"five_hour":{"utilization":0.31,"resetsAt":1794760000},"seven_day":{"utilization":0.03,"resetsAt":1795273200},"overage":{"utilization":0}}}}
{"type":"result","result":"DONE: x"}`
	got := claudeStreamLimits([]byte(stream))
	want := []LimitWindow{
		{Name: "five_hour", Used: 31, LengthS: (5 * time.Hour).Seconds(), ResetsAt: time.Unix(1794760000, 0).UTC()},
		{Name: "seven_day", Used: 3, LengthS: (7 * 24 * time.Hour).Seconds(), ResetsAt: time.Unix(1795273200, 0).UTC()},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("limits %+v\nwant %+v", got, want)
	}
	if o := ParseOutput("claude", ModeAuto, []byte(stream), ""); !reflect.DeepEqual(o.Limits, want) {
		t.Errorf("ParseOutput limits %+v", o.Limits)
	}
	if o := ParseOutput("cursor-agent", ModeAuto, []byte(stream), ""); o.Limits != nil {
		t.Error("only Claude's stream carries its subscription limits")
	}
}

func TestClaudeStatuslineReading(t *testing.T) {
	t.Parallel()
	r, ok := ClaudeStatuslineReading([]byte(`{"model":{"id":"x"},"rate_limits":{"five_hour":{"used_percentage":40,"resets_at":1794760000},"seven_day":{"used_percentage":12.5,"resets_at":"2026-11-20T09:00:00Z"},"odd":{"used_percentage":1}}}`), usageNow)
	if !ok || r.Agent != "claude" || len(r.Windows) != 2 || r.Windows[0].Name != "five_hour" || r.Windows[1].Used != 12.5 ||
		!r.Windows[1].ResetsAt.Equal(time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("reading %+v %v", r, ok)
	}
	if _, ok := ClaudeStatuslineReading([]byte(`{"model":{"id":"x"}}`), usageNow); ok {
		t.Error("an API-key session has no limits")
	}
	if _, ok := ClaudeStatuslineReading([]byte(`not json`), usageNow); ok {
		t.Error("text that is not JSON is no reading")
	}
}

func TestClaudeReadingTakesTheNewestPerWindow(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	reset := usageNow.Add(48 * time.Hour)
	ledger := []Result{
		{Provider: "claude", Started: usageNow.Add(-3 * time.Hour), Limits: []LimitWindow{{Name: "seven_day", Used: 2, LengthS: 604800, ResetsAt: reset}}},
		{Provider: "codex", Started: usageNow.Add(-time.Hour)},
	}
	if r, ok := ClaudeReading(dir, ledger); !ok || r.Windows[0].Used != 2 {
		t.Fatalf("from the ledger: %+v %v", r, ok)
	}
	line := Reading{Agent: "claude", At: usageNow.Add(-time.Hour), Windows: []LimitWindow{
		{Name: "five_hour", Used: 50, LengthS: 18000, ResetsAt: usageNow.Add(time.Hour)},
		{Name: "seven_day", Used: 9, LengthS: 604800, ResetsAt: reset},
	}}
	data, _ := json.Marshal(line)
	if err := os.MkdirAll(filepath.Dir(StatuslineFile(dir)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(StatuslineFile(dir), data, 0o600); err != nil {
		t.Fatal(err)
	}
	r, ok := ClaudeReading(dir, ledger)
	if !ok || len(r.Windows) != 2 || r.Windows[0].Name != "five_hour" || r.Windows[1].Used != 9 {
		t.Fatalf("merged: %+v", r)
	}
	if _, ok := ClaudeReading(t.TempDir(), nil); ok {
		t.Error("no jobs and no status line is no reading")
	}
}

func writeCodexSession(t *testing.T, home string, day time.Time, name, content string) {
	t.Helper()
	dir := filepath.Join(home, "sessions", day.Format("2006"), day.Format("01"), day.Format("02"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCodexReading(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	// The token_count event as codex 0.x writes it (2026-11-15), and a newer session with no turn yet.
	older := `{"timestamp":"2026-11-14T09:00:00Z","type":"event_msg","payload":{"type":"token_count","rate_limits":{"limit_id":"codex","primary":{"used_percent":10.0,"window_minutes":300,"resets_at":1794753493},"secondary":{"used_percent":20.0,"window_minutes":10080,"resets_at":1795050999},"plan_type":"team"}}}
{"timestamp":"2026-11-14T09:30:00Z","type":"event_msg","payload":{"type":"token_count","rate_limits":{"limit_id":"codex","primary":{"used_percent":0.0,"window_minutes":300,"resets_at":1794753493},"secondary":{"used_percent":27.0,"window_minutes":10080,"resets_at":1795050999},"plan_type":"team"}}}
`
	writeCodexSession(t, home, usageNow.AddDate(0, 0, -1), "rollout-2026-11-14T09-00-00-a.jsonl", older)
	writeCodexSession(t, home, usageNow, "rollout-2026-11-15T11-00-00-b.jsonl", `{"timestamp":"2026-11-15T11:00:00Z","type":"session_meta","payload":{}}`+"\n")
	r, ok := CodexReading(home, usageNow)
	want := []LimitWindow{
		{Name: "five_hour", Used: 0, LengthS: 18000, ResetsAt: time.Unix(1794753493, 0).UTC()},
		{Name: "weekly", Used: 27, LengthS: 604800, ResetsAt: time.Unix(1795050999, 0).UTC()},
	}
	if !ok || r.Agent != "codex" || !reflect.DeepEqual(r.Windows, want) {
		t.Fatalf("reading %+v %v", r, ok)
	}
	if _, ok := CodexReading(t.TempDir(), usageNow); ok {
		t.Error("no sessions is no reading")
	}
}

func TestParseVibeBudget(t *testing.T) {
	t.Parallel()
	r, ok := parseVibeBudget([]byte(`{"used": 21.754, "reset_at": "2026-12-01T00:00:00Z"}`+"\n"), usageNow)
	if !ok || len(r.Windows) != 1 {
		t.Fatalf("reading %+v %v", r, ok)
	}
	w := r.Windows[0]
	// November: 30 days, half gone on the 15th at noon.
	if w.Name != "monthly" || w.LengthS != (30*24*time.Hour).Seconds() || !near(w.Elapsed(usageNow), 48.33) || !near(w.Ahead(usageNow), 21.754-48.33) {
		t.Errorf("window %+v elapsed %v", w, w.Elapsed(usageNow))
	}
	for _, bad := range []string{"", "nope", `{"used": 1, "reset_at": "soon"}`} {
		if _, ok := parseVibeBudget([]byte(bad), usageNow); ok {
			t.Errorf("%q gave a reading", bad)
		}
	}
}

func TestVibeReadingUsesAFreshCache(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cached := Reading{Agent: "vibe", At: usageNow.Add(-time.Minute), Source: "Mistral billing", Windows: []LimitWindow{{Name: "monthly", Used: 5, LengthS: 2592000, ResetsAt: usageNow.Add(24 * time.Hour)}}}
	data, _ := json.Marshal(cached)
	if err := os.MkdirAll(filepath.Dir(vibeCacheFile(dir)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vibeCacheFile(dir), data, 0o600); err != nil {
		t.Fatal(err)
	}
	r, ok := VibeReading(t.Context(), dir, usageNow)
	if !ok || r.Windows[0].Used != 5 {
		t.Fatalf("cached reading %+v %v", r, ok)
	}
}
