package ki

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// least-used ranks providers by points ahead of subscription pace, plus what
// the pace cannot see yet: jobs started but not finished, and recent failures.
// Without the first, a burst of parallel launches all land on the provider
// with the lowest pace, since no usage reading moves until a job has run.
const (
	// InFlightPoints is added to a provider's score for each job running on
	// it or reserved and not yet in the ledger.
	InFlightPoints = 10.0
	// InFlightMax is how long a reservation counts: one whose job never
	// reached the ledger (ki killed before it started) must not weigh forever.
	InFlightMax = 6 * time.Hour
	// FailurePoints is what one FAILED or LAUNCH_FAILED job adds when it has
	// just ended; the penalty halves every FailureHalfLife.
	FailurePoints   = 15.0
	FailureHalfLife = 30 * time.Minute
	// FailureWindow is how far back failures are read; older ones weigh under a point.
	FailureWindow = 4 * time.Hour
	// FailureCap bounds the failure penalty, so a flaky provider drops down
	// the order without being excluded: skipping is the breaker's job.
	FailureCap = 45.0
)

// Load is a provider's least-used score and where it comes from. Pace is the
// agent's points ahead of its subscription pace; the other two are penalties.
type Load struct {
	Pace           float64 `json:"pace"`
	InFlight       int     `json:"in_flight"`
	InFlightPoints float64 `json:"in_flight_points"`
	Failures       int     `json:"recent_failures"`
	FailurePoints  float64 `json:"failure_points"`
	// Score is what the pick ranks by, rounded to whole points.
	Score float64 `json:"score"`
}

// Load is the effective least-used score of the provider now.
func (in PickInput) Load(p Provider) Load {
	l := Load{Pace: in.Scores[p.Agent]}
	l.InFlight = in.inFlight(p)
	l.InFlightPoints = float64(l.InFlight) * InFlightPoints
	l.Failures, l.FailurePoints = in.recentFailures(p)
	l.Score = math.Round(l.Pace + l.InFlightPoints + l.FailurePoints)
	return l
}

// Reason spells the score out: "+3 pace, +20 in flight (2), +11 failures (1)".
// Parts that are zero are left out; a provider with none is "on pace".
func (l Load) Reason() string {
	var parts []string
	if r := math.Round(l.Pace); r != 0 {
		parts = append(parts, fmt.Sprintf("%+d pace", int(r)))
	}
	if l.InFlight > 0 {
		parts = append(parts, fmt.Sprintf("%+d in flight (%d)", int(math.Round(l.InFlightPoints)), l.InFlight))
	}
	if l.Failures > 0 {
		parts = append(parts, fmt.Sprintf("%+d recent failures (%d)", int(math.Round(l.FailurePoints)), l.Failures))
	}
	if len(parts) == 0 {
		return "on pace"
	}
	return strings.Join(parts, ", ")
}

// inFlight counts the provider's reservations whose job the ledger does not
// hold yet. A reservation is made by every pick under a role and dropped from
// the count once its job is recorded, so it covers a job from its pick to its end.
func (in PickInput) inFlight(p Provider) int {
	n := 0
	for _, r := range in.pending() {
		if r.Provider == p.Agent && (p.Model == "" || r.Model == p.Model) && in.Now.Sub(r.At) < InFlightMax {
			n++
		}
	}
	return n
}

// recentFailures sums the decayed penalty of the provider's FAILED and
// LAUNCH_FAILED jobs inside FailureWindow, newest first, stopping at a job
// that ended PR or DONE: the provider works again.
func (in PickInput) recentFailures(p Provider) (n int, points float64) {
	for i := len(in.Ledger) - 1; i >= 0; i-- {
		r := in.Ledger[i]
		if !ranOn(r, p) {
			continue
		}
		age := in.Now.Sub(r.Ended())
		if age > FailureWindow || r.Status == JobPR || r.Status == JobDone {
			break
		}
		if r.Status != JobFailed && r.Status != JobLaunchFailed {
			continue
		}
		if age < 0 {
			age = 0
		}
		n++
		points += FailurePoints * math.Pow(0.5, float64(age)/float64(FailureHalfLife))
	}
	return n, math.Min(points, FailureCap)
}
