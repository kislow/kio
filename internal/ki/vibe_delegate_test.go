package ki

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestHeadlessVibe(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		h    Headless
		want []string
	}{
		{
			name: "with a run folder and instructions", h: Headless{Task: "do it", Instructions: "# I", RunDir: "/j"},
			want: []string{"--output", "streaming", "--trust", "--output-dir", "/j/vibe", "-p", "# I\n\n---\n\ndo it"},
		},
		{
			name: "bare", h: Headless{Task: "do it"},
			want: []string{"--output", "streaming", "--trust", "-p", "do it"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := headlessArgs("vibe", &tt.h); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("headlessArgs = %q\nwant %q", got, tt.want)
			}
		})
	}
	if !HeadlessSupported("/usr/local/bin/vibe") || !Streams("vibe") {
		t.Error("vibe is not a streaming headless agent")
	}
	if got := ResumeArgs("vibe", "s1"); !reflect.DeepEqual(got, []string{"--resume", "s1"}) {
		t.Errorf("ResumeArgs = %q", got)
	}
}

func TestBuildLaunchHeadlessVibe(t *testing.T) {
	t.Parallel()
	l := BuildLaunch(LaunchInput{
		Agent: "vibe", Token: "tok", Model: "devstral", ModeArgs: []string{"--agent", "smart-approve"},
		MCP:      MCPConfig{MCPServers: map[string]MCPServer{"ki-kb": {URL: "https://kb.example/mcp", Headers: map[string]string{"Authorization": "Bearer tok"}}}},
		Headless: &Headless{Task: "do it", RunDir: "/j"},
	})
	want := []string{"vibe", "--agent", "smart-approve", "--output", "streaming", "--trust", "--output-dir", "/j/vibe", "-p", "do it"}
	if !reflect.DeepEqual(l.Argv, want) {
		t.Errorf("argv = %q\nwant %q", l.Argv, want)
	}
	if l.Env["VIBE_ACTIVE_MODEL"] != "devstral" || l.Env["VIBE_INCLUDE_COMMIT_SIGNATURE"] != "false" || !strings.Contains(l.Env["VIBE_MCP_SERVERS"], `"api_key_env":"KI_TOKEN"`) {
		t.Errorf("env = %v", l.Env)
	}
	if strings.Contains(l.Env["VIBE_MCP_SERVERS"], "tok") {
		t.Error("the token is in VIBE_MCP_SERVERS")
	}
}

func TestVibeAllowTools(t *testing.T) {
	t.Parallel()
	// The user's list comes first and delegate.allow adds what it lacks.
	if got, want := VibeAllowTools([]string{"cd", "cat", "git"}, []string{"git", "go test"}), `{"bash":{"allowlist":["cd","cat","git","go test"]}}`; got != want {
		t.Errorf("VibeAllowTools = %s, want %s", got, want)
	}
}

func TestVibeConfigFile(t *testing.T) {
	t.Parallel()
	if got := VibeConfigFile("/v", "/h"); got != filepath.Join("/v", "config.toml") {
		t.Errorf("with VIBE_HOME: %s", got)
	}
	if got := VibeConfigFile("", "/h"); got != filepath.Join("/h", ".vibe", "config.toml") {
		t.Errorf("without VIBE_HOME: %s", got)
	}
}

