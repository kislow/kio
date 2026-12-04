package ki

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestVibeEnvPassesServersWithoutTheToken(t *testing.T) {
	t.Parallel()
	cfg := NewMCPConfig("https://kb.example.com/", "secret-token", []string{"cortex", "brain-a"})
	cfg.MCPServers[VaultServerName] = VaultServer("/bin/ki", "/vault")

	env := VibeEnv(cfg)
	if env["VIBE_INCLUDE_COMMIT_SIGNATURE"] != "false" {
		t.Errorf("attribution must be off: %v", env)
	}
	raw := env["VIBE_MCP_SERVERS"]
	if strings.Contains(raw, "secret-token") {
		t.Fatalf("the token must come from KI_TOKEN, not the JSON: %s", raw)
	}
	var got []vibeServer
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("VIBE_MCP_SERVERS is not JSON: %v\n%s", err, raw)
	}
	if len(got) != 2 || got[0].Name != MCPServerName || got[1].Name != VaultServerName {
		t.Fatalf("servers %+v", got)
	}
	kb, vault := got[0], got[1]
	if kb.Transport != "streamable-http" || kb.URL != "https://kb.example.com/mcp" || kb.Auth == nil ||
		kb.Auth.Type != "static" || kb.Auth.APIKeyEnv != "KI_TOKEN" || kb.Auth.Headers["X-Ki-Brains"] != "cortex,brain-a" {
		t.Errorf("kb %+v auth %+v", kb, kb.Auth)
	}
	if _, ok := kb.Auth.Headers["Authorization"]; ok {
		t.Errorf("Authorization must not be a static header: %+v", kb.Auth)
	}
	if vault.Transport != "stdio" || vault.Command != "/bin/ki" || !slices.Equal(vault.Args, []string{"vault", "mcp"}) ||
		vault.Env["KI_VAULT"] != "/vault" || vault.Auth != nil {
		t.Errorf("vault %+v", vault)
	}
}

func TestVibeEnvWithoutServers(t *testing.T) {
	t.Parallel()
	env := VibeEnv(MCPConfig{MCPServers: map[string]MCPServer{"odd": {Type: "http"}}})
	if _, ok := env["VIBE_MCP_SERVERS"]; ok || env["VIBE_INCLUDE_COMMIT_SIGNATURE"] != "false" {
		t.Fatalf("no usable server: no list, attribution still off: %v", env)
	}
}

func TestBuildLaunchVibe(t *testing.T) {
	t.Parallel()
	cfg := NewMCPConfig("https://kb.example.com", "tok", []string{"cortex"})
	l := BuildLaunch(LaunchInput{
		Agent: "vibe", MCPURL: "https://kb.example.com", Token: "tok", MCP: cfg,
		Session: Session{Brains: []string{"cortex"}}, Model: "devstral", Resume: "s1",
		ModeArgs: []string{"--agent", "ask"}, AgentArgs: []string{"--trust"},
	})
	if !slices.Equal(l.Argv, []string{"vibe", "--resume", "s1", "--agent", "ask", "--trust"}) {
		t.Errorf("argv %v", l.Argv)
	}
	if l.Env["KI_TOKEN"] != "tok" || l.Env["VIBE_ACTIVE_MODEL"] != "devstral" || !strings.Contains(l.Env["VIBE_MCP_SERVERS"], MCPServerName) ||
		l.Env["VIBE_INCLUDE_COMMIT_SIGNATURE"] != "false" {
		t.Errorf("env %v", l.Env)
	}
	if slices.Contains(l.Argv, "--mcp-config") || slices.Contains(l.Argv, "--model") {
		t.Errorf("vibe takes neither --mcp-config nor an interactive --model: %v", l.Argv)
	}
}

func TestVibeModes(t *testing.T) {
	t.Parallel()
	for m, profile := range map[Mode]string{ModeAsk: "ask", ModeAuto: "smart-approve", ModeEdits: "accept-edits", ModeSkip: "auto-approve"} {
		args, overridden, err := ModeArgsAllow("vibe", m, nil, []string{"git"})
		if err != nil || overridden || !slices.Equal(args, []string{"--agent", profile}) {
			t.Errorf("%s: %v %v %v", m, args, overridden, err)
		}
	}
	if _, overridden, _ := ModeArgs("vibe", ModeAuto, []string{"--yolo"}); !overridden {
		t.Error("--yolo after -- sets permissions; ki must add none")
	}
}
