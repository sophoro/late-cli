package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoadConfig_MissingFileCreatesDefault(t *testing.T) {
	configRoot := t.TempDir()
	setUserConfigEnv(t, configRoot)

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg == nil {
		t.Fatal("LoadConfig() returned nil config")
	}
	if !cfg.EnabledTools["read_file"] || !cfg.EnabledTools["bash"] {
		t.Fatalf("LoadConfig() missing default enabled tools: %#v", cfg.EnabledTools)
	}

	configPath := lateConfigPath(t)
	if _, err := os.Stat(configPath); err != nil {
		t.Fatalf("expected config file to be created at %s: %v", configPath, err)
	}
	if cfg.OpenAIBaseURL != "" || cfg.OpenAIAPIKey != "" || cfg.OpenAIModel != "" {
		t.Fatal("expected default OpenAI fields to be empty")
	}

	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(filepath.Dir(configPath))
		if err != nil {
			t.Fatalf("failed to stat config directory: %v", err)
		}
		if got := dirInfo.Mode().Perm(); got != 0o700 {
			t.Fatalf("config dir permissions = %o, want %o", got, 0o700)
		}

		fileInfo, err := os.Stat(configPath)
		if err != nil {
			t.Fatalf("failed to stat config file: %v", err)
		}
		if got := fileInfo.Mode().Perm(); got != 0o600 {
			t.Fatalf("config file permissions = %o, want %o", got, 0o600)
		}
	}
}

