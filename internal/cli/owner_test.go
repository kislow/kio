package cli

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A repo that is not in projects.yaml under an owner whose projects all belong
// to identity work.
const inferredRemote = "git@github.com:work/new-repo.git"

func TestRunInAnInferredRepoNeedsNoForce(t *testing.T) {
	e := newEnv(t, inferredRemote)
	fakeGH(t)
	if err := e.app.Run(context.Background(), []string{"--agent", "sh", "--", "-c", "true"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(e.execEnv, "KI_BRAINS=cortex") || !slices.Contains(e.execEnv, "GH_TOKEN=tok") || !slices.Contains(e.execEnv, "KI_TOKEN=tok") {
		t.Fatalf("an inferred repo runs as its owner's identity with cortex only: %v", e.execEnv)
	}
}

func TestInferredRepoRefusals(t *testing.T) {
	tests := []struct {
		name     string
		projects string
		machine  string
		email    string
		args     []string
		want     string
	}{
		{"owner with projects of two identities", twoIdentitiesYAML + "  - {name: shared, repo: https://github.com/work/shared, identity: other, brains: [cortex]}\n", "", "alice@work.example", nil, "not in projects.yaml"},
		{"identity the machine does not carry", twoIdentitiesYAML, "identities: [other]\n", "alice@work.example", nil, "does not carry"},
		{"git would commit as someone else", "", "", "me@personal.example", nil, "alice@work.example"},
		{"sensitive brain without its token", "", "", "alice@work.example", []string{"--brain", "client"}, "token-sensitive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, inferredRemote)
			fakeGH(t)
			if tt.projects != "" {
				write(t, filepath.Join(e.harness, "deploy", "config", "projects.yaml"), tt.projects)
			}
			if tt.machine != "" {
				write(t, filepath.Join(e.vars["KI_CONFIG_DIR"], "machine.yaml"), tt.machine)
			}
			gitIn(t, e.repo, "config", "user.email", tt.email)
			err := e.app.Run(context.Background(), append(tt.args, "--agent", "sh"))
			if !isUserError(err) || !strings.Contains(err.Error(), tt.want) || e.execd != nil {
				t.Fatalf("want refusal naming %q, got %v (exec %v)", tt.want, err, e.execd)
			}
		})
	}
}

func TestStatusOfAnInferredRepo(t *testing.T) {
	e := newEnv(t, inferredRemote)
	if err := e.app.Run(context.Background(), []string{"status", "--json"}); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Brains        []string       `json:"brains"`
		Projects      []string       `json:"projects"`
		Unmapped      bool           `json:"unmapped"`
		OwnerInferred bool           `json:"owner_inferred"`
		Identity      statusIdentity `json:"identity"`
		OK            bool           `json:"identity_ok"`
	}
	if err := json.Unmarshal(e.out.Bytes(), &got); err != nil {
		t.Fatalf("%v: %s", err, e.out)
	}
	if !got.OwnerInferred || got.Unmapped || got.Identity.Name != "work" || !got.OK ||
		!slices.Equal(got.Brains, []string{"cortex"}) || len(got.Projects) != 0 {
		t.Fatalf("status %+v", got)
	}

	e.out.Reset()
	if err := e.app.Run(context.Background(), []string{"status"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"cortex (repo not in projects.yaml: cortex only)", "from the repo's owner"} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, e.out)
		}
	}
}

func TestStatusJSONOfAMappedRepoIsNotInferred(t *testing.T) {
	e := newEnv(t, "https://github.com/work/app")
	if err := e.app.Run(context.Background(), []string{"status", "--json"}); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(e.out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["owner_inferred"] != false {
		t.Fatalf("owner_inferred = %v", got["owner_inferred"])
	}
}
