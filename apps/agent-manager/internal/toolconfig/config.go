package toolconfig

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/coco-papiyon/maatgen/apps/agent-manager/internal/protocol"
)

const DefaultRelativePath = "config/providers.json"

var (
	ErrProviderNotFound = errors.New("provider is not configured")
	ErrInvalidModels    = errors.New("invalid provider models")
)

//go:embed default.json
var defaultConfig []byte

type Config struct {
	Providers         []protocol.Provider   `json:"providers"`
	ManualCodexModels bool                  `json:"manualCodexModels,omitempty"`
	CommandApproval   CommandApprovalConfig `json:"commandApproval"`
	GitHub            GitHubConfig          `json:"github"`
	// Upstreams are this node's own outbound relay connections
	// (potentially several upper nodes at once), set from its "Server"
	// settings screen and persisted here so they survive restarts without
	// needing --upstream-url etc. again.
	Upstreams     []protocol.UpstreamConfig      `json:"upstreams"`
	UpstreamRetry protocol.UpstreamRetrySettings `json:"upstreamRetry"`
}

// GitHubConfig holds the credential and host allowlist GitHub monitoring
// (ADR-007) uses to authenticate against the GitHub API. Token is never
// logged or exposed to a Prompt. AllowedEnterpriseHosts lists the GitHub
// Enterprise hostnames, besides github.com, that
// gitworktree.ResolveGitHubRemote and the GitHub adapter may target. An
// entry may be a "*.example.com" wildcard to allow every subdomain (e.g.
// "*.ghe.com" for GitHub Enterprise Cloud with data residency, where each
// tenant gets its own "tenant.ghe.com" host).
type GitHubConfig struct {
	Token                  string   `json:"token"`
	AllowedEnterpriseHosts []string `json:"allowedEnterpriseHosts"`
}

type AllowedCommand struct {
	Argv []string `json:"argv"`
}

type ApprovalReviewerConfig struct {
	Provider        string            `json:"provider"`
	ModelByProvider map[string]string `json:"modelByProvider"`
	TimeoutSeconds  int               `json:"timeoutSeconds"`
	MinConfidence   float64           `json:"minConfidence"`
}

type CommandApprovalConfig struct {
	Enabled                     bool                   `json:"enabled"`
	AutoApproveMaxRisk          protocol.ApprovalRisk  `json:"autoApproveMaxRisk"`
	HumanResponseTimeoutSeconds int                    `json:"humanResponseTimeoutSeconds"`
	Reviewer                    ApprovalReviewerConfig `json:"reviewer"`
	AllowedCommands             []AllowedCommand       `json:"allowedCommands"`
}

func SaveAllowedCommand(path string, config *Config, argv []string) error {
	normalized := normalizeArgv(argv)
	if len(normalized) == 0 {
		return errors.New("allowed command argv is required")
	}
	for _, rule := range config.CommandApproval.AllowedCommands {
		if slices.Equal(rule.Argv, normalized) {
			return nil
		}
	}
	config.CommandApproval.AllowedCommands = append(config.CommandApproval.AllowedCommands, AllowedCommand{Argv: normalized})
	return writeConfigFile(path, config)
}

// SaveUpstreams persists this node's outbound relay connections (ADR-009,
// set from the "Server" settings screen) so the next startup reconnects
// automatically without CLI flags. The caller passes the full desired list
// (add/update/remove is expressed by the slice's contents), matching the
// same "replace the whole config section" pattern SaveGitHubConfig uses.
func SaveUpstreams(path string, config *Config, upstreams []protocol.UpstreamConfig) error {
	normalized := make([]protocol.UpstreamConfig, len(upstreams))
	for i, upstream := range upstreams {
		upstream.UpstreamURL = strings.TrimSpace(upstream.UpstreamURL)
		upstream.NodeID = strings.TrimSpace(upstream.NodeID)
		upstream.NodeName = strings.TrimSpace(upstream.NodeName)
		normalized[i] = upstream
	}
	config.Upstreams = normalized
	return writeConfigFile(path, config)
}

func SaveUpstreamRetry(path string, config *Config, settings protocol.UpstreamRetrySettings) error {
	previous := config.UpstreamRetry
	config.UpstreamRetry = settings
	if err := writeConfigFile(path, config); err != nil {
		config.UpstreamRetry = previous
		return err
	}
	return nil
}

