package ki

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// vibeServer is one entry of Vibe's mcp_servers list (vibe 3.1).
type vibeServer struct {
	Name      string            `json:"name"`
	Transport string            `json:"transport"`
	URL       string            `json:"url,omitempty"`
	Auth      *vibeAuth         `json:"auth,omitempty"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
}

// vibeAuth sends the token from an environment variable, so it never sits in
// the JSON, and any other header as given.
type vibeAuth struct {
	Type      string            `json:"type"`
	APIKeyEnv string            `json:"api_key_env,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
}

// VibeEnv is how a ki session configures Vibe. Vibe layers VIBE_* variables
// over ~/.vibe/config.toml for one process (JSON values, `__` for nesting),
// so nothing is written to the user's files. VIBE_MCP_SERVERS replaces the
// user's own mcp_servers for that process: a list does not merge. The KB
// server takes its bearer token from KI_TOKEN, which BuildLaunch sets, and
// include_commit_signature off drops Vibe's Co-Authored-By trailer.
func VibeEnv(cfg MCPConfig) map[string]string {
	env := map[string]string{"VIBE_INCLUDE_COMMIT_SIGNATURE": "false"}
	servers := make([]vibeServer, 0, len(cfg.MCPServers))
	for _, name := range slices.Sorted(maps.Keys(cfg.MCPServers)) {
		s := cfg.MCPServers[name]
		switch {
		case s.URL != "":
			auth := &vibeAuth{Type: "static", Headers: map[string]string{}}
			for k, v := range s.Headers {
				if strings.EqualFold(k, "Authorization") {
					auth.APIKeyEnv = "KI_TOKEN"
					continue
				}
				auth.Headers[k] = v
			}
			servers = append(servers, vibeServer{Name: name, Transport: "streamable-http", URL: s.URL, Auth: auth})
		case s.Command != "":
			servers = append(servers, vibeServer{Name: name, Transport: "stdio", Command: s.Command, Args: s.Args, Env: s.Env})
		}
	}
	if len(servers) == 0 {
		return env
	}
	// Strings, maps and slices of strings only: Marshal cannot fail.
	data, _ := json.Marshal(servers)
	env["VIBE_MCP_SERVERS"] = string(data)
	return env
}

// VibeRunDir is where a headless Vibe run writes its record (--output-dir):
// export.json with the session, usage and cost, and a copy of the journal.
func VibeRunDir(jobDir string) string { return filepath.Join(jobDir, "vibe") }

// vibeDefaultAllow is Vibe's own bash allow-list when config.toml sets none
// (vibe 3.1, without its read-only commands, which a config migration writes
// into the file).
var vibeDefaultAllow = []string{"cd", "echo", "git diff", "git log", "git status", "tree", "whoami"}

// VibeConfigFile is the user's Vibe configuration: $VIBE_HOME/config.toml,
// else ~/.vibe/config.toml, as Vibe resolves it.
func VibeConfigFile(vibeHome, home string) string {
	if vibeHome != "" {
		return filepath.Join(vibeHome, "config.toml")
	}
	return filepath.Join(home, ".vibe", "config.toml")
}

// VibeUserAllow is the bash allow-list in the user's Vibe config, or Vibe's
// default when the file or the key is missing. A file that does not parse is
// an error: a worker without the user's list would be refused what it may run.
func VibeUserAllow(file string) ([]string, error) {
	data, err := os.ReadFile(file) // #nosec G304 -- the user's own Vibe config
	if errors.Is(err, fs.ErrNotExist) {
		return slices.Clone(vibeDefaultAllow), nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", file, err)
	}
	var cfg struct {
		Tools struct {
			Bash struct {
				Allowlist *[]string `toml:"allowlist"`
			} `toml:"bash"`
		} `toml:"tools"`
	}
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("reading %s: %w", file, err)
	}
	if cfg.Tools.Bash.Allowlist == nil {
		return slices.Clone(vibeDefaultAllow), nil
	}
	return *cfg.Tools.Bash.Allowlist, nil
}

// VibeWorkspaceFileCommands go on an auto-mode worker's allow-list so the
// classifier does not judge the file moves a change needs. Vibe checks the
// paths of these commands against the workspace and still asks (headless:
// refuses) for one outside it, tested on vibe 3.1.0.
var VibeWorkspaceFileCommands = []string{"rm", "mv", "cp", "mkdir", "touch"}

// VibeAllowTools is VIBE_TOOLS for a worker: the user's own allow-list with
// delegate.allow added. A list through VIBE_TOOLS replaces the one in
// config.toml for that process (tested on vibe 3.1), so the user's list goes
// in again. In edits mode the shell then runs only these; under smart-approve
// they run without the classifier, which judges only what the list leaves.
func VibeAllowTools(user, allow []string) string {
	merged := slices.Clone(user)
	for _, a := range allow {
		if !slices.Contains(merged, a) {
			merged = append(merged, a)
		}
	}
	data, _ := json.Marshal(map[string]any{"bash": map[string]any{"allowlist": merged}})
	return string(data)
}

