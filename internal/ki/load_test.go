package ki

import (
	"context"
	"math"
	"sync"
	"testing"
	"time"
)

func leastUsed(agents ...string) Role {
	r := Role{Strategy: StrategyLeastUsed}
	for _, a := range agents {
		r.Providers = append(r.Providers, Provider{Agent: a, Weight: 1})
	}
	return r
}

func TestLoad(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	ended := func(agent, status string, ago time.Duration) Result {
		return Result{ID: agent + status + ago.String(), Provider: agent, Status: status, Started: now.Add(-ago)}
	}
	reserved := func(agent string, ago time.Duration) Reservation {
		return Reservation{ID: "r-" + agent + ago.String(), Role: "execution", Provider: agent, At: now.Add(-ago)}
	}
	tests := []struct {
		name      string
		scores    map[string]float64
		ledger    []Result
		reserved  []Reservation
		want      float64
		wantReas  string
		wantInFly int
		wantFail  int
	}{
		{name: "nothing", want: 0, wantReas: "on pace"},
		{name: "pace only", scores: map[string]float64{"codex": -12}, want: -12, wantReas: "-12 pace"},
		{name: "one in flight", reserved: []Reservation{reserved("codex", time.Minute)}, want: 10, wantReas: "+10 in flight (1)", wantInFly: 1},
		{
			name:   "three in flight and pace",
			scores: map[string]float64{"codex": 5},
			reserved: []Reservation{
				reserved("codex", time.Minute), reserved("codex", 2*time.Minute), reserved("codex", 3*time.Minute),
			},
			want: 35, wantReas: "+5 pace, +30 in flight (3)", wantInFly: 3,
		},
		{name: "other agent's reservation ignored", reserved: []Reservation{reserved("claude", time.Minute)}, want: 0, wantReas: "on pace"},
		{name: "stale reservation ignored", reserved: []Reservation{reserved("codex", InFlightMax+time.Minute)}, want: 0, wantReas: "on pace"},
		{
			name:     "recorded reservation counted once",
			ledger:   []Result{{ID: "r-codex1m0s", Provider: "codex", Status: JobDone, Started: now.Add(-time.Minute)}},
			reserved: []Reservation{reserved("codex", time.Minute)},
			want:     0, wantReas: "on pace",
		},
		{name: "fresh failure", ledger: []Result{ended("codex", JobFailed, 0)}, want: 15, wantReas: "+15 recent failures (1)", wantFail: 1},
		{name: "failure one half-life ago", ledger: []Result{ended("codex", JobFailed, FailureHalfLife)}, want: 8, wantReas: "+8 recent failures (1)", wantFail: 1},
		{name: "launch failure counts", ledger: []Result{ended("codex", JobLaunchFailed, 0)}, want: 15, wantReas: "+15 recent failures (1)", wantFail: 1},
		{name: "failure outside the window", ledger: []Result{ended("codex", JobFailed, FailureWindow+time.Minute)}, want: 0, wantReas: "on pace"},
		{name: "success after failure resets", ledger: []Result{ended("codex", JobFailed, 20*time.Minute), ended("codex", JobPR, 10*time.Minute)}, want: 0, wantReas: "on pace"},
		{name: "failure after success counts", ledger: []Result{ended("codex", JobDone, 20*time.Minute), ended("codex", JobFailed, 0)}, want: 15, wantReas: "+15 recent failures (1)", wantFail: 1},
		{name: "blocked is not a failure", ledger: []Result{ended("codex", JobBlocked, 0)}, want: 0, wantReas: "on pace"},
		{
			name: "penalty is capped",
			ledger: []Result{
				ended("codex", JobFailed, 0), ended("codex", JobFailed, 0), ended("codex", JobFailed, 0),
				ended("codex", JobFailed, 0), ended("codex", JobFailed, 0),
			},
			want: FailureCap, wantReas: "+45 recent failures (5)", wantFail: 5,
		},
		{name: "other agent's failure ignored", ledger: []Result{ended("claude", JobFailed, 0)}, want: 0, wantReas: "on pace"},
		{
			name:     "all three",
			scores:   map[string]float64{"codex": -10},
			ledger:   []Result{ended("codex", JobFailed, 0)},
			reserved: []Reservation{reserved("codex", time.Minute)},
			want:     15, wantReas: "-10 pace, +10 in flight (1), +15 recent failures (1)", wantInFly: 1, wantFail: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := PickInput{Now: now, Scores: tt.scores, Ledger: tt.ledger, Reserved: tt.reserved}
			l := in.Load(Provider{Agent: "codex"})
			if l.Score != tt.want || l.Reason() != tt.wantReas || l.InFlight != tt.wantInFly || l.Failures != tt.wantFail {
				t.Errorf("load %+v reason %q, want score %v reason %q in-flight %d failures %d", l, l.Reason(), tt.want, tt.wantReas, tt.wantInFly, tt.wantFail)
			}
			if math.IsNaN(l.Score) {
				t.Errorf("score is NaN")
			}
		})
	}
}

