package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kislow/kio/internal/ki"
)

// readingsAt is a fake of what the agents report: points ahead of pace by agent,
// as a single window that is half gone.
func readingsAt(now time.Time, used map[string]float64) func(context.Context, []ki.Result) map[string]ki.Reading {
	return func(context.Context, []ki.Result) map[string]ki.Reading {
		out := map[string]ki.Reading{}
		for agent, u := range used {
			out[agent] = ki.Reading{Agent: agent, At: now, Source: "test", Windows: []ki.LimitWindow{
				{Name: "weekly", Used: u, LengthS: (7 * 24 * time.Hour).Seconds(), ResetsAt: now.Add(84 * time.Hour)},
			}}
		}
		return out
	}
}

func TestDelegateLeastUsedPicksTheProviderFurthestUnderPace(t *testing.T) {
	d := newDelegateEnv(t)
	write(t, filepath.Join(d.vars["KI_CONFIG_DIR"], "machine.yaml"),
		"identities: [work]\nroles:\n  execution:\n    strategy: least-used\n    providers: [claude:sonnet, codex, {agent: vibe, enabled: false}]\n")
	// Half way through the week: claude at 70% is 20 ahead, codex at 30% is 20 under.
	d.app.Readings = readingsAt(time.Now(), map[string]float64{"claude": 70, "codex": 30})
	d.worker["RESULT"], d.vars["LAST"] = codexEvents, "DONE: codex ran"
	if err := d.delegate("--role", "execution", "--task", "t", "--force", "--json"); err != nil {
		t.Fatal(err)
	}
	if r := d.result(t); r.Provider != "codex" || r.Role != "execution" {
		t.Fatalf("picked %+v", r)
	}
	if s := d.app.Stderr.(*bytes.Buffer).String(); !strings.Contains(s, "ki: role execution: least-used claude:sonnet +20 (+20 pace), codex -20 (-20 pace) (points ahead of pace, plus in-flight jobs and recent failures)") {
		t.Fatalf("stderr %s", s)
	}
}

func TestDelegateRecordsClaudeLimitsFromItsStream(t *testing.T) {
	d := newDelegateEnv(t)
	d.worker["RESULT"] = `{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"seven_day":{"utilization":0.02,"resetsAt":1795273200}}}}
` + claudeDone
	if err := d.delegate("--agent", "claude", "--task", "t", "--force", "--json"); err != nil {
		t.Fatal(err)
	}
	r := d.result(t)
	if len(r.Limits) != 1 || r.Limits[0].Name != "seven_day" || r.Limits[0].Used != 2 {
		t.Fatalf("limits %+v", r.Limits)
	}
	jobs, err := ki.ReadLedger(filepath.Join(d.vars["KI_CONFIG_DIR"], "jobs", ki.LedgerFile))
	if err != nil || len(jobs) != 1 || len(jobs[0].Limits) != 1 {
		t.Fatalf("ledger %+v %v", jobs, err)
	}
}

func TestStatuslineKeepsClaudeLimits(t *testing.T) {
	e := newEnv(t, "")
	e.app.Stdin = strings.NewReader(`{"rate_limits":{"five_hour":{"used_percentage":40,"resets_at":1794760000}}}`)
	if err := e.app.Run(context.Background(), []string{"statusline"}); err != nil {
		t.Fatal(err)
	}
	if e.out.Len() != 0 {
		t.Errorf("the status line prints nothing: %q", e.out.String())
	}
	data, err := os.ReadFile(ki.StatuslineFile(filepath.Join(e.vars["KI_CONFIG_DIR"], "jobs")))
	if err != nil {
		t.Fatal(err)
	}
	var r ki.Reading
	if err := json.Unmarshal(data, &r); err != nil || r.Agent != "claude" || len(r.Windows) != 1 || r.Windows[0].Used != 40 {
		t.Fatalf("file %s: %+v %v", data, r, err)
	}
	// A session without limits (an API key) leaves the last reading alone.
	e.app.Stdin = strings.NewReader(`{"model":{"id":"x"}}`)
	if err := e.app.Run(context.Background(), []string{"statusline"}); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(ki.StatuslineFile(filepath.Join(e.vars["KI_CONFIG_DIR"], "jobs"))); !bytes.Equal(again, data) {
		t.Error("a session without limits overwrote the reading")
	}
	if err := e.app.Run(context.Background(), []string{"statusline", "x"}); !isUserError(err) {
		t.Errorf("an argument: %v", err)
	}
}

func TestDelegateUsageShowsEachWindow(t *testing.T) {
	e := newEnv(t, "")
	e.app.Readings = readingsAt(time.Now(), map[string]float64{"codex": 30})
	if err := e.app.Run(context.Background(), []string{"delegate", "usage"}); err != nil {
		t.Fatal(err)
	}
	if out := e.out.String(); !strings.Contains(out, "AGENT") || !strings.Contains(out, "codex") || !strings.Contains(out, "weekly") || !strings.Contains(out, "-20") {
		t.Fatalf("usage:\n%s", out)
	}
	e.out.Reset()
	if err := e.app.Run(context.Background(), []string{"delegate", "usage", "--json"}); err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Agent string   `json:"agent"`
		Score *float64 `json:"score"`
	}
	if err := json.Unmarshal(e.out.Bytes(), &rows); err != nil || len(rows) != 1 || rows[0].Agent != "codex" || rows[0].Score == nil || *rows[0].Score > -19 {
		t.Fatalf("json %s: %+v %v", e.out.String(), rows, err)
	}
	e.out.Reset()
	e.app.Readings = readingsAt(time.Now(), nil)
	if err := e.app.Run(context.Background(), []string{"delegate", "usage"}); err != nil || !strings.Contains(e.out.String(), "no agent reported") {
		t.Fatalf("empty: %v %s", err, e.out.String())
	}
}