// vibeEntry is one line of `vibe --output streaming` (vibe 3.1): a message, a
// tool call (effect), an approval request (callback) or reasoning.
type vibeEntry struct {
	Type    string `json:"type"`
	Role    string `json:"role"`
	Session string `json:"sessionId"`
	Title   string `json:"title"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Detail struct {
		Kind    string         `json:"kind"`
		Input   map[string]any `json:"input"`
		Display struct {
			Summary string `json:"summary"`
		} `json:"display"`
	} `json:"detail"`
	State *struct {
		Status string `json:"status"`
		Error  *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	} `json:"state"`
}

func (e vibeEntry) text() string {
	var parts []string
	for _, c := range e.Content {
		if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
			parts = append(parts, strings.TrimSpace(c.Text))
		}
	}
	return strings.Join(parts, "\n")
}

// denied reports a tool call Vibe refused without a prompt.
func (e vibeEntry) denied() bool {
	return e.Type == "effect" && e.State != nil && e.State.Error != nil && e.State.Error.Code == "tool_denied"
}

// what is the denied call as the error names it: the command for a shell call.
func (e vibeEntry) what() string {
	if cmd, ok := e.Detail.Input["command"].(string); ok && cmd != "" {
		return clip(firstLine(cmd))
	}
	return e.Title
}

// vibeProgress is the progress line of a stream entry: a tool call once it is
// done, or an assistant message.
func vibeProgress(line []byte) []string {
	var e vibeEntry
	if json.Unmarshal(line, &e) != nil {
		return nil
	}
	switch {
	case e.Type == "effect" && e.State != nil:
		if s := firstLine(e.Detail.Display.Summary); s != "" {
			return []string{clip(s)}
		}
		return []string{strings.ToLower(e.Title)}
	case e.Type == "message" && e.Role == "assistant":
		if t := firstLine(e.text()); t != "" {
			return []string{"message: " + clip(t)}
		}
	}
	return nil
}

// parseVibe reads a Vibe stream: the last assistant message and the session.
// Vibe ends a run whose tool calls were refused with outcome finished and
// exit 0. In edits mode the brief told the worker that a refused command ends
// the job, so a refusal fails it whatever its final line says (except a PR
// line: the PR is there). In auto mode a refusal is smart-approve's answer to
// one call and the worker goes on, as under Claude Code's or Codex's own
// classifier: the worker's status line decides, and the refused calls are
// named in the note.
func parseVibe(stdout []byte, m Mode) Outcome {
	var o Outcome
	var denied []string
	shell := false
	sc := bufio.NewScanner(bytes.NewReader(stdout))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		var e vibeEntry
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		if o.Session == "" {
			o.Session = e.Session
		}
		switch {
		case e.Type == "message" && e.Role == "assistant":
			if t := e.text(); t != "" {
				o.Last = t
			}
		case e.denied():
			if w := e.what(); !slices.Contains(denied, w) {
				denied = append(denied, w)
			}
			shell = shell || e.Detail.Kind == "shell"
		}
	}
	if status, _ := ParseStatus(o.Last); status == JobPR {
		return o
	}
	switch {
	case len(denied) == 0:
	case m == ModeEdits && shell:
		o.Err = "vibe refused a command that is not on the allow-list (denied: " + strings.Join(denied, ", ") +
			"); add it under delegate.allow in machine.yaml, or run with --mode auto"
	case m == ModeAuto:
		o.Note = "vibe's smart-approve refused " + strings.Join(denied, ", ") +
			"; the worker went on without them (a command under delegate.allow in machine.yaml runs unclassified)"
	default:
		o.Err = "tools denied without a prompt: " + strings.Join(denied, ", ") + " (run with --mode skip)"
	}
	return o
}

// AddRunRecord fills what the agent's stream lacks from the record it wrote
// to runDir: tokens and cost from Vibe's export.json, and its error when the
// stream named none. Other agents and a missing record change nothing.
func AddRunRecord(agent, runDir string, o *Outcome) {
	if filepath.Base(agent) != "vibe" || runDir == "" {
		return
	}
	data, err := os.ReadFile(filepath.Join(VibeRunDir(runDir), "export.json")) // #nosec G304 -- the job folder ki created
	if err != nil {
		return
	}
	var r struct {
		Session string  `json:"session_id"`
		Outcome string  `json:"outcome"`
		Error   any     `json:"error"`
		CostUSD float64 `json:"cost_usd"`
		Usage   struct {
			Input  int `json:"input_tokens"`
			Output int `json:"output_tokens"`
			Cached int `json:"cached_input_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(data, &r) != nil {
		return
	}
	o.Tokens = Tokens{Input: r.Usage.Input, Output: r.Usage.Output, CacheRead: r.Usage.Cached}
	o.CostUSD = r.CostUSD
	if o.Session == "" {
		o.Session = r.Session
	}
	if o.Err == "" && r.Error != nil {
		o.Err = clip(firstLine(fmt.Sprint(r.Error)))
		if m, ok := r.Error.(map[string]any); ok {
			if msg, ok := m["message"].(string); ok && msg != "" {
				o.Err = clip(firstLine(msg))
			}
		}
		o.QuotaFor = quotaDuration(o.Err, time.Now())
	}
}