func TestCandidatesLeastUsedPenalties(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	all := func(string) bool { return true }
	role := leastUsed("claude", "codex", "vibe")
	failed := func(agent string, ago time.Duration) Result {
		return Result{ID: "f-" + agent, Provider: agent, Role: "execution", Status: JobFailed, Started: now.Add(-ago)}
	}
	quota := func(agent string, until time.Time) Result {
		return Result{ID: "q-" + agent, Provider: agent, Role: "execution", Status: JobQuota, Started: now.Add(-time.Minute), QuotaUntil: &until}
	}
	tests := []struct {
		name        string
		scores      map[string]float64
		ledger      []Result
		reserved    []Reservation
		wantFirst   string
		wantSkipped []string
	}{
		{name: "lowest pace first", scores: map[string]float64{"claude": 0, "codex": -20, "vibe": -5}, wantFirst: "codex"},
		{
			name: "in-flight job moves the pick on", scores: map[string]float64{"codex": -8, "claude": -5, "vibe": 0},
			reserved: []Reservation{{ID: "r1", Role: "execution", Provider: "codex", At: now}}, wantFirst: "claude",
		},
		{
			name: "recent failure moves the pick on", scores: map[string]float64{"codex": -8, "claude": -5, "vibe": 0},
			ledger: []Result{failed("codex", time.Minute)}, wantFirst: "claude",
		},
		{
			name: "old failure decays away", scores: map[string]float64{"codex": -8, "claude": -5, "vibe": 0},
			ledger: []Result{failed("codex", 3*time.Hour)}, wantFirst: "codex",
		},
		{
			name: "quota skips until reset", scores: map[string]float64{"codex": -50, "claude": -5, "vibe": 0},
			ledger: []Result{quota("codex", now.Add(2*time.Hour))}, wantFirst: "claude", wantSkipped: []string{"codex"},
		},
		{
			name: "quota back after reset", scores: map[string]float64{"codex": -50, "claude": -5, "vibe": 0},
			ledger: []Result{quota("codex", now.Add(-time.Minute))}, wantFirst: "codex",
		},
		{
			name: "launch failure trips the breaker", scores: map[string]float64{"codex": -50, "claude": -5, "vibe": 0},
			ledger: []Result{{ID: "l1", Provider: "codex", Role: "execution", Status: JobLaunchFailed, Started: now.Add(-time.Minute)}}, wantFirst: "claude", wantSkipped: []string{"codex"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			try, skipped := Candidates(PickInput{Role: "execution", R: role, Ledger: tt.ledger, Reserved: tt.reserved, Now: now, Installed: all, Scores: tt.scores})
			if len(try) == 0 || try[0].Agent != tt.wantFirst {
				t.Fatalf("try %v, want %s first", try, tt.wantFirst)
			}
			if len(skipped) != len(tt.wantSkipped) {
				t.Fatalf("skipped %v, want %v", skipped, tt.wantSkipped)
			}
			for i, s := range skipped {
				if s.Provider.Agent != tt.wantSkipped[i] {
					t.Errorf("skipped %v, want %v", skipped, tt.wantSkipped)
				}
			}
		})
	}
}