// writeConfigFile atomically replaces the tool config file at path with
// config's current contents: encode, write to a sibling temp file with
// owner-only permissions, then rename into place. A crash mid-write leaves
// the previous file untouched rather than a half-written config.
func writeConfigFile(path string, config *Config) error {
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return fmt.Errorf("encode tool config: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create tool config directory: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".providers-*.json")
	if err != nil {
		return fmt.Errorf("create temporary tool config: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("protect temporary tool config: %w", err)
	}
	if _, err := temporary.Write(append(data, '\n')); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("write temporary tool config: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close temporary tool config: %w", err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("replace tool config: %w", err)
	}
	return nil
}

// normalizeHosts trims, lowercases, and deduplicates a list of hostnames,
// dropping empty entries.
func normalizeHosts(hosts []string) []string {
	result := make([]string, 0, len(hosts))
	seen := make(map[string]struct{}, len(hosts))
	for _, host := range hosts {
		host = strings.ToLower(strings.TrimSpace(host))
		if host == "" {
			continue
		}
		if _, exists := seen[host]; !exists {
			result = append(result, host)
			seen[host] = struct{}{}
		}
	}
	return result
}

func normalizeArgv(argv []string) []string {
	result := make([]string, 0, len(argv))
	for _, value := range argv {
		value = strings.TrimSpace(value)
		if value != "" {
			result = append(result, value)
		}
	}
	return result
}

func SaveDefaultModel(path string, config *Config, providerID protocol.AgentName, model string) error {
	index := slices.IndexFunc(config.Providers, func(provider protocol.Provider) bool { return provider.ID == providerID })
	if index < 0 {
		return ErrProviderNotFound
	}
	model = strings.TrimSpace(model)
	provider := config.Providers[index]
	provider.DefaultModel = model
	if model != "" && !slices.Contains(provider.Models, model) {
		provider.Models = append(slices.Clone(provider.Models), model)
	}
	return saveProvider(path, config, index, provider, config.ManualCodexModels)
}

func SaveProviderModels(path string, config *Config, providerID protocol.AgentName, models []string) (protocol.Provider, error) {
	index := slices.IndexFunc(config.Providers, func(provider protocol.Provider) bool { return provider.ID == providerID })
	if index < 0 {
		return protocol.Provider{}, ErrProviderNotFound
	}
	normalized, err := normalizeModels(models)
	if err != nil {
		return protocol.Provider{}, err
	}
	provider := config.Providers[index]
	provider.Models = normalized
	if !slices.Contains(normalized, provider.DefaultModel) {
		provider.DefaultModel = ""
	}
	if err := saveProvider(path, config, index, provider, config.ManualCodexModels || providerID == protocol.AgentCodex); err != nil {
		return protocol.Provider{}, err
	}
	return provider, nil
}

func saveProvider(path string, config *Config, index int, provider protocol.Provider, manualCodexModels bool) error {
	updated := *config
	updated.Providers = slices.Clone(config.Providers)
	updated.Providers[index] = provider
	updated.ManualCodexModels = manualCodexModels
	if err := writeConfigFile(path, &updated); err != nil {
		return err
	}
	config.Providers = updated.Providers
	config.ManualCodexModels = updated.ManualCodexModels
	return nil
}

func normalizeModels(models []string) ([]string, error) {
	normalized := make([]string, 0, len(models))
	seen := make(map[string]struct{}, len(models))
	for _, value := range models {
		model := strings.TrimSpace(value)
		if model == "" || strings.ContainsAny(model, "\r\n") {
			return nil, fmt.Errorf("%w: each model must be a nonempty, single-line identifier", ErrInvalidModels)
		}
		if _, exists := seen[model]; !exists {
			normalized = append(normalized, model)
			seen[model] = struct{}{}
		}
	}
	return normalized, nil
}

// SaveGitHubConfig persists the GitHub token and Enterprise host allowlist
// used by GitHub monitoring (ADR-007). It follows the same atomic
// write-then-rename pattern as the rest of this file so a crash mid-write
// cannot corrupt the config file the manager reads at startup.
func SaveGitHubConfig(path string, config *Config, token string, allowedEnterpriseHosts []string) error {
	config.GitHub.Token = strings.TrimSpace(token)
	config.GitHub.AllowedEnterpriseHosts = normalizeHosts(allowedEnterpriseHosts)
	return writeConfigFile(path, config)
}

// DiscoverCodexModels asks recent Codex binaries for their account-aware model
// catalog. The command is experimental, so callers must retain configured models
// as a fallback when this returns an error.
func DiscoverCodexModels(ctx context.Context, binaryName string) ([]string, error) {
	path, err := exec.LookPath(binaryName)
	if err != nil {
		return nil, err
	}
	output, err := exec.CommandContext(ctx, path, "debug", "models").Output()
	if err != nil {
		return nil, err
	}
	return parseModelCatalog(output)
}

// DiscoverGitHubToken reads the credential managed by GitHub CLI. It does not
// persist or log the token; callers should keep it in memory only.
func DiscoverGitHubToken(ctx context.Context, hostname string) (string, error) {
	path, err := exec.LookPath("gh")
	if err != nil {
		return "", fmt.Errorf("find gh: %w", err)
	}
	args := []string{"auth", "token"}
	if hostname = strings.TrimSpace(hostname); hostname != "" && hostname != "github.com" {
		args = append(args, "--hostname", hostname)
	}
	output, err := exec.CommandContext(ctx, path, args...).Output()
	if err != nil {
		return "", fmt.Errorf("read gh authentication: %w", err)
	}
	token := strings.TrimSpace(string(output))
	if token == "" {
		return "", errors.New("gh returned an empty GitHub token")
	}
	return token, nil
}

func ApplyCodexModels(config Config, models []string) Config {
	if len(models) == 0 {
		return config
	}
	for index := range config.Providers {
		if config.Providers[index].ID == protocol.AgentCodex {
			config.Providers[index].Models = append([]string(nil), models...)
			if !slices.Contains(models, config.Providers[index].DefaultModel) {
				config.Providers[index].DefaultModel = ""
			}
		}
	}
	return config
}

func parseModelCatalog(data []byte) ([]string, error) {
	var root any
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, err
	}
	var entries []any
	switch value := root.(type) {
	case []any:
		entries = value
	case map[string]any:
		for _, key := range []string{"models", "data"} {
			if list, ok := value[key].([]any); ok {
				entries = list
				break
			}
		}
	}
	models := make([]string, 0, len(entries))
	seen := map[string]struct{}{}
	for _, entry := range entries {
		item, ok := entry.(map[string]any)
		hidden, _ := item["hidden"].(bool)
		visibility, _ := item["visibility"].(string)
		if !ok || hidden || visibility == "hide" {
			continue
		}
		model := ""
		for _, key := range []string{"model", "slug", "id"} {
			if value, ok := item[key].(string); ok && strings.TrimSpace(value) != "" {
				model = strings.TrimSpace(value)
				break
			}
		}
		if model != "" {
			if _, exists := seen[model]; !exists {
				models = append(models, model)
				seen[model] = struct{}{}
			}
		}
	}
	if len(models) == 0 {
		return nil, errors.New("Codex model catalog did not contain visible models")
	}
	return models, nil
}

// Load resolves relativePath from the manager executable.
func Load(executablePath, relativePath string) (Config, string, error) {
	return LoadFrom(executablePath, relativePath, "")
}

// LoadFrom uses the working directory when the executable is a temporary go run binary.
func LoadFrom(executablePath, relativePath, workingDirectory string) (Config, string, error) {
	if filepath.IsAbs(relativePath) {
		return Config{}, "", errors.New("tool config path must be relative to the executable")
	}
	base := filepath.Dir(executablePath)
	if workingDirectory != "" && isGoRunExecutable(executablePath) {
		base = workingDirectory
	}
	path := filepath.Clean(filepath.Join(base, relativePath))
	rel, err := filepath.Rel(base, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return Config{}, "", errors.New("tool config path must stay under the executable directory")
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		data = defaultConfig
	} else if err != nil {
		return Config{}, path, fmt.Errorf("read tool config: %w", err)
	}
	config, err := parse(data)
	if err != nil {
		return Config{}, path, fmt.Errorf("load tool config %s: %w", path, err)
	}
	return config, path, nil
}

func isGoRunExecutable(executablePath string) bool {
	executablePath = filepath.Clean(executablePath)
	tempDir := filepath.Clean(os.TempDir())
	if rel, err := filepath.Rel(tempDir, executablePath); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}
	for _, part := range strings.Split(filepath.ToSlash(executablePath), "/") {
		if strings.HasPrefix(part, "go-build") {
			return true
		}
	}
	return false
}

