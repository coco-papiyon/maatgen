package toolconfig

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/coco-papiyon/maatgen/apps/agent-manager/internal/protocol"
)

func TestLoadRelativeToExecutable(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, "config")
	if err := os.Mkdir(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"providers":[{"id":"codex","label":"Codex CLI","models":["model-a","model-a","model-b"]}]}`)
	if err := os.WriteFile(filepath.Join(configDir, "providers.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	config, path, err := Load(filepath.Join(dir, "agent-manager.exe"), DefaultRelativePath)
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(configDir, "providers.json") || config.Providers[0].Label != "Codex CLI" || len(config.Providers[0].Models) != 2 {
		t.Fatalf("path = %q, config = %#v", path, config)
	}
	if !config.CommandApproval.Enabled {
		t.Fatal("command approval should default to enabled when an older config omits the section")
	}
}

func TestLoadUsesEmbeddedDefaultWhenFileIsMissing(t *testing.T) {
	config, _, err := Load(filepath.Join(t.TempDir(), "agent-manager"), DefaultRelativePath)
	if err != nil || len(config.Providers) != 3 || config.Providers[0].ID != "codex" || config.Providers[1].ID != "claude" || config.Providers[2].ID != "copilot" {
		t.Fatalf("config = %#v, err = %v", config, err)
	}
}

func TestLoadRejectsPathOutsideExecutableDirectory(t *testing.T) {
	if _, _, err := Load(filepath.Join(t.TempDir(), "agent-manager"), "../providers.json"); err == nil {
		t.Fatal("expected path validation error")
	}
}

func TestParseModelCatalog(t *testing.T) {
	models, err := parseModelCatalog([]byte(`{"models":[{"slug":"model-a"},{"model":"model-b"},{"id":"hidden","hidden":true},{"slug":"model-a"}]}`))
	if err != nil || len(models) != 2 || models[0] != "model-a" || models[1] != "model-b" {
		t.Fatalf("models = %#v, err = %v", models, err)
	}
}

func TestSaveDefaultModel(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config", "providers.json")
	config := Config{Providers: []protocol.Provider{{ID: protocol.AgentCodex, Label: "Codex", Models: []string{"model-a"}}}}
	if err := SaveDefaultModel(path, &config, protocol.AgentCodex, "model-b"); err != nil {
		t.Fatal(err)
	}
	loaded, _, err := Load(filepath.Join(dir, "agent-manager.exe"), DefaultRelativePath)
	if err != nil || loaded.Providers[0].DefaultModel != "model-b" || len(loaded.Providers[0].Models) != 2 {
		t.Fatalf("loaded = %#v, err = %v", loaded, err)
	}
}

func TestSaveProviderModelsPersistsListAndKeepsReviewer(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DefaultRelativePath)
	config := Config{
		Providers: []protocol.Provider{
			{ID: protocol.AgentCodex, Label: "Codex", Models: []string{"old", "shared"}, DefaultModel: "old"},
			{ID: protocol.AgentCopilot, Label: "Copilot", Models: []string{"auto"}, DefaultModel: "auto"},
		},
		CommandApproval: CommandApprovalConfig{Reviewer: ApprovalReviewerConfig{
			ModelByProvider: map[string]string{"codex": "old"},
		}},
	}
	updated, err := SaveProviderModels(path, &config, protocol.AgentCopilot, []string{" new ", "auto", "new"})
	if err != nil || !slices.Equal(updated.Models, []string{"new", "auto"}) || updated.DefaultModel != "auto" || config.ManualCodexModels {
		t.Fatalf("Copilot = %#v, manual Codex = %v, err = %v", updated, config.ManualCodexModels, err)
	}
	updated, err = SaveProviderModels(path, &config, protocol.AgentCodex, []string{"shared", "new"})
	if err != nil || !slices.Equal(updated.Models, []string{"shared", "new"}) || updated.DefaultModel != "" {
		t.Fatalf("Codex = %#v, err = %v", updated, err)
	}
	loaded, _, err := Load(filepath.Join(dir, "agent-manager.exe"), DefaultRelativePath)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.ManualCodexModels || loaded.CommandApproval.Reviewer.ModelByProvider["codex"] != "old" ||
		!slices.Equal(loaded.Providers[0].Models, updated.Models) || loaded.Providers[0].DefaultModel != "" ||
		!slices.Equal(loaded.Providers[1].Models, []string{"new", "auto"}) {
		t.Fatalf("persisted config = %#v", loaded)
	}
}

func TestSaveProviderModelsLeavesConfigIntactOnFailure(t *testing.T) {
	path := t.TempDir()
	config := Config{Providers: []protocol.Provider{{ID: protocol.AgentCodex, Label: "Codex", Models: []string{"old"}, DefaultModel: "old"}}}
	if _, err := SaveProviderModels(path, &config, protocol.AgentCodex, []string{" "}); !errors.Is(err, ErrInvalidModels) {
		t.Fatalf("blank model error = %v", err)
	}
	if _, err := SaveProviderModels(path, &config, protocol.AgentCodex, []string{"new"}); err == nil {
		t.Fatal("writing over a directory should fail")
	}
	if config.ManualCodexModels || !slices.Equal(config.Providers[0].Models, []string{"old"}) || config.Providers[0].DefaultModel != "old" {
		t.Fatalf("config was changed after a failed save: %#v", config)
	}
}

func TestSaveAllowedCommandPersistsNormalizedArgvWithoutDuplicates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config", "providers.json")
	config := Config{Providers: []protocol.Provider{{ID: protocol.AgentCodex, Label: "Codex", Models: []string{"model-a"}}}}
	if err := SaveAllowedCommand(path, &config, []string{" go ", "test", "*"}); err != nil {
		t.Fatal(err)
	}
	if err := SaveAllowedCommand(path, &config, []string{"go", "test", "*"}); err != nil {
		t.Fatal(err)
	}
	loaded, _, err := Load(filepath.Join(dir, "agent-manager.exe"), DefaultRelativePath)
	if err != nil || len(loaded.CommandApproval.AllowedCommands) != 1 {
		t.Fatalf("loaded = %#v, err = %v", loaded, err)
	}
	want := []string{"go", "test", "*"}
	for index := range want {
		if loaded.CommandApproval.AllowedCommands[0].Argv[index] != want[index] {
			t.Fatalf("argv = %#v", loaded.CommandApproval.AllowedCommands[0].Argv)
		}
	}
}

func TestSaveGitHubConfigNormalizesAndPersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config", "providers.json")
	config := Config{Providers: []protocol.Provider{{ID: protocol.AgentCodex, Label: "Codex", Models: []string{"model-a"}}}}
	if err := SaveGitHubConfig(path, &config, "  ghp_secret  ", []string{" GitHub.Example.com ", "github.example.com", ""}); err != nil {
		t.Fatal(err)
	}
	loaded, _, err := Load(filepath.Join(dir, "agent-manager.exe"), DefaultRelativePath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.GitHub.Token != "ghp_secret" {
		t.Fatalf("token = %q", loaded.GitHub.Token)
	}
	if want := []string{"github.example.com"}; len(loaded.GitHub.AllowedEnterpriseHosts) != 1 || loaded.GitHub.AllowedEnterpriseHosts[0] != want[0] {
		t.Fatalf("allowedEnterpriseHosts = %#v, want %#v (trimmed, lowercased, deduplicated)", loaded.GitHub.AllowedEnterpriseHosts, want)
	}
}

func TestSaveUpstreamsTrimsAndPersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config", "providers.json")
	config := Config{Providers: []protocol.Provider{{ID: protocol.AgentCodex, Label: "Codex", Models: []string{"model-a"}}}}
	upstreams := []protocol.UpstreamConfig{{
		ID: "upstream-1", Enabled: true, UpstreamURL: "  ws://upper-host:3101/api/relay/connect  ",
		NodeID: " linux-dev ", NodeName: "  Linux dev box  ", NodeToken: "secret-token",
	}}
	if err := SaveUpstreams(path, &config, upstreams); err != nil {
		t.Fatal(err)
	}
	loaded, _, err := Load(filepath.Join(dir, "agent-manager.exe"), DefaultRelativePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Upstreams) != 1 {
		t.Fatalf("loaded.Upstreams = %#v", loaded.Upstreams)
	}
	got := loaded.Upstreams[0]
	if got.ID != "upstream-1" || !got.Enabled || got.UpstreamURL != "ws://upper-host:3101/api/relay/connect" || got.NodeID != "linux-dev" || got.NodeName != "Linux dev box" || got.NodeToken != "secret-token" {
		t.Fatalf("loaded.Upstreams[0] = %#v", got)
	}
}

func TestSaveUpstreamRetryPersistsCommonSettings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config", "providers.json")
	config := Config{Providers: []protocol.Provider{{ID: protocol.AgentCodex, Label: "Codex", Models: []string{"model-a"}}}}
	settings := protocol.UpstreamRetrySettings{MaxFailures: 4, RetryIntervalMinutes: 7}
	if err := SaveUpstreamRetry(path, &config, settings); err != nil {
		t.Fatal(err)
	}
	loaded, _, err := Load(filepath.Join(dir, "agent-manager.exe"), DefaultRelativePath)
	if err != nil || loaded.UpstreamRetry != settings {
		t.Fatalf("loaded retry settings = %+v, err = %v", loaded.UpstreamRetry, err)
	}
}

func TestLoadFromUsesWorkingDirectoryForGoRunExecutable(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, "config")
	if err := os.Mkdir(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"providers":[{"id":"codex","label":"Codex","models":["model-a"]}]}`)
	if err := os.WriteFile(filepath.Join(configDir, "providers.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	config, path, err := LoadFrom(filepath.Join(os.TempDir(), "go-build123", "b001", "exe", "agent-manager.exe"), DefaultRelativePath, dir)
	if err != nil || path != filepath.Join(configDir, "providers.json") || config.Providers[0].Models[0] != "model-a" {
		t.Fatalf("path = %q, config = %#v, err = %v", path, config, err)
	}
}