// A burst of launches reads the same usage readings, which do not move until
// a job has run: only the reservations tell the picks apart.
func TestPickAndReserveLeastUsedBurstSpreads(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		agents []string
		scores map[string]float64
		picks  int
		check  func(t *testing.T, got map[string]int)
	}{
		{"even scores, 3 providers, 9 picks", []string{"a", "b", "c"}, nil, 9, func(t *testing.T, got map[string]int) {
			if got["a"] != 3 || got["b"] != 3 || got["c"] != 3 {
				t.Errorf("distribution %v, want 3 each", got)
			}
		}},
		{"even scores, 2 providers, 8 picks", []string{"a", "b"}, nil, 8, func(t *testing.T, got map[string]int) {
			if got["a"] != 4 || got["b"] != 4 {
				t.Errorf("distribution %v, want 4 each", got)
			}
		}},
		{"one far ahead gets none until the rest catch up", []string{"a", "b", "c"}, map[string]float64{"a": 40}, 6, func(t *testing.T, got map[string]int) {
			if got["a"] != 0 || got["b"] != 3 || got["c"] != 3 {
				t.Errorf("distribution %v, want b and c 3 each", got)
			}
		}},
		{"one far under takes the first picks only", []string{"a", "b", "c"}, map[string]float64{"a": -20}, 6, func(t *testing.T, got map[string]int) {
			if got["a"] < 2 || got["a"] > 4 || got["b"] < 1 || got["c"] < 1 {
				t.Errorf("distribution %v, want a ahead and the rest used", got)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			var (
				mu   sync.Mutex
				wg   sync.WaitGroup
				got  = map[string]int{}
				fail []error
			)
			for i := 0; i < tt.picks; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					in := pickInput(leastUsed(tt.agents...))
					in.Scores = tt.scores
					try, _, err := PickAndReserve(context.Background(), dir, in, NewJobID(time.Now()), 30*time.Second)
					mu.Lock()
					defer mu.Unlock()
					if err != nil || len(try) == 0 {
						fail = append(fail, err)
						return
					}
					got[try[0].Agent]++
				}()
			}
			wg.Wait()
			if len(fail) > 0 {
				t.Fatalf("picks failed: %v", fail)
			}
			tt.check(t, got)
		})
	}
}

func TestPickAndReserveLeastUsedAvoidsFailingProvider(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Now()
	if err := AppendLedger(dir+"/"+LedgerFile, Result{ID: "j-20261115-120000-aaaa", Provider: "a", Role: "execution", Status: JobFailed, Started: now.Add(-time.Minute), DurationS: 30}); err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for i := 0; i < 4; i++ {
		try, _, err := PickAndReserve(context.Background(), dir, pickInput(leastUsed("a", "b")), NewJobID(now), time.Second)
		if err != nil || len(try) == 0 {
			t.Fatalf("pick: %v %v", try, err)
		}
		got[try[0].Agent]++
	}
	// a carries a fresh failure (about +14), so b takes the first picks.
	if got["b"] <= got["a"] {
		t.Errorf("distribution %v, want b ahead of the recently failed a", got)
	}
}

func TestHealthReportsLoad(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	in := PickInput{
		Now:      now,
		Scores:   map[string]float64{"codex": -4},
		Ledger:   []Result{{ID: "j1", Provider: "codex", Status: JobFailed, Started: now}},
		Reserved: []Reservation{{ID: "r1", Provider: "codex", At: now}},
	}
	h := Health(in, []Provider{{Agent: "codex"}})
	if len(h) != 1 || h[0].Load.Score != 21 || h[0].Reason != "-4 pace, +10 in flight (1), +15 recent failures (1)" {
		t.Errorf("health %+v", h)
	}
}