func TestLoadConfig_ExistingFileTightensPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits are not reliably comparable on Windows")
	}

	configRoot := t.TempDir()
	setUserConfigEnv(t, configRoot)
	configPath := lateConfigPath(t)
	configDir := filepath.Dir(configPath)

	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte(`{"enabled_tools":{"bash":true}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg == nil {
		t.Fatal("LoadConfig() returned nil config")
	}

	dirInfo, err := os.Stat(configDir)
	if err != nil {
		t.Fatalf("failed to stat config directory: %v", err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("config dir permissions = %o, want %o", got, 0o700)
	}

	fileInfo, err := os.Stat(configPath)
	if err != nil {
		t.Fatalf("failed to stat config file: %v", err)
	}
	if got := fileInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("config file permissions = %o, want %o", got, 0o600)
	}
}

func TestLoadConfig_ParsesLegacyConfig(t *testing.T) {
	configRoot := t.TempDir()
	setUserConfigEnv(t, configRoot)
	configPath := lateConfigPath(t)

	if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte(`{"enabled_tools":{"bash":false,"read_file":true}}`), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.EnabledTools["bash"] {
		t.Fatal("expected bash to be disabled from legacy config")
	}
	if !cfg.EnabledTools["read_file"] {
		t.Fatal("expected read_file to remain enabled from legacy config")
	}
	if cfg.OpenAIBaseURL != "" || cfg.OpenAIAPIKey != "" || cfg.OpenAIModel != "" {
		t.Fatal("expected legacy config to leave OpenAI fields empty")
	}
}

func TestLoadConfig_ParsesOpenAIFields(t *testing.T) {
	configRoot := t.TempDir()
	setUserConfigEnv(t, configRoot)
	configPath := lateConfigPath(t)

	if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
		t.Fatal(err)
	}
	content := `{
		"enabled_tools": {"bash": true},
		"openai_base_url": "https://example.test/v1",
		"openai_api_key": "secret",
		"openai_model": "gpt-test",
		"late_subagent_base_url": "https://subagent.example/v1",
		"late_subagent_api_key": "sub-secret",
		"late_subagent_model": "qwen-sub"
	}`
	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.OpenAIBaseURL != "https://example.test/v1" {
		t.Fatalf("OpenAIBaseURL = %q", cfg.OpenAIBaseURL)
	}
	if cfg.OpenAIAPIKey != "secret" {
		t.Fatalf("OpenAIAPIKey = %q", cfg.OpenAIAPIKey)
	}
	if cfg.OpenAIModel != "gpt-test" {
		t.Fatalf("OpenAIModel = %q", cfg.OpenAIModel)
	}
	if cfg.LateSubagentBaseURL != "https://subagent.example/v1" {
		t.Fatalf("LateSubagentBaseURL = %q", cfg.LateSubagentBaseURL)
	}
	if cfg.LateSubagentAPIKey != "sub-secret" {
		t.Fatalf("LateSubagentAPIKey = %q", cfg.LateSubagentAPIKey)
	}
	if cfg.LateSubagentModel != "qwen-sub" {
		t.Fatalf("LateSubagentModel = %q", cfg.LateSubagentModel)
	}
}

func TestLoadConfig_OpenAIOnlyConfigDefaultsEnabledTools(t *testing.T) {
	configRoot := t.TempDir()
	setUserConfigEnv(t, configRoot)
	configPath := lateConfigPath(t)

	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatal(err)
	}
	content := `{
		"openai_base_url": "https://example.test/v1",
		"openai_api_key": "secret",
		"openai_model": "gpt-test"
	}`
	if err := os.WriteFile(configPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg == nil {
		t.Fatal("LoadConfig() returned nil config")
	}

	if cfg.OpenAIBaseURL != "https://example.test/v1" {
		t.Fatalf("OpenAIBaseURL = %q", cfg.OpenAIBaseURL)
	}
	if cfg.OpenAIAPIKey != "secret" {
		t.Fatalf("OpenAIAPIKey = %q", cfg.OpenAIAPIKey)
	}
	if cfg.OpenAIModel != "gpt-test" {
		t.Fatalf("OpenAIModel = %q", cfg.OpenAIModel)
	}

	if cfg.EnabledTools == nil {
		t.Fatal("EnabledTools is nil")
	}

	for toolName, wantEnabled := range defaultConfig().EnabledTools {
		gotEnabled, ok := cfg.EnabledTools[toolName]
		if !ok {
			t.Fatalf("expected default tool %q to be present", toolName)
		}
		if gotEnabled != wantEnabled {
			t.Fatalf("EnabledTools[%q] = %v, want %v", toolName, gotEnabled, wantEnabled)
		}
	}
}

func TestLoadConfig_MalformedFileFallsBackWithError(t *testing.T) {
	configRoot := t.TempDir()
	setUserConfigEnv(t, configRoot)
	configPath := lateConfigPath(t)

	if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte(`{"enabled_tools":`), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig()
	if err == nil {
		t.Fatal("expected parse error for malformed config")
	}
	if cfg == nil {
		t.Fatal("expected fallback config despite parse error")
	}
	if !cfg.EnabledTools["write_file"] || !cfg.EnabledTools["target_edit"] {
		t.Fatalf("expected fallback default tools, got %#v", cfg.EnabledTools)
	}
}

func TestLoadConfig_ReadErrorFallsBackWithError(t *testing.T) {
	configRoot := t.TempDir()
	setUserConfigEnv(t, configRoot)
	configPath := lateConfigPath(t)

	if err := os.MkdirAll(configPath, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig()
	if err == nil {
		t.Fatal("expected read error when config path is a directory")
	}
	if cfg == nil {
		t.Fatal("expected fallback config despite read error")
	}
	if !cfg.EnabledTools["read_file"] || !cfg.EnabledTools["bash"] {
		t.Fatalf("expected fallback default tools, got %#v", cfg.EnabledTools)
	}
}

func TestLoadConfig_DefaultCreateFailureFallsBackWithError(t *testing.T) {
	configRoot := t.TempDir()
	blockingPath := filepath.Join(configRoot, "not-a-dir")
	if err := os.WriteFile(blockingPath, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}

	setUserConfigEnv(t, blockingPath)

	cfg, err := LoadConfig()
	if err == nil {
		t.Fatal("expected error when config directory cannot be created")
	}
	if cfg == nil {
		t.Fatal("expected fallback config despite creation failure")
	}
	if !cfg.EnabledTools["read_file"] || !cfg.EnabledTools["bash"] {
		t.Fatalf("expected fallback default tools, got %#v", cfg.EnabledTools)
	}
}

func setUserConfigEnv(t *testing.T, configRoot string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", configRoot)
	t.Setenv("APPDATA", configRoot)
	if runtime.GOOS != "windows" {
		t.Setenv("HOME", configRoot)
	}
}

func lateConfigPath(t *testing.T) string {
	t.Helper()

	configDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("UserConfigDir() error = %v", err)
	}

	return filepath.Join(configDir, "late", "config.json")
}

func TestResolveOpenAISettings(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *Config
		env     map[string]string
		present map[string]bool
		want    OpenAISettings
	}{
		{
			name: "env only",
			env: map[string]string{
				"OPENAI_BASE_URL": "https://env.example",
				"OPENAI_API_KEY":  "env-key",
				"OPENAI_MODEL":    "env-model",
			},
			present: map[string]bool{
				"OPENAI_BASE_URL": true,
				"OPENAI_API_KEY":  true,
				"OPENAI_MODEL":    true,
			},
			want: OpenAISettings{BaseURL: "https://env.example", APIKey: "env-key", Model: "env-model"},
		},
		{
			name: "config only",
			cfg: &Config{
				OpenAIBaseURL: "https://config.example",
				OpenAIAPIKey:  "config-key",
				OpenAIModel:   "config-model",
			},
			want: OpenAISettings{BaseURL: "https://config.example", APIKey: "config-key", Model: "config-model"},
		},
		{
			name: "env wins over config",
			cfg: &Config{
				OpenAIBaseURL: "https://config.example",
				OpenAIAPIKey:  "config-key",
				OpenAIModel:   "config-model",
			},
			env: map[string]string{
				"OPENAI_BASE_URL": "https://env.example",
				"OPENAI_API_KEY":  "env-key",
				"OPENAI_MODEL":    "env-model",
			},
			present: map[string]bool{
				"OPENAI_BASE_URL": true,
				"OPENAI_API_KEY":  true,
				"OPENAI_MODEL":    true,
			},
			want: OpenAISettings{BaseURL: "https://env.example", APIKey: "env-key", Model: "env-model"},
		},
		{
			name: "none set uses default URL",
			want: OpenAISettings{BaseURL: DefaultOpenAIBaseURL},
		},
		{
			name: "empty env falls back to config",
			cfg: &Config{
				OpenAIBaseURL: "https://config.example",
				OpenAIAPIKey:  "config-key",
				OpenAIModel:   "config-model",
			},
			env: map[string]string{
				"OPENAI_BASE_URL": "",
				"OPENAI_API_KEY":  "",
				"OPENAI_MODEL":    "",
			},
			present: map[string]bool{
				"OPENAI_BASE_URL": true,
				"OPENAI_API_KEY":  true,
				"OPENAI_MODEL":    true,
			},
			want: OpenAISettings{BaseURL: "https://config.example", APIKey: "config-key", Model: "config-model"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveOpenAISettingsWithEnv(tt.cfg, func(key string) (string, bool) {
				value, ok := tt.env[key]
				if tt.present != nil {
					ok = tt.present[key]
				}
				return value, ok
			})

			if got.BaseURL != tt.want.BaseURL {
				t.Fatalf("BaseURL = %q, want %q", got.BaseURL, tt.want.BaseURL)
			}
			if got.APIKey != tt.want.APIKey {
				t.Fatalf("APIKey = %q, want %q", got.APIKey, tt.want.APIKey)
			}
			if got.Model != tt.want.Model {
				t.Fatalf("Model = %q, want %q", got.Model, tt.want.Model)
			}
		})
	}
}

func TestResolveSubagentSettings(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *Config
		openAI  OpenAISettings
		env     map[string]string
		present map[string]bool
		want    SubagentSettings
	}{
		{
			name:   "env only",
			openAI: OpenAISettings{BaseURL: "https://openai.example", APIKey: "openai-key", Model: "openai-model"},
			env: map[string]string{
				"LATE_SUBAGENT_BASE_URL": "https://env-sub.example",
				"LATE_SUBAGENT_API_KEY":  "env-sub-key",
				"LATE_SUBAGENT_MODEL":    "env-sub-model",
			},
			present: map[string]bool{
				"LATE_SUBAGENT_BASE_URL": true,
				"LATE_SUBAGENT_API_KEY":  true,
				"LATE_SUBAGENT_MODEL":    true,
			},
			want: SubagentSettings{BaseURL: "https://env-sub.example", APIKey: "env-sub-key", Model: "env-sub-model"},
		},
		{
			name: "config only",
			cfg: &Config{
				LateSubagentBaseURL: "https://config-sub.example",
				LateSubagentAPIKey:  "config-sub-key",
				LateSubagentModel:   "config-sub-model",
			},
			openAI: OpenAISettings{BaseURL: "https://openai.example", APIKey: "openai-key", Model: "openai-model"},
			want:   SubagentSettings{BaseURL: "https://config-sub.example", APIKey: "config-sub-key", Model: "config-sub-model"},
		},
		{
			name: "env wins over config",
			cfg: &Config{
				LateSubagentBaseURL: "https://config-sub.example",
				LateSubagentAPIKey:  "config-sub-key",
				LateSubagentModel:   "config-sub-model",
			},
			openAI: OpenAISettings{BaseURL: "https://openai.example", APIKey: "openai-key", Model: "openai-model"},
			env: map[string]string{
				"LATE_SUBAGENT_BASE_URL": "https://env-sub.example",
				"LATE_SUBAGENT_API_KEY":  "env-sub-key",
				"LATE_SUBAGENT_MODEL":    "env-sub-model",
			},
			present: map[string]bool{
				"LATE_SUBAGENT_BASE_URL": true,
				"LATE_SUBAGENT_API_KEY":  true,
				"LATE_SUBAGENT_MODEL":    true,
			},
			want: SubagentSettings{BaseURL: "https://env-sub.example", APIKey: "env-sub-key", Model: "env-sub-model"},
		},
		{
			name: "empty env falls back to config",
			cfg: &Config{
				LateSubagentBaseURL: "https://config-sub.example",
				LateSubagentAPIKey:  "config-sub-key",
				LateSubagentModel:   "config-sub-model",
			},
			openAI: OpenAISettings{BaseURL: "https://openai.example", APIKey: "openai-key", Model: "openai-model"},
			env: map[string]string{
				"LATE_SUBAGENT_BASE_URL": "",
				"LATE_SUBAGENT_API_KEY":  "",
				"LATE_SUBAGENT_MODEL":    "",
			},
			present: map[string]bool{
				"LATE_SUBAGENT_BASE_URL": true,
				"LATE_SUBAGENT_API_KEY":  true,
				"LATE_SUBAGENT_MODEL":    true,
			},
			want: SubagentSettings{BaseURL: "https://config-sub.example", APIKey: "config-sub-key", Model: "config-sub-model"},
		},
		{
			name: "openai fallback for base and api key",
			cfg: &Config{
				LateSubagentModel: "config-sub-model",
			},
			openAI: OpenAISettings{BaseURL: "https://openai.example", APIKey: "openai-key", Model: "openai-model"},
			want:   SubagentSettings{BaseURL: "https://openai.example", APIKey: "openai-key", Model: "config-sub-model"},
		},
		{
			name:   "openai fallback for model",
			openAI: OpenAISettings{BaseURL: "https://openai.example", APIKey: "openai-key", Model: "openai-model"},
			want:   SubagentSettings{BaseURL: "https://openai.example", APIKey: "openai-key", Model: "openai-model"},
		},
		{
			name: "legacy config support",
			cfg: &Config{
				SubagentBaseURL: "https://legacy-sub.example",
				SubagentAPIKey:  "legacy-sub-key",
				SubagentModel:   "legacy-sub-model",
			},
			openAI: OpenAISettings{BaseURL: "https://openai.example", APIKey: "openai-key", Model: "openai-model"},
			want:   SubagentSettings{BaseURL: "https://legacy-sub.example", APIKey: "legacy-sub-key", Model: "legacy-sub-model"},
		},
		{
			name: "new config overrides legacy",
			cfg: &Config{
				SubagentBaseURL:     "https://legacy-sub.example",
				LateSubagentBaseURL: "https://new-sub.example",
			},
			openAI: OpenAISettings{BaseURL: "https://openai.example", APIKey: "openai-key", Model: "openai-model"},
			want:   SubagentSettings{BaseURL: "https://new-sub.example", APIKey: "openai-key", Model: "openai-model"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveSubagentSettingsWithEnv(tt.cfg, tt.openAI, func(key string) (string, bool) {
				value, ok := tt.env[key]
				if tt.present != nil {
					ok = tt.present[key]
				}
				return value, ok
			})

			if got.BaseURL != tt.want.BaseURL {
				t.Fatalf("BaseURL = %q, want %q", got.BaseURL, tt.want.BaseURL)
			}
			if got.APIKey != tt.want.APIKey {
				t.Fatalf("APIKey = %q, want %q", got.APIKey, tt.want.APIKey)
			}
			if got.Model != tt.want.Model {
				t.Fatalf("Model = %q, want %q", got.Model, tt.want.Model)
			}
		})
	}
}

func TestResolveSaveSubagentHistories(t *testing.T) {
	enabled := true
	disabled := false
	tests := []struct {
		name            string
		cfg             *Config
		cliExplicit     bool
		cliValue        bool
		savedPreference *bool
		want            bool
	}{
		{
			name:            "explicit flag on wins over config off",
			cfg:             &Config{SaveSubagentHistories: false},
			cliExplicit:     true,
			cliValue:        true,
			savedPreference: &disabled,
			want:            true,
		},
		{
			name:            "explicit flag off wins over config on",
			cfg:             &Config{SaveSubagentHistories: true},
			cliExplicit:     true,
			cliValue:        false,
			savedPreference: &enabled,
			want:            false,
		},
		{
			name:            "saved preference wins over config",
			cfg:             &Config{SaveSubagentHistories: true},
			savedPreference: &disabled,
			want:            false,
		},
		{
			name:            "saved enabled preference wins over config",
			cfg:             &Config{SaveSubagentHistories: false},
			savedPreference: &enabled,
			want:            true,
		},
		{
			name:        "no flag uses config on",
			cfg:         &Config{SaveSubagentHistories: true},
			cliExplicit: false,
			cliValue:    false,
			want:        true,
		},
		{
			name:        "no flag uses config off",
			cfg:         &Config{SaveSubagentHistories: false},
			cliExplicit: false,
			cliValue:    false,
			want:        false,
		},
		{
			name:        "no flag and nil config defaults to off",
			cfg:         nil,
			cliExplicit: false,
			cliValue:    false,
			want:        false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ResolveSaveSubagentHistories(tt.cfg, tt.cliExplicit, tt.cliValue, tt.savedPreference); got != tt.want {
				t.Fatalf("ResolveSaveSubagentHistories() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestResolveAutoSwitchViewOnSpawn(t *testing.T) {
	tests := []struct {
		name        string
		cfg         *Config
		cliExplicit bool
		cliValue    bool
		want        bool
	}{
		{
			name:        "explicit flag on wins over config off",
			cfg:         &Config{AutoSwitchViewOnSpawn: false},
			cliExplicit: true,
			cliValue:    true,
			want:        true,
		},
		{
			name:        "explicit flag off wins over config on",
			cfg:         &Config{AutoSwitchViewOnSpawn: true},
			cliExplicit: true,
			cliValue:    false,
			want:        false,
		},
		{
			name:        "no flag uses config on",
			cfg:         &Config{AutoSwitchViewOnSpawn: true},
			cliExplicit: false,
			cliValue:    false,
			want:        true,
		},
		{
			name:        "no flag uses config off",
			cfg:         &Config{AutoSwitchViewOnSpawn: false},
			cliExplicit: false,
			cliValue:    false,
			want:        false,
		},
		{
			name:        "no flag and nil config defaults to off",
			cfg:         nil,
			cliExplicit: false,
			cliValue:    false,
			want:        false,
		},
		{
			name:        "explicit flag on with nil config",
			cfg:         nil,
			cliExplicit: true,
			cliValue:    true,
			want:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ResolveAutoSwitchViewOnSpawn(tt.cfg, tt.cliExplicit, tt.cliValue); got != tt.want {
				t.Fatalf("ResolveAutoSwitchViewOnSpawn() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestConfig_GetModelForAgent(t *testing.T) {
	cfg := &Config{
		Models: []ModelSetting{
			{URL: "http://localhost:9931", Key: "key-1", Model: "model-1"},
			{URL: "http://localhost:9090", Key: "key-2", Model: "model-2"},
		},
		AgentModels: map[string]string{
			"orchestrator": "model-1",
			"coder":        "model-2",
			"unknown":      "model-3",
		},
	}

	tests := []struct {
		agentType string
		wantModel string
		wantOk    bool
	}{
		{"orchestrator", "model-1", true},
		{"coder", "model-2", true},
		{"unknown", "", false},
		{"missing", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.agentType, func(t *testing.T) {
			got, ok := cfg.GetModelForAgent(tt.agentType)
			if ok != tt.wantOk {
				t.Errorf("GetModelForAgent(%q) ok = %v, want %v", tt.agentType, ok, tt.wantOk)
			}
			if ok && got.Model != tt.wantModel {
				t.Errorf("GetModelForAgent(%q) got model = %q, want %q", tt.agentType, got.Model, tt.wantModel)
			}
		})
	}
}

func TestConfig_CompactionModeFor(t *testing.T) {
	tests := []struct {
		name         string
		cfg          *Config
		subagentMode string
		globalMode   string
		want         string
		// wantWarning: empty means the warning must be empty; otherwise the
		// warning must contain each substring.
		wantWarning []string
	}{
		{
			name:         "unset subagent key follows the global",
			cfg:          &Config{},
			subagentMode: "",
			globalMode:   CompactionModeShadow,
			want:         CompactionModeShadow,
		},
		{
			name:         "nil config with unset key follows the global",
			cfg:          nil,
			subagentMode: "",
			globalMode:   CompactionModeEnabled,
			want:         CompactionModeEnabled,
		},
		{
			name:         "valid value wins over the global",
			cfg:          &Config{SubagentCompactionMode: CompactionModeEnabled},
			subagentMode: CompactionModeEnabled,
			globalMode:   CompactionModeShadow,
			want:         CompactionModeEnabled,
		},
		{
			name:         "off wins over the global",
			cfg:          &Config{SubagentCompactionMode: CompactionModeOff},
			subagentMode: CompactionModeOff,
			globalMode:   CompactionModeEnabled,
			want:         CompactionModeOff,
		},
		{
			name:         "same value as the global is not a warning",
			cfg:          &Config{SubagentCompactionMode: CompactionModeShadow},
			subagentMode: CompactionModeShadow,
			globalMode:   CompactionModeShadow,
			want:         CompactionModeShadow,
		},
		{
			name:         "invalid value falls back to the global with a warning",
			cfg:          &Config{SubagentCompactionMode: "aggressive"},
			subagentMode: "aggressive",
			globalMode:   CompactionModeShadow,
			want:         CompactionModeShadow,
			wantWarning: []string{"invalid", "subagent-compaction-mode", "aggressive",
				CompactionModeOff, CompactionModeShadow, CompactionModeEnabled},
		},
		{
			name:         "global off with the key unset stays off",
			cfg:          &Config{CompactionMode: CompactionModeOff},
			subagentMode: "",
			globalMode:   CompactionModeOff,
			want:         CompactionModeOff,
		},
		{
			name:         "global shadow with the key enabled is enabled (documented default intent)",
			cfg:          &Config{CompactionMode: CompactionModeShadow, SubagentCompactionMode: CompactionModeEnabled},
			subagentMode: CompactionModeEnabled,
			globalMode:   CompactionModeShadow,
			want:         CompactionModeEnabled,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, warning := CompactionModeFor(tt.cfg, tt.subagentMode, tt.globalMode)
			if got != tt.want {
				t.Fatalf("CompactionModeFor() = %q, want %q", got, tt.want)
			}
			assertResolverWarning(t, warning, tt.wantWarning)
		})
	}
}

func TestConfig_ResolveShowTodoPane(t *testing.T) {
	closed := false
	open := true

	var absentEntry Config
	if err := json.Unmarshal([]byte(`{"theme":"late"}`), &absentEntry); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}

	tests := []struct {
		name      string
		cfg       *Config
		wantStart bool
		wantAuto  bool
	}{
		{"nil config: closed, opens by itself", nil, false, true},
		{"absent entry: closed, opens by itself", &absentEntry, false, true},
		{"zero-value config: closed, opens by itself", &Config{}, false, true},
		{"explicit false: closed, never opens by itself", &Config{ShowTodoPane: &closed}, false, false},
		{"explicit true: open from the start", &Config{ShowTodoPane: &open}, true, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.ResolveShowTodoPane(); got != tt.wantStart {
				t.Errorf("ResolveShowTodoPane() = %v, want %v", got, tt.wantStart)
			}
			if got := tt.cfg.AutoOpenTodoPane(); got != tt.wantAuto {
				t.Errorf("AutoOpenTodoPane() = %v, want %v", got, tt.wantAuto)
			}
		})
	}
}

func TestConfig_GetModelForAgentUsesStableID(t *testing.T) {
	cfg := &Config{
		Models: []ModelSetting{
			{ID: "provider-a", URL: "https://a.example/v1", Model: "shared-model"},
			{ID: "provider-b", URL: "https://b.example/v1", Model: "shared-model"},
		},
		AgentModels: map[string]string{"orchestrator": "provider-b"},
	}

	got, ok := cfg.GetModelForAgent("orchestrator")
	if !ok {
		t.Fatal("expected model setting to resolve")
	}
	if got.URL != "https://b.example/v1" {
		t.Fatalf("resolved URL = %q, want provider B", got.URL)
	}
}

func TestSaveConfigAtomicallyReplacesFile(t *testing.T) {
	configRoot := t.TempDir()
	setUserConfigEnv(t, configRoot)

	if _, err := LoadConfig(); err != nil {
		t.Fatal(err)
	}
	configPath := lateConfigPath(t)
	before, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &Config{OpenAIModel: "replacement-model"}
	if err := SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig() error = %v", err)
	}

	after, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && os.SameFile(before, after) {
		t.Fatal("config file was modified in place instead of atomically replaced")
	}
	if runtime.GOOS != "windows" && after.Mode().Perm() != configFilePerm {
		t.Fatalf("config file permissions = %o, want %o", after.Mode().Perm(), configFilePerm)
	}

	loaded, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.OpenAIModel != "replacement-model" {
		t.Fatalf("saved model = %q, want replacement-model", loaded.OpenAIModel)
	}

	entries, err := os.ReadDir(filepath.Dir(configPath))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ".tmp" {
			t.Fatalf("temporary config was not cleaned up: %s", entry.Name())
		}
	}
}

func TestResolvePermissionMode(t *testing.T) {
	tests := []struct {
		name             string
		cfg              *Config
		askFlag          bool
		unsupervisedFlag bool
		wantMode         string
		// wantWarning nil: warning must be empty; non-nil: warning must
		// contain each substring.
		wantWarning     []string
		wantErr         bool
		wantErrContains string
	}{
		{
			name:     "no flags, empty config, nil cfg",
			cfg:      nil,
			wantMode: PermissionModeAskForUserApproval,
		},
		{
			name:     "no flags, empty config value",
			cfg:      &Config{PermissionMode: ""},
			wantMode: PermissionModeAskForUserApproval,
		},
		{
			name:     "ask flag alone",
			askFlag:  true,
			wantMode: PermissionModeAskForUserApproval,
		},
		{
			name:             "unsupervised flag alone",
			unsupervisedFlag: true,
			wantMode:         PermissionModeUnsupervised,
		},
		{
			name:     "ask flag overrides unsupervised config",
			cfg:      &Config{PermissionMode: PermissionModeUnsupervised},
			askFlag:  true,
			wantMode: PermissionModeAskForUserApproval,
		},
		{
			name:             "unsupervised flag overrides ask config",
			cfg:              &Config{PermissionMode: PermissionModeAskForUserApproval},
			unsupervisedFlag: true,
			wantMode:         PermissionModeUnsupervised,
		},
		{
			name:     "config value: ask-for-user-approval respected",
			cfg:      &Config{PermissionMode: PermissionModeAskForUserApproval},
			wantMode: PermissionModeAskForUserApproval,
		},
		{
			name:     "config value: i-promise-i-have-backups-and-will-not-file-issues respected",
			cfg:      &Config{PermissionMode: PermissionModeUnsupervised},
			wantMode: PermissionModeUnsupervised,
		},
		{
			name:        "invalid config value falls back to default with warning",
			cfg:         &Config{PermissionMode: "yolo"},
			wantMode:    PermissionModeAskForUserApproval,
			wantWarning: []string{"invalid", "yolo"},
		},
		{
			name:             "two flags set is an error",
			askFlag:          true,
			unsupervisedFlag: true,
			wantErr:          true,
			wantErrContains:  "mutually exclusive",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mode, warning, err := ResolvePermissionMode(tt.cfg, tt.askFlag, tt.unsupervisedFlag)

			if tt.wantErr {
				if err == nil {
					t.Fatal("ResolvePermissionMode() expected an error, got nil")
				}
				if tt.wantErrContains != "" && !strings.Contains(err.Error(), tt.wantErrContains) {
					t.Fatalf("ResolvePermissionMode() error = %q, want it to contain %q", err.Error(), tt.wantErrContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolvePermissionMode() error = %v, want nil", err)
			}
			if mode != tt.wantMode {
				t.Fatalf("ResolvePermissionMode() mode = %q, want %q", mode, tt.wantMode)
			}
			if len(tt.wantWarning) == 0 {
				if warning != "" {
					t.Fatalf("ResolvePermissionMode() warning = %q, want empty", warning)
				}
				return
			}
			if warning == "" {
				t.Fatal("ResolvePermissionMode() warning is empty, want a warning")
			}
			for _, substring := range tt.wantWarning {
				if !strings.Contains(warning, substring) {
					t.Fatalf("ResolvePermissionMode() warning = %q, want it to contain %q", warning, substring)
				}
			}
		})
	}
}

func TestResolveCompactionThreshold(t *testing.T) {
	cases := []struct {
		name        string
		cfg         *Config
		want        int
		wantWarning []string
	}{
		{
			name: "nil config uses default",
			cfg:  nil,
			want: DefaultCompactionThresholdPercent,
		},
		{
			name: "unset uses default",
			cfg:  &Config{},
			want: DefaultCompactionThresholdPercent,
		},
		{
			name: "valid value honored",
			cfg:  &Config{CompactionThresholdPercent: 65},
			want: 65,
		},
		{
			name: "one is valid",
			cfg:  &Config{CompactionThresholdPercent: 1},
			want: 1,
		},
		{
			name: "hundred is valid",
			cfg:  &Config{CompactionThresholdPercent: 100},
			want: 100,
		},
		{
			name:        "negative value invalid",
			cfg:         &Config{CompactionThresholdPercent: -5},
			want:        DefaultCompactionThresholdPercent,
			wantWarning: []string{"invalid", "-5"},
		},
		{
			name:        "over hundred invalid",
			cfg:         &Config{CompactionThresholdPercent: 250},
			want:        DefaultCompactionThresholdPercent,
			wantWarning: []string{"invalid", "250"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, warning := ResolveCompactionThreshold(tc.cfg)
			if got != tc.want {
				t.Fatalf("ResolveCompactionThreshold() = %d, want %d", got, tc.want)
			}
			if len(tc.wantWarning) == 0 {
				if warning != "" {
					t.Fatalf("warning = %q, want empty", warning)
				}
				return
			}
			if warning == "" {
				t.Fatal("warning is empty, want a warning")
			}
			for _, substring := range tc.wantWarning {
				if !strings.Contains(warning, substring) {
					t.Fatalf("warning = %q, want it to contain %q", warning, substring)
				}
			}
		})
	}
}

// TestResolveCompactionMode mirrors TestResolveCompactionThreshold: the
// staged rollout modes validate to off|shadow|enabled, empty means the
// default (shadow), and anything else warns and falls back to the default.
func TestResolveCompactionMode(t *testing.T) {
	cases := []struct {
		name        string
		cfg         *Config
		want        string
		wantWarning []string
	}{
		{
			name: "nil config uses default",
			cfg:  nil,
			want: DefaultCompactionMode,
		},
		{
			name: "unset uses default",
			cfg:  &Config{},
			want: DefaultCompactionMode,
		},
		{
			name: "off honored",
			cfg:  &Config{CompactionMode: CompactionModeOff},
			want: CompactionModeOff,
		},
		{
			name: "shadow honored",
			cfg:  &Config{CompactionMode: CompactionModeShadow},
			want: CompactionModeShadow,
		},
		{
			name: "enabled honored",
			cfg:  &Config{CompactionMode: CompactionModeEnabled},
			want: CompactionModeEnabled,
		},
		{
			name:        "invalid value warns and falls back",
			cfg:         &Config{CompactionMode: "aggressive"},
			want:        DefaultCompactionMode,
			wantWarning: []string{"invalid", "aggressive", DefaultCompactionMode},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, warning := ResolveCompactionMode(tc.cfg)
			if got != tc.want {
				t.Fatalf("ResolveCompactionMode() = %q, want %q", got, tc.want)
			}
			if len(tc.wantWarning) == 0 {
				if warning != "" {
					t.Fatalf("warning = %q, want empty", warning)
				}
				return
			}
			if warning == "" {
				t.Fatal("warning is empty, want a warning")
			}
			for _, substring := range tc.wantWarning {
				if !strings.Contains(warning, substring) {
					t.Fatalf("warning = %q, want it to contain %q", warning, substring)
				}
			}
		})
	}

	for _, valid := range []string{CompactionModeOff, CompactionModeShadow, CompactionModeEnabled} {
		if !IsValidCompactionMode(valid) {
			t.Errorf("IsValidCompactionMode(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{"", "Aggressive", "shadow ", "elided"} {
		if IsValidCompactionMode(invalid) {
			t.Errorf("IsValidCompactionMode(%q) = true, want false", invalid)
		}
	}
}

// TestResolveCompactionDegrade mirrors TestResolveCompactionMode: the degrade
// ladder validates to lossy|off, empty means the default (lossy), and anything
// else warns and falls back — with the warning naming the rejected value and
// the key to fix.
func TestResolveCompactionDegrade(t *testing.T) {
	cases := []struct {
		name        string
		cfg         *Config
		want        string
		wantWarning []string
	}{
		{
			name: "nil config uses default",
			cfg:  nil,
			want: DefaultCompactionDegrade,
		},
		{
			name: "unset uses default",
			cfg:  &Config{},
			want: DefaultCompactionDegrade,
		},
		{
			name: "lossy honored",
			cfg:  &Config{CompactionDegrade: CompactionDegradeLossy},
			want: CompactionDegradeLossy,
		},
		{
			name: "off honored",
			cfg:  &Config{CompactionDegrade: CompactionDegradeOff},
			want: CompactionDegradeOff,
		},
		{
			name:        "invalid value warns and falls back",
			cfg:         &Config{CompactionDegrade: "aggressive"},
			want:        DefaultCompactionDegrade,
			wantWarning: []string{"invalid", "compaction-degrade", "aggressive", CompactionDegradeLossy},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, warning := ResolveCompactionDegrade(tc.cfg)
			if got != tc.want {
				t.Fatalf("ResolveCompactionDegrade() = %q, want %q", got, tc.want)
			}
			if len(tc.wantWarning) == 0 {
				if warning != "" {
					t.Fatalf("warning = %q, want empty", warning)
				}
				return
			}
			if warning == "" {
				t.Fatal("warning is empty, want a warning")
			}
			for _, substring := range tc.wantWarning {
				if !strings.Contains(warning, substring) {
					t.Fatalf("warning = %q, want it to contain %q", warning, substring)
				}
			}
		})
	}

	for _, valid := range []string{CompactionDegradeLossy, CompactionDegradeOff} {
		if !IsValidCompactionDegrade(valid) {
			t.Errorf("IsValidCompactionDegrade(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{"", "Lossy", "lossy ", "rules", "OFF"} {
		if IsValidCompactionDegrade(invalid) {
			t.Errorf("IsValidCompactionDegrade(%q) = true, want false", invalid)
		}
	}
}

// TestResolveCompactionMaxElidePercent mirrors TestResolveCompactionThreshold
// for the elide-fraction tripwire knob: 0 (unset) means the reference default,
// 1-100 are honored, anything else warns and falls back.
func TestResolveCompactionMaxElidePercent(t *testing.T) {
	cases := []struct {
		name        string
		cfg         *Config
		want        int
		wantWarning []string
	}{
		{
			name: "nil config uses default",
			cfg:  nil,
			want: DefaultCompactionMaxElidePercent,
		},
		{
			name: "unset uses default",
			cfg:  &Config{},
			want: DefaultCompactionMaxElidePercent,
		},
		{
			name: "valid value honored",
			cfg:  &Config{CompactionMaxElidePercent: 50},
			want: 50,
		},
		{
			name: "one is valid",
			cfg:  &Config{CompactionMaxElidePercent: 1},
			want: 1,
		},
		{
			name: "hundred is valid",
			cfg:  &Config{CompactionMaxElidePercent: 100},
			want: 100,
		},
		{
			name:        "negative value invalid",
			cfg:         &Config{CompactionMaxElidePercent: -10},
			want:        DefaultCompactionMaxElidePercent,
			wantWarning: []string{"invalid", "-10"},
		},
		{
			name:        "over hundred invalid",
			cfg:         &Config{CompactionMaxElidePercent: 101},
			want:        DefaultCompactionMaxElidePercent,
			wantWarning: []string{"invalid", "101"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, warning := ResolveCompactionMaxElidePercent(tc.cfg)
			if got != tc.want {
				t.Fatalf("ResolveCompactionMaxElidePercent() = %d, want %d", got, tc.want)
			}
			assertResolverWarning(t, warning, tc.wantWarning)
		})
	}
}

// TestResolveCompactionProtectedFloor mirrors TestResolveCompactionThreshold
// for the protected-kind floor knob: 0 (unset) means the reference default,
// 1-100 are honored, anything else warns and falls back.
func TestResolveCompactionProtectedFloor(t *testing.T) {
	cases := []struct {
		name        string
		cfg         *Config
		want        int
		wantWarning []string
	}{
		{
			name: "nil config uses default",
			cfg:  nil,
			want: DefaultCompactionProtectedFloorPercent,
		},
		{
			name: "unset uses default",
			cfg:  &Config{},
			want: DefaultCompactionProtectedFloorPercent,
		},
		{
			name: "valid value honored",
			cfg:  &Config{CompactionProtectedFloor: 20},
			want: 20,
		},
		{
			name: "one is valid",
			cfg:  &Config{CompactionProtectedFloor: 1},
			want: 1,
		},
		{
			name: "hundred is valid",
			cfg:  &Config{CompactionProtectedFloor: 100},
			want: 100,
		},
		{
			name:        "negative value invalid",
			cfg:         &Config{CompactionProtectedFloor: -3},
			want:        DefaultCompactionProtectedFloorPercent,
			wantWarning: []string{"invalid", "-3"},
		},
		{
			name:        "over hundred invalid",
			cfg:         &Config{CompactionProtectedFloor: 250},
			want:        DefaultCompactionProtectedFloorPercent,
			wantWarning: []string{"invalid", "250"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, warning := ResolveCompactionProtectedFloor(tc.cfg)
			if got != tc.want {
				t.Fatalf("ResolveCompactionProtectedFloor() = %d, want %d", got, tc.want)
			}
			assertResolverWarning(t, warning, tc.wantWarning)
		})
	}
}

// assertResolverWarning checks a resolver's warning against the expected
// substrings (empty means the warning must be empty too).
func assertResolverWarning(t *testing.T, warning string, wantSubstrings []string) {
	t.Helper()
	if len(wantSubstrings) == 0 {
		if warning != "" {
			t.Fatalf("warning = %q, want empty", warning)
		}
		return
	}
	if warning == "" {
		t.Fatal("warning is empty, want a warning")
	}
	for _, substring := range wantSubstrings {
		if !strings.Contains(warning, substring) {
			t.Fatalf("warning = %q, want it to contain %q", warning, substring)
		}
	}
}

// TestLoadConfig_CompactionMode covers the config-file path: valid modes
// parse through, invalid ones survive loading so ResolveCompactionMode can
// warn and fall back to the default.
func TestLoadConfig_CompactionMode(t *testing.T) {
	t.Run("valid mode parses", func(t *testing.T) {
		configRoot := t.TempDir()
		setUserConfigEnv(t, configRoot)
		configPath := lateConfigPath(t)
		if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(configPath, []byte(`{"enabled_tools": {"bash": true}, "compaction-mode": "enabled"}`), 0o644); err != nil {
			t.Fatal(err)
		}

		cfg, err := LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig() error = %v", err)
		}
		if cfg.CompactionMode != CompactionModeEnabled {
			t.Fatalf("CompactionMode = %q, want %q", cfg.CompactionMode, CompactionModeEnabled)
		}
	})

	t.Run("invalid mode warns via resolver", func(t *testing.T) {
		configRoot := t.TempDir()
		setUserConfigEnv(t, configRoot)
		configPath := lateConfigPath(t)
		if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(configPath, []byte(`{"enabled_tools": {"bash": true}, "compaction-mode": "yolo"}`), 0o644); err != nil {
			t.Fatal(err)
		}

		cfg, err := LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig() error = %v", err)
		}
		mode, warning := ResolveCompactionMode(cfg)
		if mode != DefaultCompactionMode {
			t.Fatalf("resolved mode = %q, want %q", mode, DefaultCompactionMode)
		}
		if !strings.Contains(warning, "yolo") || !strings.Contains(warning, DefaultCompactionMode) {
			t.Fatalf("warning = %q, want it to name the invalid value and the fallback", warning)
		}
	})
}

// TestConfig_CompactionModeJSONRoundTrip: the field marshals under its
// config key and stays omitted when unset.
func TestConfig_CompactionModeJSONRoundTrip(t *testing.T) {
	original := Config{CompactionMode: CompactionModeEnabled}
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	var decoded Config
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if decoded.CompactionMode != CompactionModeEnabled {
		t.Fatalf("CompactionMode after round trip = %q, want %q", decoded.CompactionMode, CompactionModeEnabled)
	}

	emptyData, err := json.Marshal(Config{})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(emptyData, &raw); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if _, ok := raw["compaction-mode"]; ok {
		t.Fatalf("empty config should not marshal a compaction-mode key, got %s", emptyData)
	}
}

// TestLoadConfig_CompactionModel covers the config-file path: a pinned id
// parses through to the field and ResolveCompactionModel answers it verbatim,
// while a value carrying an interior space survives loading untouched (the
// loader never rewrites an id) so the resolver can warn and fall back to the
// empty answer, which means "send the resolved backend's built-in id".
func TestLoadConfig_CompactionModel(t *testing.T) {
	t.Run("valid id parses and resolves", func(t *testing.T) {
		configRoot := t.TempDir()
		setUserConfigEnv(t, configRoot)
		configPath := lateConfigPath(t)
		if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(configPath, []byte(`{"enabled_tools": {"bash": true}, "compaction-model": "~typesafe/jev-lts"}`), 0o644); err != nil {
			t.Fatal(err)
		}

		cfg, err := LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig() error = %v", err)
		}
		if cfg.CompactionModel != "~typesafe/jev-lts" {
			t.Fatalf("CompactionModel = %q, want %q", cfg.CompactionModel, "~typesafe/jev-lts")
		}
		model, warning := ResolveCompactionModel(cfg)
		if model != "~typesafe/jev-lts" || warning != "" {
			t.Fatalf("ResolveCompactionModel() = (%q, %q), want (\"~typesafe/jev-lts\", \"\")", model, warning)
		}
	})

	t.Run("invalid id warns via resolver", func(t *testing.T) {
		configRoot := t.TempDir()
		setUserConfigEnv(t, configRoot)
		configPath := lateConfigPath(t)
		if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(configPath, []byte(`{"enabled_tools": {"bash": true}, "compaction-model": "bad id"}`), 0o644); err != nil {
			t.Fatal(err)
		}

		cfg, err := LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig() error = %v", err)
		}
		model, warning := ResolveCompactionModel(cfg)
		if model != "" {
			t.Fatalf("resolved model = %q, want %q (the built-in id of the resolved backend)", model, "")
		}
		if !strings.Contains(warning, "bad id") || !strings.Contains(warning, "compaction-model") {
			t.Fatalf("warning = %q, want it to name the invalid value and the config key", warning)
		}
	})
}

// TestConfig_CompactionModelJSONRoundTrip: the field marshals under its config
// key and decodes back untouched — case and the provider prefix included,
// because the id goes on the wire exactly as typed — and stays omitted when
// unset, so a config that never pinned a model cannot persist a key that
// would pin one.
func TestConfig_CompactionModelJSONRoundTrip(t *testing.T) {
	original := Config{CompactionModel: "~typesafe/jev-lts"}
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	var decoded Config
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if decoded.CompactionModel != "~typesafe/jev-lts" {
		t.Fatalf("CompactionModel after round trip = %q, want %q", decoded.CompactionModel, "~typesafe/jev-lts")
	}
	if model, warning := ResolveCompactionModel(&decoded); model != "~typesafe/jev-lts" || warning != "" {
		t.Fatalf("ResolveCompactionModel() after round trip = (%q, %q), want (\"~typesafe/jev-lts\", \"\")", model, warning)
	}

	emptyData, err := json.Marshal(Config{})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(emptyData, &raw); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if _, ok := raw["compaction-model"]; ok {
		t.Fatalf("empty config should not marshal a compaction-model key, got %s", emptyData)
	}
}

func TestLoadConfig_ParsesCompactionThresholdPercent(t *testing.T) {
	configRoot := t.TempDir()
	setUserConfigEnv(t, configRoot)
	configPath := lateConfigPath(t)

	if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
		t.Fatal(err)
	}
	content := `{
		"enabled_tools": {"bash": true},
		"compaction-threshold-percent": 65
	}`
	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.CompactionThresholdPercent != 65 {
		t.Fatalf("CompactionThresholdPercent = %d, want 65", cfg.CompactionThresholdPercent)
	}
}

func TestConfig_CompactionThresholdPercentJSONRoundTrip(t *testing.T) {
	original := Config{CompactionThresholdPercent: 65}
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}

	var decoded Config
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if decoded.CompactionThresholdPercent != 65 {
		t.Fatalf("CompactionThresholdPercent after round trip = %d, want 65", decoded.CompactionThresholdPercent)
	}

	// Zero values must not emit keys (omitempty), keeping config.json clean
	// for users who never touched the new settings.
	emptyData, err := json.Marshal(Config{})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(emptyData, &raw); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	for _, key := range []string{"compaction-threshold-percent"} {
		if _, ok := raw[key]; ok {
			t.Fatalf("empty config should not marshal a %s key, got %s", key, emptyData)
		}
	}
}

func TestConfig_PermissionModeJSONRoundTrip(t *testing.T) {
	original := Config{PermissionMode: PermissionModeUnsupervised}
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}

	var decoded Config
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if decoded.PermissionMode != PermissionModeUnsupervised {
		t.Fatalf("PermissionMode after round trip = %q, want %q", decoded.PermissionMode, PermissionModeUnsupervised)
	}

	emptyData, err := json.Marshal(Config{})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(emptyData, &raw); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if _, ok := raw["permission-mode"]; ok {
		t.Fatalf("empty config should not marshal a permission-mode key, got %s", emptyData)
	}
}

func TestLoadConfig_EnabledExternalToolsForms(t *testing.T) {
	configRoot := t.TempDir()
	setUserConfigEnv(t, configRoot)
	configPath := lateConfigPath(t)

	content := `{
		"enabled_external_tools": {
			"gofmt": "gofmt",
			"linter": {
				"path": "./scripts/lint",
				"description": "Runs the project linter."
			},
			"orphan": {
				"description": "missing path"
			}
		}
	}`
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}

	if got := cfg.EnabledExternalTools["gofmt"]; got.Path != "gofmt" || got.Description != "" {
		t.Fatalf("plain-string entry = %#v, want path %q and empty description", got, "gofmt")
	}
	if got := cfg.EnabledExternalTools["linter"]; got.Path != "./scripts/lint" || got.Description != "Runs the project linter." {
		t.Fatalf("object entry = %#v, want both path and description", got)
	}
	if got := cfg.EnabledExternalTools["orphan"]; got.Path != "" {
		t.Fatalf("object without path = %#v, want empty path", got)
	}
}

func TestSaveConfig_PreservesEnabledExternalToolsShape(t *testing.T) {
	configRoot := t.TempDir()
	setUserConfigEnv(t, configRoot)
	configPath := lateConfigPath(t)

	initial := `{
		"enabled_external_tools": {
			"gofmt": "gofmt",
			"linter": {
				"path": "./scripts/lint",
				"description": "Runs the project linter."
			}
		}
	}`
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if err := SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig() error = %v", err)
	}

	saved, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	var raw struct {
		EnabledExternalTools map[string]json.RawMessage `json:"enabled_external_tools"`
	}
	if err := json.Unmarshal(saved, &raw); err != nil {
		t.Fatalf("Unmarshal saved config error = %v", err)
	}

	var gofmtVal string
	if err := json.Unmarshal(raw.EnabledExternalTools["gofmt"], &gofmtVal); err != nil || gofmtVal != "gofmt" {
		t.Fatalf("saved gofmt entry = %s, want plain string %q", raw.EnabledExternalTools["gofmt"], "gofmt")
	}

	var linterMap map[string]string
	if err := json.Unmarshal(raw.EnabledExternalTools["linter"], &linterMap); err != nil {
		t.Fatalf("saved linter entry = %s, want JSON object: %v", raw.EnabledExternalTools["linter"], err)
	}
	if linterMap["path"] != "./scripts/lint" || linterMap["description"] != "Runs the project linter." {
		t.Fatalf("saved linter keys = %#v, want lowercase path and description", linterMap)
	}
	if _, hasPascal := linterMap["Path"]; hasPascal {
		t.Fatalf("saved linter entry has unexpected PascalCase keys: %#v", linterMap)
	}
}
func TestResolveMaxAsyncSubagents(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *Config
		flagVal int
		env     map[string]string
		want    int
	}{
		{
			name:    "flag takes highest priority",
			cfg:     &Config{MaxAsyncSubagents: 4},
			flagVal: 6,
			env:     map[string]string{"LATE_MAX_ASYNC_SUBAGENTS": "8"},
			want:    6,
		},
		{
			name:    "env takes priority over config when flag is 0",
			cfg:     &Config{MaxAsyncSubagents: 4},
			flagVal: 0,
			env:     map[string]string{"LATE_MAX_ASYNC_SUBAGENTS": "8"},
			want:    8,
		},
		{
			name:    "config used when flag is 0 and env is empty",
			cfg:     &Config{MaxAsyncSubagents: 4},
			flagVal: 0,
			env:     map[string]string{},
			want:    4,
		},
		{
			name:    "default used when nothing is set",
			cfg:     nil,
			flagVal: 0,
			env:     map[string]string{},
			want:    DefaultMaxAsyncSubagents,
		},
		{
			name:    "invalid env value falls back to config",
			cfg:     &Config{MaxAsyncSubagents: 5},
			flagVal: 0,
			env:     map[string]string{"LATE_MAX_ASYNC_SUBAGENTS": "not-a-number"},
			want:    5,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveMaxAsyncSubagentsWithEnv(tt.cfg, tt.flagVal, func(key string) (string, bool) {
				val, ok := tt.env[key]
				return val, ok
			})
			if got != tt.want {
				t.Fatalf("ResolveMaxAsyncSubagentsWithEnv() = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestLoadConfig_DegradationGuard covers the config degradation guard: a
// config.json that cannot be parsed or read yields the fallback default
// together with an error naming the exact file path and a Degraded flag
// that makes SaveConfig refuse to overwrite the user's file. A valid file
// (including unknown extra keys, which must keep parsing permissively)
// loads non-degraded and saves normally. A missing file (fresh install) is
// covered by TestLoadConfig_MissingFileCreatesDefault and stays
// non-degraded.
func TestLoadConfig_DegradationGuard(t *testing.T) {
	cases := []struct {
		name          string
		configContent string
		wantErr       bool
		wantPathInErr bool
		wantDegraded  bool
		// roundTripModel: non-empty for savable configs — SaveConfig must
		// succeed and the model must survive a save/reload round trip.
		roundTripModel string
	}{
		{
			name:           "valid config parses without degradation",
			configContent:  `{"enabled_tools":{"bash":true},"openai_model":"gpt-test"}`,
			wantErr:        false,
			wantDegraded:   false,
			roundTripModel: "gpt-test",
		},
		{
			name:          "trailing comma is a parse error naming the path",
			configContent: `{"enabled_tools":{"bash":true},}`,
			wantErr:       true,
			wantPathInErr: true,
			wantDegraded:  true,
		},
		{
			name:          "wrong-typed field is a parse error naming the path",
			configContent: `{"theme":123}`,
			wantErr:       true,
			wantPathInErr: true,
			wantDegraded:  true,
		},
		{
			name:           "unknown extra field parses permissively",
			configContent:  `{"totally-new-option":123}`,
			wantErr:        false,
			wantDegraded:   false,
			roundTripModel: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			configRoot := t.TempDir()
			setUserConfigEnv(t, configRoot)
			configPath := lateConfigPath(t)

			if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(configPath, []byte(tc.configContent), 0o644); err != nil {
				t.Fatal(err)
			}

			cfg, err := LoadConfig()
			if tc.wantErr {
				if err == nil {
					t.Fatal("LoadConfig() expected an error, got nil")
				}
				if tc.wantPathInErr && !strings.Contains(err.Error(), configPath) {
					t.Fatalf("LoadConfig() error = %q, want it to contain the config path %q", err.Error(), configPath)
				}
			} else if err != nil {
				t.Fatalf("LoadConfig() error = %v, want nil", err)
			}
			if cfg == nil {
				t.Fatal("LoadConfig() returned nil config")
			}
			if cfg.Degraded != tc.wantDegraded {
				t.Fatalf("cfg.Degraded = %v, want %v", cfg.Degraded, tc.wantDegraded)
			}

			if !tc.wantDegraded {
				if err := SaveConfig(cfg); err != nil {
					t.Fatalf("SaveConfig() error = %v, want nil for a non-degraded config", err)
				}
				if tc.roundTripModel != "" {
					reloaded, err := LoadConfig()
					if err != nil {
						t.Fatalf("LoadConfig() after save error = %v", err)
					}
					if reloaded.OpenAIModel != tc.roundTripModel {
						t.Fatalf("round-tripped OpenAIModel = %q, want %q", reloaded.OpenAIModel, tc.roundTripModel)
					}
					if reloaded.Degraded {
						t.Fatal("reloaded config after a normal save must not be degraded")
					}
				}
				return
			}

			before, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			saveErr := SaveConfig(cfg)
			if saveErr == nil {
				t.Fatal("SaveConfig() expected a refusal error for a degraded config, got nil")
			}
			if !strings.Contains(saveErr.Error(), "refusing to save config") {
				t.Fatalf("SaveConfig() error = %q, want it to mention refusing to save", saveErr.Error())
			}
			after, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) {
				t.Fatalf("SaveConfig() modified a degraded config's file:\nbefore: %s\nafter:  %s", before, after)
			}
		})
	}
}

// TestConfig_DegradedNotSerialized pins that the runtime-only Degraded flag
// never leaks into config.json (json:"-").
func TestConfig_DegradedNotSerialized(t *testing.T) {
	data, err := json.Marshal(&Config{Degraded: true})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if _, ok := raw["Degraded"]; ok {
		t.Fatalf("Degraded must not be serialized, got %s", data)
	}
}

func TestConfig_BatchSubagentsEnabled(t *testing.T) {
	tests := []struct {
		name string
		cfg  *Config
		want bool
	}{
		{
			name: "nil config",
			cfg:  nil,
			want: false,
		},
		{
			name: "nil enabled tools",
			cfg:  &Config{},
			want: false,
		},
		{
			name: "default config enables spawn_subagents",
			cfg: func() *Config {
				c := defaultConfig()
				return &c
			}(),
			want: true,
		},
		{
			name: "explicit spawn_subagents false disables",
			cfg: &Config{EnabledTools: map[string]bool{
				"spawn_subagents": false,
			}},
			want: false,
		},
		{
			name: "legacy batch_spawn_subagents false disables even if spawn_subagents true",
			cfg: &Config{EnabledTools: map[string]bool{
				"spawn_subagents":       true,
				"batch_spawn_subagents": false,
			}},
			want: false,
		},
		{
			name: "legacy batch_spawn_subagents true enables",
			cfg: &Config{EnabledTools: map[string]bool{
				"batch_spawn_subagents": true,
			}},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.BatchSubagentsEnabled(); got != tt.want {
				t.Fatalf("BatchSubagentsEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestResolveAutocompact mirrors TestResolveCompactionThreshold: the switch
// is a plain boolean (absent = disabled) and the percentage validates 1-100,
// with 0 (unset) meaning the default and anything else warning and falling
// back to the default.
func TestResolveAutocompact(t *testing.T) {
	cases := []struct {
		name             string
		cfg              *Config
		wantEnabled      bool
		wantPercent      int
		wantWarningParts []string
	}{
		{
			name:        "nil config uses defaults",
			cfg:         nil,
			wantEnabled: false,
			wantPercent: DefaultJevAutocompactPercent,
		},
		{
			name:        "unset uses defaults",
			cfg:         &Config{},
			wantEnabled: false,
			wantPercent: DefaultJevAutocompactPercent,
		},
		{
			name:        "enabled with default percent",
			cfg:         &Config{JevAutocompact: true},
			wantEnabled: true,
			wantPercent: DefaultJevAutocompactPercent,
		},
		{
			name:        "valid percent honored",
			cfg:         &Config{JevAutocompact: true, JevAutocompactPercent: 90},
			wantEnabled: true,
			wantPercent: 90,
		},
		{
			name:        "one is valid",
			cfg:         &Config{JevAutocompactPercent: 1},
			wantEnabled: false,
			wantPercent: 1,
		},
		{
			name:        "hundred is valid",
			cfg:         &Config{JevAutocompactPercent: 100},
			wantEnabled: false,
			wantPercent: 100,
		},
		{
			name:             "negative percent invalid",
			cfg:              &Config{JevAutocompact: true, JevAutocompactPercent: -5},
			wantEnabled:      true,
			wantPercent:      DefaultJevAutocompactPercent,
			wantWarningParts: []string{"invalid", "-5"},
		},
		{
			name:             "over hundred percent invalid",
			cfg:              &Config{JevAutocompactPercent: 250},
			wantEnabled:      false,
			wantPercent:      DefaultJevAutocompactPercent,
			wantWarningParts: []string{"invalid", "250"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotEnabled, gotPercent, warning := ResolveAutocompact(tc.cfg)
			if gotEnabled != tc.wantEnabled {
				t.Fatalf("ResolveAutocompact() enabled = %v, want %v", gotEnabled, tc.wantEnabled)
			}
			if gotPercent != tc.wantPercent {
				t.Fatalf("ResolveAutocompact() percent = %d, want %d", gotPercent, tc.wantPercent)
			}
			if len(tc.wantWarningParts) == 0 {
				if warning != "" {
					t.Fatalf("warning = %q, want empty", warning)
				}
				return
			}
			if warning == "" {
				t.Fatal("warning is empty, want a warning")
			}
			for _, substring := range tc.wantWarningParts {
				if !strings.Contains(warning, substring) {
					t.Fatalf("warning = %q, want it to contain %q", warning, substring)
				}
			}
		})
	}
}

func TestResolveCompactionHandoffPercent(t *testing.T) {
	cases := []struct {
		name             string
		cfg              *Config
		wantPercent      int
		wantWarningParts []string
	}{
		{
			name:        "nil config uses default 80",
			cfg:         nil,
			wantPercent: DefaultCompactionHandoffPercent,
		},
		{
			name:        "unset uses default 80",
			cfg:         &Config{},
			wantPercent: DefaultCompactionHandoffPercent,
		},
		{
			name:        "min bound 50 honored",
			cfg:         &Config{CompactionHandoffPercent: 50},
			wantPercent: 50,
		},
		{
			name:        "explicit 80 honored",
			cfg:         &Config{CompactionHandoffPercent: 80},
			wantPercent: 80,
		},
		{
			name:        "max bound 90 honored",
			cfg:         &Config{CompactionHandoffPercent: 90},
			wantPercent: 90,
		},
		{
			name:             "below min warns and falls back",
			cfg:              &Config{CompactionHandoffPercent: 49},
			wantPercent:      DefaultCompactionHandoffPercent,
			wantWarningParts: []string{"49", "50..90"},
		},
		{
			name:             "above max warns and falls back",
			cfg:              &Config{CompactionHandoffPercent: 91},
			wantPercent:      DefaultCompactionHandoffPercent,
			wantWarningParts: []string{"91", "50..90"},
		},
		{
			name:             "negative warns and falls back",
			cfg:              &Config{CompactionHandoffPercent: -5},
			wantPercent:      DefaultCompactionHandoffPercent,
			wantWarningParts: []string{"-5", "50..90"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPercent, warning := ResolveCompactionHandoffPercent(tc.cfg)
			if gotPercent != tc.wantPercent {
				t.Fatalf("ResolveCompactionHandoffPercent() = %d, want %d", gotPercent, tc.wantPercent)
			}
			if len(tc.wantWarningParts) == 0 {
				if warning != "" {
					t.Fatalf("warning = %q, want empty", warning)
				}
				return
			}
			if warning == "" {
				t.Fatal("warning is empty, want a warning")
			}
			for _, sub := range tc.wantWarningParts {
				if !strings.Contains(warning, sub) {
					t.Fatalf("warning = %q, want substring %q", warning, sub)
				}
			}
		})
	}
}

func TestResolveCompactionMinFreedPercent(t *testing.T) {
	cases := []struct {
		name             string
		cfg              *Config
		wantPercent      int
		wantWarningParts []string
	}{
		{
			name:        "nil config uses default 12",
			cfg:         nil,
			wantPercent: DefaultCompactionMinFreedPercent,
		},
		{
			name:        "unset uses default 12",
			cfg:         &Config{},
			wantPercent: DefaultCompactionMinFreedPercent,
		},
		{
			name:        "min bound 1 honored (any savings earns a retry)",
			cfg:         &Config{CompactionMinFreedPercent: 1},
			wantPercent: 1,
		},
		{
			name:        "explicit 12 honored",
			cfg:         &Config{CompactionMinFreedPercent: 12},
			wantPercent: 12,
		},
		{
			name:        "max bound 50 honored",
			cfg:         &Config{CompactionMinFreedPercent: 50},
			wantPercent: 50,
		},
		{
			name:             "above max warns and falls back",
			cfg:              &Config{CompactionMinFreedPercent: 51},
			wantPercent:      DefaultCompactionMinFreedPercent,
			wantWarningParts: []string{"51", "1..50"},
		},
		{
			name:             "negative warns and falls back",
			cfg:              &Config{CompactionMinFreedPercent: -5},
			wantPercent:      DefaultCompactionMinFreedPercent,
			wantWarningParts: []string{"-5", "1..50"},
		},
		{
			name:             "over hundred percent warns and falls back",
			cfg:              &Config{CompactionMinFreedPercent: 100},
			wantPercent:      DefaultCompactionMinFreedPercent,
			wantWarningParts: []string{"100", "1..50"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPercent, warning := ResolveCompactionMinFreedPercent(tc.cfg)
			if gotPercent != tc.wantPercent {
				t.Fatalf("ResolveCompactionMinFreedPercent() = %d, want %d", gotPercent, tc.wantPercent)
			}
			if len(tc.wantWarningParts) == 0 {
				if warning != "" {
					t.Fatalf("warning = %q, want empty", warning)
				}
				return
			}
			if warning == "" {
				t.Fatal("warning is empty, want a warning")
			}
			for _, sub := range tc.wantWarningParts {
				if !strings.Contains(warning, sub) {
					t.Fatalf("warning = %q, want substring %q", warning, sub)
				}
			}
		})
	}
}

func TestConfig_AutocompactJSONRoundTrip(t *testing.T) {
	original := Config{JevAutocompact: true, JevAutocompactPercent: 90}
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}

	var decoded Config
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if !decoded.JevAutocompact {
		t.Fatal("JevAutocompact after round trip = false, want true")
	}
	if decoded.JevAutocompactPercent != 90 {
		t.Fatalf("JevAutocompactPercent after round trip = %d, want 90", decoded.JevAutocompactPercent)
	}

	// Zero values must not emit keys (omitempty), keeping config.json clean
	// for users who never touched the new settings.
	emptyData, err := json.Marshal(Config{})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(emptyData, &raw); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	for _, key := range []string{"jev-autocompact", "jev-autocompact-percent"} {
		if _, ok := raw[key]; ok {
			t.Fatalf("empty config should not marshal a %s key, got %s", key, emptyData)
		}
	}
}

// TestModelSetting_AutocompactPercentOverride pins the per-model override
// accessor: 1-100 is the override, 0/unset (and anything out of range) means
// "no override — use the global".
func TestModelSetting_AutocompactPercentOverride(t *testing.T) {
	cases := []struct {
		name      string
		setting   ModelSetting
		wantValue int
		wantOK    bool
	}{
		{name: "unset is not an override", setting: ModelSetting{}, wantValue: 0, wantOK: false},
		{name: "one is the smallest override", setting: ModelSetting{JevAutocompactPercent: 1}, wantValue: 1, wantOK: true},
		{name: "fifty-five honored", setting: ModelSetting{JevAutocompactPercent: 55}, wantValue: 55, wantOK: true},
		{name: "hundred is the largest override", setting: ModelSetting{JevAutocompactPercent: 100}, wantValue: 100, wantOK: true},
		{name: "negative is ignored", setting: ModelSetting{JevAutocompactPercent: -5}, wantValue: 0, wantOK: false},
		{name: "over hundred is ignored", setting: ModelSetting{JevAutocompactPercent: 250}, wantValue: 0, wantOK: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := tc.setting.AutocompactPercentOverride()
			if ok != tc.wantOK || got != tc.wantValue {
				t.Fatalf("AutocompactPercentOverride() = (%d, %v), want (%d, %v)", got, ok, tc.wantValue, tc.wantOK)
			}
		})
	}
}

// TestConfig_AutocompactPercentForAgent pins the resolution order for the
// JEV auto-compaction trigger: the agent's model entry override (1-100) >
// the global jev-autocompact-percent > nothing else (the caller passes the
// already-normalized global). The lookup is Config.GetModelForAgent, so
// agent_models routing (stable id or legacy model name) decides which entry
// applies.
func TestConfig_AutocompactPercentForAgent(t *testing.T) {
	cfg := &Config{
		JevAutocompactPercent: 99, // the global threshold
		Models: []ModelSetting{
			{ID: "small-ctx", URL: "http://a:8080", Key: "k", Model: "model-a", JevAutocompactPercent: 55},
			{ID: "huge-ctx", URL: "http://b:8080", Key: "k", Model: "model-b", JevAutocompactPercent: 100},
			{ID: "no-override", URL: "http://c:8080", Key: "k", Model: "model-c"},
			{ID: "bad-override", URL: "http://d:8080", Key: "k", Model: "model-d", JevAutocompactPercent: 400},
		},
		AgentModels: map[string]string{
			"orchestrator": "no-override",
			"researcher":   "small-ctx",
			"coder":        "huge-ctx",
			"reviewer":     "bad-override",
			"legacy":       "model-a", // legacy name-based routing still resolves
		},
	}

	cases := []struct {
		agentType string
		want      int
	}{
		{"researcher", 55},   // valid per-model override wins
		{"coder", 100},       // boundary values are honored too
		{"orchestrator", 99}, // no override: the global applies
		{"reviewer", 99},     // out-of-range override is ignored: the global applies
		{"legacy", 55},       // name-based agent_models routing resolves the entry
		{"unrouted", 99},     // agent type with no agent_models entry: the global
	}
	for _, tc := range cases {
		t.Run(tc.agentType, func(t *testing.T) {
			if got := cfg.AutocompactPercentForAgent(tc.agentType, 99); got != tc.want {
				t.Fatalf("AutocompactPercentForAgent(%q, 99) = %d, want %d", tc.agentType, got, tc.want)
			}
		})
	}

	// A different global flows through whenever no override applies.
	if got := cfg.AutocompactPercentForAgent("researcher", 70); got != 55 {
		t.Fatalf("override must win over a non-default global: got %d, want 55", got)
	}
	if got := cfg.AutocompactPercentForAgent("orchestrator", 70); got != 70 {
		t.Fatalf("no override must pass the global through: got %d, want 70", got)
	}
}

// TestConfig_AutocompactPercentForAgentNilSafe pins the nil-receiver and
// degenerate-input guards: a nil config, a config without the models
// sections, and an empty agent type all fall back to the global.
func TestConfig_AutocompactPercentForAgentNilSafe(t *testing.T) {
	if got := (*Config)(nil).AutocompactPercentForAgent("orchestrator", 99); got != 99 {
		t.Fatalf("nil config = %d, want the global 99", got)
	}
	if got := (&Config{}).AutocompactPercentForAgent("orchestrator", 99); got != 99 {
		t.Fatalf("empty config = %d, want the global 99", got)
	}
	cfg := &Config{Models: []ModelSetting{{ID: "m", JevAutocompactPercent: 55}}}
	if got := cfg.AutocompactPercentForAgent("orchestrator", 99); got != 99 {
		t.Fatalf("no agent_models routing = %d, want the global 99", got)
	}
	if got := cfg.AutocompactPercentForAgent("", 99); got != 99 {
		t.Fatalf("empty agent type = %d, want the global 99", got)
	}
}

// TestConfig_AutocompactWarnings pins the startup warning path for
// out-of-range per-model jev-autocompact-percent values: one warning per bad
// entry, naming the model (id, else model name) and the value, and saying
// the global applies. Valid and unset values never warn.
func TestConfig_AutocompactWarnings(t *testing.T) {
	cfg := &Config{
		Models: []ModelSetting{
			{ID: "good", Model: "model-good", JevAutocompactPercent: 55},
			{ID: "too-low", Model: "model-low", JevAutocompactPercent: -3},
			{Model: "no-id-bad", JevAutocompactPercent: 101},
			{ID: "unset", Model: "model-unset"},
		},
	}
	warnings := cfg.AutocompactWarnings()
	if len(warnings) != 2 {
		t.Fatalf("AutocompactWarnings() = %#v, want exactly 2 warnings", warnings)
	}
	first := warnings[0]
	for _, substring := range []string{"too-low", "-3", "global"} {
		if !strings.Contains(first, substring) {
			t.Fatalf("warning %q does not mention %q", first, substring)
		}
	}
	if !strings.Contains(warnings[1], "no-id-bad") || !strings.Contains(warnings[1], "101") {
		t.Fatalf("second warning %q must name the model (no id set) and the bad value 101", warnings[1])
	}

	if got := (&Config{}).AutocompactWarnings(); got != nil {
		t.Fatalf("config without models = %#v, want nil", got)
	}
	if got := (*Config)(nil).AutocompactWarnings(); got != nil {
		t.Fatalf("nil config = %#v, want nil", got)
	}
}

// TestConfig_SubagentSummaryEnabled pins the three states of the *bool: a nil
// config and an unset entry both mean true (summarise-and-continue is what a
// subagent gets out of the box, so the default must not need configuring),
// and only an explicit false asks for the terminating handoff instead.
func TestConfig_SubagentSummaryEnabled(t *testing.T) {
	yes, no := true, false

	tests := []struct {
		name string
		cfg  *Config
		want bool
	}{
		{"nil config", nil, true},
		{"unset entry", &Config{}, true},
		{"explicit true", &Config{SubagentSummary: &yes}, true},
		{"explicit false", &Config{SubagentSummary: &no}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.SubagentSummaryEnabled(); got != tt.want {
				t.Errorf("SubagentSummaryEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestConfig_ResolveSubagentSummaryPercent pins the accessor: unset means 70,
// an in-band value is honored (both ends inclusive), and out-of-band values
// are CLAMPED to the nearest end rather than falling back to 70 — an
// overshoot states a direction, and restoring the default would undo the
// user's intent silently.
func TestConfig_ResolveSubagentSummaryPercent(t *testing.T) {
	tests := []struct {
		name  string
		cfg   *Config
		value int
		want  int
	}{
		{"nil config", nil, 0, DefaultSubagentSummaryPercent},
		{"unset", &Config{}, 0, DefaultSubagentSummaryPercent},
		{"explicit value honoured", &Config{}, 55, 55},
		{"band floor honoured", &Config{}, MinSubagentSummaryPercent, MinSubagentSummaryPercent},
		{"band ceiling honoured", &Config{}, MaxSubagentSummaryPercent, MaxSubagentSummaryPercent},
		{"default sits under the handoff threshold", &Config{}, DefaultSubagentSummaryPercent, 70},
		{"just under the band clamped up", &Config{}, MinSubagentSummaryPercent - 1, MinSubagentSummaryPercent},
		{"way below the band clamped up", &Config{}, -25, MinSubagentSummaryPercent},
		{"just over the band clamped down", &Config{}, MaxSubagentSummaryPercent + 1, MaxSubagentSummaryPercent},
		{"way over the band clamped down", &Config{}, 1000, MaxSubagentSummaryPercent},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			if cfg != nil {
				cfg.SubagentSummaryPercent = tt.value
			}
			if got := cfg.ResolveSubagentSummaryPercent(); got != tt.want {
				t.Errorf("ResolveSubagentSummaryPercent() with %d = %d, want %d", tt.value, got, tt.want)
			}
		})
	}

	// The whole point of the key: the condensing pass has to start before the
	// threshold that terminates the subagent, or the summariser request has no
	// room inside the window it is summarising.
	if DefaultSubagentSummaryPercent >= DefaultCompactionHandoffPercent {
		t.Errorf("DefaultSubagentSummaryPercent = %d, must stay under the %d termination threshold",
			DefaultSubagentSummaryPercent, DefaultCompactionHandoffPercent)
	}
}

// TestConfig_SubagentSummaryKeysJSON pins the marshalling contract for the
// three new keys. SaveConfig rewrites the whole file from the struct, so a
// key that marshalled while unset would become an explicit value the user
// never wrote — which for subagent-summary would silently turn off the
// default behaviour on the first /infobar. Conversely an explicit false must
// survive, or the user's opt-out evaporates.
func TestConfig_SubagentSummaryKeysJSON(t *testing.T) {
	t.Run("unset keys are omitted", func(t *testing.T) {
		data, err := json.Marshal(&Config{})
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		for _, key := range []string{`"subagent-summary"`, `"subagent-summary-percent"`, `"summary-model"`} {
			if strings.Contains(string(data), key) {
				t.Errorf("unset key %s appears in %s; omitempty must drop it", key, data)
			}
		}
	})

	yes, no := true, false
	tests := []struct {
		name    string
		cfg     *Config
		wantSub string
	}{
		{
			name:    "all three set",
			cfg:     &Config{SubagentSummary: &yes, SubagentSummaryPercent: 55, SummaryModel: "cheap-model"},
			wantSub: `"subagent-summary":true`,
		},
		{
			name:    "explicit false survives",
			cfg:     &Config{SubagentSummary: &no},
			wantSub: `"subagent-summary":false`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := json.Marshal(tt.cfg)
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			if !strings.Contains(string(data), tt.wantSub) {
				t.Fatalf("marshalled config %s does not contain %s", data, tt.wantSub)
			}

			var back Config
			if err := json.Unmarshal(data, &back); err != nil {
				t.Fatalf("Unmarshal(%s) error = %v", data, err)
			}
			if back.SubagentSummary == nil {
				t.Fatalf("subagent-summary unmarshalled to nil; the explicit value is lost")
			}
			if *back.SubagentSummary != *tt.cfg.SubagentSummary {
				t.Errorf("subagent-summary = %v, want %v", *back.SubagentSummary, *tt.cfg.SubagentSummary)
			}
			if back.SubagentSummaryPercent != tt.cfg.SubagentSummaryPercent {
				t.Errorf("subagent-summary-percent = %d, want %d", back.SubagentSummaryPercent, tt.cfg.SubagentSummaryPercent)
			}
			if back.SummaryModel != tt.cfg.SummaryModel {
				t.Errorf("summary-model = %q, want %q", back.SummaryModel, tt.cfg.SummaryModel)
			}
		})
	}

	// A key read back from a file must reach the accessors with the same
	// meaning it had on the way out.
	var back Config
	if err := json.Unmarshal([]byte(`{"subagent-summary":false,"subagent-summary-percent":45,"summary-model":"small"}`), &back); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if back.SubagentSummaryEnabled() {
		t.Errorf("SubagentSummaryEnabled() = true, want false for an explicit false")
	}
	if got := back.ResolveSubagentSummaryPercent(); got != 45 {
		t.Errorf("ResolveSubagentSummaryPercent() = %d, want the parsed 45", got)
	}
}

func TestResolveVTECompat(t *testing.T) {
	env := func(kv map[string]string) EnvLookup {
		return func(k string) (string, bool) { v, ok := kv[k]; return v, ok }
	}
	vte := map[string]string{"VTE_VERSION": "7800"}
	tests := []struct {
		name    string
		cfg     *Config
		cli     string
		env     map[string]string
		want    bool
		wantErr bool
	}{
		{name: "auto without VTE", want: false},
		{name: "auto in VTE", env: vte, want: true},
		{name: "empty VTE_VERSION is not VTE", env: map[string]string{"VTE_VERSION": ""}, want: false},
		{name: "config off beats auto", cfg: &Config{VTECompat: "off"}, env: vte, want: false},
		{name: "config on outside VTE", cfg: &Config{VTECompat: "on"}, want: true},
		{name: "env beats config", cfg: &Config{VTECompat: "off"}, env: map[string]string{"LATE_VTE_COMPAT": "on"}, want: true},
		{name: "flag beats env", cli: "off", env: map[string]string{"LATE_VTE_COMPAT": "on", "VTE_VERSION": "1"}, want: false},
		{name: "case and spaces", cli: " ON ", want: true},
		{name: "invalid falls back to auto", cli: "yes", env: vte, want: true, wantErr: true},
		{name: "invalid config falls back to auto", cfg: &Config{VTECompat: "maybe"}, want: false, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ResolveVTECompat(tt.cfg, tt.cli, env(tt.env))
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Fatalf("ResolveVTECompat() = %v, %v; want %v, err=%v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}