func parse(data []byte) (Config, error) {
	approvalEnabled := true
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err == nil {
		if raw, ok := fields["commandApproval"]; ok {
			var approvalFields map[string]json.RawMessage
			if json.Unmarshal(raw, &approvalFields) == nil {
				if enabled, ok := approvalFields["enabled"]; ok {
					_ = json.Unmarshal(enabled, &approvalEnabled)
				}
			}
		}
	}
	var config Config
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return Config{}, err
	}
	config.CommandApproval.Enabled = approvalEnabled
	seen := make(map[protocol.AgentName]struct{}, len(config.Providers))
	for index := range config.Providers {
		provider := &config.Providers[index]
		provider.ID = protocol.AgentName(strings.TrimSpace(string(provider.ID)))
		provider.Label = strings.TrimSpace(provider.Label)
		if provider.ID == "" || provider.Label == "" {
			return Config{}, errors.New("provider id and label are required")
		}
		if _, exists := seen[provider.ID]; exists {
			return Config{}, fmt.Errorf("provider %q is duplicated", provider.ID)
		}
		seen[provider.ID] = struct{}{}
		models, err := normalizeModels(provider.Models)
		if err != nil {
			return Config{}, fmt.Errorf("provider %q: %w", provider.ID, err)
		}
		provider.Models = models
		provider.DefaultModel = strings.TrimSpace(provider.DefaultModel)
		if provider.DefaultModel != "" && !slices.Contains(provider.Models, provider.DefaultModel) {
			return Config{}, fmt.Errorf("provider %q default model is not configured", provider.ID)
		}
	}
	if _, ok := seen[protocol.AgentCodex]; !ok {
		return Config{}, errors.New("codex provider is required")
	}
	approval := &config.CommandApproval
	if approval.AutoApproveMaxRisk == "" {
		approval.AutoApproveMaxRisk = protocol.ApprovalRiskLow
	}
	if approval.AutoApproveMaxRisk != protocol.ApprovalRiskSafe && approval.AutoApproveMaxRisk != protocol.ApprovalRiskLow && approval.AutoApproveMaxRisk != protocol.ApprovalRiskHigh {
		return Config{}, errors.New("commandApproval.autoApproveMaxRisk must be safe, low, or high")
	}
	if approval.HumanResponseTimeoutSeconds == 0 {
		approval.HumanResponseTimeoutSeconds = 600
	}
	if approval.HumanResponseTimeoutSeconds < 1 || approval.HumanResponseTimeoutSeconds > 86400 {
		return Config{}, errors.New("commandApproval.humanResponseTimeoutSeconds is out of range")
	}
	if approval.Reviewer.Provider == "" {
		approval.Reviewer.Provider = "same-as-run"
	}
	if approval.Reviewer.Provider != "same-as-run" {
		return Config{}, errors.New("commandApproval.reviewer.provider must be same-as-run")
	}
	if approval.Reviewer.TimeoutSeconds == 0 {
		approval.Reviewer.TimeoutSeconds = 15
	}
	if approval.Reviewer.TimeoutSeconds < 1 || approval.Reviewer.TimeoutSeconds > 300 {
		return Config{}, errors.New("commandApproval.reviewer.timeoutSeconds is out of range")
	}
	if approval.Reviewer.MinConfidence == 0 {
		approval.Reviewer.MinConfidence = 0.8
	}
	if approval.Reviewer.MinConfidence < 0 || approval.Reviewer.MinConfidence > 1 {
		return Config{}, errors.New("commandApproval.reviewer.minConfidence must be between 0 and 1")
	}
	for index := range approval.AllowedCommands {
		approval.AllowedCommands[index].Argv = normalizeArgv(approval.AllowedCommands[index].Argv)
		if len(approval.AllowedCommands[index].Argv) == 0 {
			return Config{}, errors.New("commandApproval.allowedCommands argv is required")
		}
	}
	config.GitHub.Token = strings.TrimSpace(config.GitHub.Token)
	config.GitHub.AllowedEnterpriseHosts = normalizeHosts(config.GitHub.AllowedEnterpriseHosts)
	for providerID, model := range approval.Reviewer.ModelByProvider {
		model = strings.TrimSpace(model)
		// The approval reviewer can use a model outside the Run picker.
		_, found := seen[protocol.AgentName(providerID)]
		if model == "" || !found {
			return Config{}, fmt.Errorf("commandApproval reviewer model %q is not configured for provider %q", model, providerID)
		}
		approval.Reviewer.ModelByProvider[providerID] = model
	}
	return config, nil
}