func TestVibeUserAllow(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	tests := []struct {
		name, file string
		want       []string
		wantErr    bool
	}{
		{"the user's list", file("list.toml", "active_model = \"x\"\n\n[tools.bash]\nallowlist = [\"cd\", \"cat\"]\n"), []string{"cd", "cat"}, false},
		{"an empty list stays empty", file("empty.toml", "[tools.bash]\nallowlist = []\n"), []string{}, false},
		{"no list is vibe's default", file("none.toml", "[tools.bash]\ndefault_timeout = 30\n"), vibeDefaultAllow, false},
		{"no file is vibe's default", filepath.Join(dir, "missing.toml"), vibeDefaultAllow, false},
		{"a broken file is an error", file("bad.toml", "[tools.bash\n"), nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := VibeUserAllow(tt.file)
			if (err != nil) != tt.wantErr || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("VibeUserAllow = %v, %v; want %v (error %v)", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestParseVibeStream(t *testing.T) {
	t.Parallel()
	got := ParseOutput("vibe", ModeAuto, fixture(t, "vibe.jsonl"), "")
	if status, detail := ParseStatus(got.Last); status != JobDone || !strings.Contains(detail, "hello.txt") {
		t.Errorf("status = %s %q", status, detail)
	}
	if got.Session != "c3b1d37e-4adb-0fab-a33b-d3e40d3cf671" || got.Err != "" {
		t.Errorf("outcome = %+v", got)
	}
}

func TestParseVibeDenials(t *testing.T) {
	t.Parallel()
	tests := []struct {
		mode       Mode
		want, note string
	}{
		{ModeEdits, "vibe refused a command that is not on the allow-list (denied: curl -sI https://example.com); add it under delegate.allow in machine.yaml, or run with --mode auto", ""},
		// Auto: smart-approve's refusal does not fail the job; the note names it.
		{ModeAuto, "", "vibe's smart-approve refused curl -sI https://example.com; the worker went on without them (a command under delegate.allow in machine.yaml runs unclassified)"},
		{ModeAsk, "tools denied without a prompt: curl -sI https://example.com (run with --mode skip)", ""},
	}
	for _, tt := range tests {
		t.Run(string(tt.mode), func(t *testing.T) {
			t.Parallel()
			got := ParseOutput("vibe", tt.mode, fixture(t, "vibe-denied.jsonl"), "")
			if got.Err != tt.want || got.Note != tt.note {
				t.Errorf("Err = %q, Note = %q\nwant %q, %q", got.Err, got.Note, tt.want, tt.note)
			}
			// The worker answered DONE; outside auto mode the denial still fails the job.
			if status, _ := ParseStatus(got.Last); status != JobDone {
				t.Errorf("last = %q", got.Last)
			}
		})
	}
}

func TestParseVibeDenialWithAPRLine(t *testing.T) {
	t.Parallel()
	// A refused scratch-file rm after the PR was opened does not fail the job.
	stream := `{"type":"effect","sessionId":"s","title":"file_system.bash","detail":{"kind":"shell","input":{"command":"rm PR_BODY.md"}},"state":{"status":"failed","error":{"code":"tool_denied","message":"Smart approve blocked this action"}}}
{"type":"message","role":"assistant","sessionId":"s","content":[{"type":"text","text":"PR: https://github.com/o/r/pull/7"}]}`
	got := ParseOutput("vibe", ModeAuto, []byte(stream), "")
	if got.Err != "" {
		t.Errorf("Err = %q", got.Err)
	}
	if status, detail := ParseStatus(got.Last); status != JobPR || detail != "https://github.com/o/r/pull/7" {
		t.Errorf("status = %s %q", status, detail)
	}
}

func TestVibeProgress(t *testing.T) {
	t.Parallel()
	entries := strings.Split(strings.TrimSpace(string(fixture(t, "vibe.jsonl"))), "\n")
	lines := make([]string, 0, len(entries))
	for _, l := range entries {
		lines = append(lines, Progress([]byte(l))...)
	}
	want := []string{"Writing hello.txt", "bash: cd /work/repo && git status", "message: DONE: created hello.txt with \"hi\", git status shows untracked file"}
	if !reflect.DeepEqual(lines, want) {
		t.Errorf("progress = %q\nwant %q", lines, want)
	}
}

func TestAddRunRecord(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("testdata", "vibe", "export.json"))
	if err != nil {
		t.Fatal(err)
	}
	write := func(t *testing.T, export string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.MkdirAll(VibeRunDir(dir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(VibeRunDir(dir), "export.json"), []byte(export), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	var o Outcome
	AddRunRecord("vibe", write(t, string(data)), &o)
	if o.Tokens != (Tokens{Input: 20697, Output: 236, CacheRead: 13184}) || o.CostUSD != 0.0150171 || o.Session != "c3b1d37e-4adb-0fab-a33b-d3e40d3cf671" || o.Err != "" {
		t.Errorf("outcome = %+v", o)
	}
	o = Outcome{Session: "from-stream", Err: "denied"}
	AddRunRecord("vibe", write(t, `{"session_id":"x","error":{"message":"Rate limit exceeded, try again in 2 hours"}}`), &o)
	if o.Session != "from-stream" || o.Err != "denied" {
		t.Errorf("the stream's session and error must win: %+v", o)
	}
	o = Outcome{}
	AddRunRecord("vibe", write(t, `{"error":{"message":"Rate limit exceeded\nmore"}}`), &o)
	if o.Err != "Rate limit exceeded" {
		t.Errorf("Err = %q", o.Err)
	}
	o = Outcome{}
	AddRunRecord("vibe", write(t, `{"error":"boom"}`), &o)
	if o.Err != "boom" {
		t.Errorf("Err = %q", o.Err)
	}
	for _, tc := range []struct{ agent, dir string }{{"claude", write(t, string(data))}, {"vibe", t.TempDir()}, {"vibe", ""}, {"vibe", write(t, "{")}} {
		o = Outcome{}
		AddRunRecord(tc.agent, tc.dir, &o)
		if !reflect.DeepEqual(o, Outcome{}) {
			t.Errorf("AddRunRecord(%s, %q) changed %+v", tc.agent, tc.dir, o)
		}
	}
}
