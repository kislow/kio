package cli

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kislow/kio/internal/ki"
)

func TestRunWorkerDropsTmuxEnvironment(t *testing.T) {
	t.Parallel()
	a := &App{Environ: func() []string {
		return []string{"PATH=/usr/bin:/bin", "TMUX=/tmp/tmux-501/default,1,0", "TMUX_PANE=%3", "KEEP=1"}
	}}
	out, code, err := a.runWorker(context.Background(), workerRun{
		bin:     "/bin/sh",
		launch:  ki.Launch{Argv: []string{"sh", "-c", "env"}},
		dir:     t.TempDir(),
		logPath: filepath.Join(t.TempDir(), "job.log"),
		timeout: time.Minute,
		started: func(int) error { return nil },
	})
	if err != nil || code != 0 {
		t.Fatalf("code %d: %v", code, err)
	}
	lines := strings.Split(string(out), "\n")
	for _, key := range []string{"TMUX=", "TMUX_PANE="} {
		if slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, key) }) {
			t.Fatalf("%s kept in the worker environment:\n%s", key, out)
		}
	}
	if !slices.Contains(lines, "KEEP=1") {
		t.Fatalf("other variables must survive:\n%s", out)
	}
}
