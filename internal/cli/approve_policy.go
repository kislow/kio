package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/kislow/kio/internal/ki"
	"github.com/kislow/kio/pkg/approval"
)

// approvePolicy is the policy this run decides by: the approve block of the
// repo's project, with --mode laid over it. nil means the project has none and
// no --mode was given, so ki approve acts as it always did.
func approvePolicy(ap approveArgs, who *actor) *approval.Policy {
	var pol *approval.Policy
	if who.cfg != nil {
		for _, name := range who.session.Projects {
			for _, p := range who.cfg.Projects {
				if p.Name == name && p.Approve != nil && pol == nil {
					cp := *p.Approve
					pol = &cp
				}
			}
		}
	}
	if ap.Mode != "" {
		if pol == nil {
			pol = &approval.Policy{}
		}
		pol.Mode = ap.Mode
	}
	return pol
}

func (c pullClient) runner() approval.Runner {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		return c.run(ctx, c.token, nil, args...)
	}
}

func (a *App) decisionLog() string { return filepath.Join(a.jobsDir(), approval.LogFile) }

// approveByPolicy decides the pull request by the project's policy and acts on
// the decision: stop, report, or approve (one click in assisted mode is this
// command, no click in trusted). Every refusal of the plain flow has already run.
func (a *App) approveByPolicy(ctx context.Context, ap approveArgs, who *actor, c pullClient, pr ki.PullRequest, res *approveResult) error {
	pol := *who.policy
	facts, err := approval.Gather(ctx, c.runner(), approval.Request{
		Ref: approval.Ref{Owner: c.ref.Owner, Repo: c.ref.Repo, Number: c.ref.Number}, Login: who.login,
	}, pol)
	if err != nil {
		return fmt.Errorf("gathering the facts of %s: %w", c.ref, err)
	}
	facts.KillSwitch = approval.KillSwitch(a.Getenv, a.jobsDir())
	if facts.ApprovedToday, err = approval.ApprovedToday(a.decisionLog(), time.Now()); err != nil {
		return fmt.Errorf("reading the decision log: %w", err)
	}
	if facts.HeadSHA != pr.HeadSHA {
		return res.refuse("the head moved while reading it (%s to %s); run it again", short(pr.HeadSHA), short(facts.HeadSHA))
	}
	d := approval.Evaluate(facts, pol)

	rv := review{}
	if ap.Review && !ap.DryRun && worthReviewing(d) {
		if rv, err = a.reviewPull(ctx, ap, who, c, pr); err != nil {
			return err
		}
		res.ReviewJob = rv.job
		facts.Model = &approval.ModelVerdict{Approve: rv.verdict.Approve, Reason: rv.verdict.Reason, Security: rv.security}
		d = approval.Evaluate(facts, pol)
	}
	res.Decision = &d
	if ap.DryRun {
		res.status, res.Note = ki.ApproveDryRun, "dry run, nothing written"
		return nil
	}
	if facts.Model != nil && !facts.Model.Approve {
		if lerr := a.logDecision(d, approval.DoneNone, "the review asks for changes"); lerr != nil {
			fmt.Fprintf(a.Stderr, "ki: %v\n", lerr)
		}
		return a.reviewChanges(ctx, ap, c, pr, rv, res)
	}
	switch d.Action {
	case approval.ActionReport:
		res.status, res.Note = ki.ApproveReported, "manual mode: reported, nothing approved"
		return a.logDecision(d, approval.DoneNone, "")
	case approval.ActionStop:
		return a.stopped(d, res)
	}
	return a.approveDecided(ctx, ap, c, d, rv, res)
}

// worthReviewing is false when the decision already stops for a reason a model
// review cannot lift, so its cost is not spent.
func worthReviewing(d approval.Decision) bool {
	for _, s := range d.Stops {
		if s.Code != approval.StopNoClear {
			return false
		}
	}
	return true
}

// stopped ends a run whose decision needs a person.
func (a *App) stopped(d approval.Decision, res *approveResult) error {
	why := make([]string, 0, len(d.Stops))
	for _, s := range d.Stops {
		why = append(why, s.Code+": "+s.Detail)
	}
	err := res.refuse("needs a person (%s)", strings.Join(why, "; "))
	if lerr := a.logDecision(d, approval.DoneRefused, res.Refusal); lerr != nil {
		return errors.Join(err, lerr)
	}
	return err
}

// approveDecided posts the approval of a clear decision. The head is read once
// more first, so the review lands on the commit the decision was made for.
func (a *App) approveDecided(ctx context.Context, ap approveArgs, c pullClient, d approval.Decision, rv review, res *approveResult) error {
	now, err := c.Pull(ctx)
	if err != nil {
		return err
	}
	refuse := func(format string, args ...any) error {
		err := res.refuse(format, args...)
		if lerr := a.logDecision(d, approval.DoneRefused, res.Refusal); lerr != nil {
			return errors.Join(err, lerr)
		}
		return err
	}
	if now.HeadSHA != d.SHA {
		return refuse("the head moved before approving (%s to %s); run it again", short(d.SHA), short(now.HeadSHA))
	}
	if why := now.Refusal(); why != "" {
		return refuse("%s", why)
	}
	runErr := a.approveAndMerge(ctx, ap, c, now, a.cleanSecurity(rv.security, rv.terms), res)
	done, detail := approval.DoneNone, orDefault(res.Refusal, oneLine(errString(runErr)))
	if res.status == ki.ApproveApproved || res.status == ki.ApproveMerged {
		done, detail = approval.DoneApproved, res.URL
	}
	if lerr := a.logDecision(d, done, detail); lerr != nil && runErr == nil {
		return fmt.Errorf("the approval is posted but not logged: %w", lerr)
	}
	return runErr
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (a *App) logDecision(d approval.Decision, done, detail string) error {
	if err := approval.Append(a.decisionLog(), approval.Entry{Time: time.Now().UTC(), Decision: d, Done: done, Detail: detail}); err != nil {
		return fmt.Errorf("recording the decision: %w", err)
	}
	return nil
}

// printDecision writes the decision as one indented JSON object.
func (a *App) printDecision(d approval.Decision) error {
	enc := json.NewEncoder(a.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(d); err != nil {
		return fmt.Errorf("printing the decision: %w", err)
	}
	return nil
}

func (a *App) printDecisionText(d approval.Decision) {
	fmt.Fprintf(a.Stdout, "decision: %s (%s mode)\n", d.Action, d.Mode)
	for _, s := range d.Sources {
		fmt.Fprintf(a.Stdout, "  %s: %s\n", s.Name, s.State)
	}
	for _, s := range d.Stops {
		fmt.Fprintf(a.Stdout, "  stop %s: %s\n", s.Code, s.Detail)
	}
}
