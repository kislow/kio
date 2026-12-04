package approval

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Runner runs gh with the given arguments as the account that decides, and
// returns its standard output.
type Runner func(ctx context.Context, args ...string) ([]byte, error)

// Request is one pull request to gather facts for.
type Request struct {
	Ref Ref
	// Login is the account deciding, to tell its own pull request.
	Login string
}

// maxListedFiles is where GitHub stops listing a pull request's files.
const maxListedFiles = 3000

// Gather reads the facts of a pull request with gh: head, draft, merge state,
// checks, changed files, comments, reviews and, when the policy has one, the
// gate's findings. It leaves the kill switch, the day's approvals and a model
// verdict to the caller.
func Gather(ctx context.Context, run Runner, req Request, p Policy) (Facts, error) {
	g := gh{run: run, ref: req.Ref}
	var pull struct {
		Draft          bool   `json:"draft"`
		MergeableState string `json:"mergeable_state"`
		User           struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := g.get(ctx, &pull, g.path("pulls/%d", req.Ref.Number)); err != nil {
		return Facts{}, err
	}
	sha := pull.Head.SHA
	f := Facts{
		PR: req.Ref.String(), HeadSHA: sha, Draft: pull.Draft, Conflict: pull.MergeableState == "dirty",
		Own: req.Login != "" && strings.EqualFold(pull.User.Login, req.Login),
	}
	var err error
	if f.ChecksGreen, f.ChecksDetail, err = g.checks(ctx, sha); err != nil {
		return Facts{}, err
	}
	if f.Files, err = g.files(ctx); err != nil {
		return Facts{}, err
	}
	f.FilesTruncated = len(f.Files) >= maxListedFiles
	if err = g.conversation(ctx, &f); err != nil {
		return Facts{}, err
	}
	if p.Gate != nil {
		res := RunGate(ctx, *p.Gate, req.Ref, sha)
		f.Gate = &res
	}
	return f, nil
}

type gh struct {
	run Runner
	ref Ref
}

func (g gh) path(format string, args ...any) string {
	return fmt.Sprintf("repos/%s/%s/", g.ref.Owner, g.ref.Repo) + fmt.Sprintf(format, args...)
}

func (g gh) get(ctx context.Context, out any, path string) error {
	raw, err := g.run(ctx, "api", path)
	if err != nil {
		return fmt.Errorf("reading %s: %w", g.ref, err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decoding GitHub response for %s: %w", g.ref, err)
	}
	return nil
}

// checks is true when every check run and status of sha succeeded, was skipped
// or neutral; pending, failing and more checks than were read are not green.
func (g gh) checks(ctx context.Context, sha string) (bool, string, error) {
	var runs struct {
		Total int `json:"total_count"`
		Runs  []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"check_runs"`
	}
	if err := g.get(ctx, &runs, g.path("commits/%s/check-runs?per_page=100", sha)); err != nil {
		return false, "", err
	}
	var statuses struct {
		Total    int `json:"total_count"`
		Statuses []struct {
			Context string `json:"context"`
			State   string `json:"state"`
		} `json:"statuses"`
	}
	if err := g.get(ctx, &statuses, g.path("commits/%s/status?per_page=100", sha)); err != nil {
		return false, "", err
	}
	var notReady []string
	for _, r := range runs.Runs {
		if r.Status != "completed" || (r.Conclusion != "success" && r.Conclusion != "skipped" && r.Conclusion != "neutral") {
			notReady = append(notReady, r.Name)
		}
	}
	for _, s := range statuses.Statuses {
		if s.State != "success" {
			notReady = append(notReady, s.Context)
		}
	}
	switch {
	case runs.Total > len(runs.Runs) || statuses.Total > len(statuses.Statuses):
		return false, "there are more checks than can be read, so they cannot be shown green", nil
	case len(notReady) > 0:
		return false, "checks are not green: " + strings.Join(notReady, ", "), nil
	}
	return true, "", nil
}

func (g gh) files(ctx context.Context) ([]string, error) {
	raw, err := g.run(ctx, "api", "--paginate", g.path("pulls/%d/files?per_page=100", g.ref.Number), "--jq", ".[].filename")
	if err != nil {
		return nil, fmt.Errorf("reading the files of %s: %w", g.ref, err)
	}
	var files []string
	for _, l := range strings.Split(string(raw), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			files = append(files, l)
		}
	}
	return files, nil
}

// conversation reads the issue comments and the review bodies, oldest first,
// and whether any reviewer's latest review requests changes.
func (g gh) conversation(ctx context.Context, f *Facts) error {
	var comments []struct {
		User struct {
			Login string `json:"login"`
		} `json:"user"`
		Body      string `json:"body"`
		CreatedAt string `json:"created_at"`
	}
	if err := g.getAll(ctx, &comments, g.path("issues/%d/comments?per_page=100", g.ref.Number)); err != nil {
		return err
	}
	var reviews []struct {
		User struct {
			Login string `json:"login"`
		} `json:"user"`
		Body        string `json:"body"`
		State       string `json:"state"`
		SubmittedAt string `json:"submitted_at"`
	}
	if err := g.getAll(ctx, &reviews, g.path("pulls/%d/reviews?per_page=100", g.ref.Number)); err != nil {
		return err
	}
	type dated struct {
		at string
		Comment
	}
	var all []dated
	for _, c := range comments {
		all = append(all, dated{c.CreatedAt, Comment{Login: c.User.Login, Body: c.Body}})
	}
	latest := map[string]string{}
	for _, r := range reviews {
		all = append(all, dated{r.SubmittedAt, Comment{Login: r.User.Login, Body: r.Body}})
		switch r.State {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
			latest[strings.ToLower(r.User.Login)] = r.State
		}
	}
	// RFC 3339 timestamps in UTC sort as text; the stable sort keeps ties as read.
	sort.SliceStable(all, func(i, j int) bool { return all[i].at < all[j].at })
	for _, d := range all {
		f.Comments = append(f.Comments, d.Comment)
	}
	for _, state := range latest {
		if state == "CHANGES_REQUESTED" {
			f.ChangesRequested = true
		}
	}
	return nil
}

// getAll reads every page of a list endpoint.
func (g gh) getAll(ctx context.Context, out any, path string) error {
	raw, err := g.run(ctx, "api", "--paginate", "--slurp", path)
	if err != nil {
		return fmt.Errorf("reading %s: %w", g.ref, err)
	}
	var pages []json.RawMessage
	if err := json.Unmarshal(raw, &pages); err != nil {
		return fmt.Errorf("decoding GitHub response for %s: %w", g.ref, err)
	}
	var merged []json.RawMessage
	for _, p := range pages {
		var items []json.RawMessage
		if err := json.Unmarshal(p, &items); err != nil {
			return fmt.Errorf("decoding GitHub response for %s: %w", g.ref, err)
		}
		merged = append(merged, items...)
	}
	buf, err := json.Marshal(merged)
	if err != nil {
		return fmt.Errorf("decoding GitHub response for %s: %w", g.ref, err)
	}
	if err := json.Unmarshal(buf, out); err != nil {
		return fmt.Errorf("decoding GitHub response for %s: %w", g.ref, err)
	}
	return nil
}
