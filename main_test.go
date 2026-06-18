package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nagae-memooff/config"
)

func TestNeedToPing(t *testing.T) {
	now := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name       string
		remaining  float64
		resetAfter int
		want       bool
	}{
		{name: "remaining 99 reset 300", remaining: 99, resetAfter: 300, want: true},
		{name: "remaining 99 reset 299", remaining: 99, resetAfter: 299, want: true},
		{name: "remaining 98 reset 299", remaining: 98, resetAfter: 299, want: false},
		{name: "remaining 99 reset 298", remaining: 99, resetAfter: 298, want: false},
		{name: "remaining under threshold", remaining: 98.5, resetAfter: 299, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetAt := now.Add(time.Duration(tt.resetAfter) * time.Minute)
			entry := &LimitEntry{
				PercentLeft: &tt.remaining,
				ResetAt:     &resetAt,
			}

			got, gotMinutes, err := needToPing(entry, now)
			if err != nil {
				t.Fatalf("needToPing returned error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("needToPing = %v, want %v", got, tt.want)
			}
			if gotMinutes != tt.resetAfter {
				t.Fatalf("reset minutes = %d, want %d", gotMinutes, tt.resetAfter)
			}
		})
	}
}

func TestNeedToPingRequiresFields(t *testing.T) {
	remaining := 99.0
	resetAt := time.Now().Add(300 * time.Minute)

	tests := []struct {
		name  string
		entry *LimitEntry
	}{
		{name: "missing five hour", entry: nil},
		{name: "missing remaining", entry: &LimitEntry{ResetAt: &resetAt}},
		{name: "missing reset", entry: &LimitEntry{PercentLeft: &remaining}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, _, err := needToPing(tt.entry, time.Now()); err == nil {
				t.Fatal("needToPing returned nil error")
			}
		})
	}
}

func TestUsageRateLimitedErrorClassification(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", &UsageRateLimitedError{StatusCode: 403, Body: "<html>rate limited</html>"})
	if !isUsageRateLimited(err) {
		t.Fatal("isUsageRateLimited returned false for wrapped UsageRateLimitedError")
	}
	if !isUsageTerminalError(err) {
		t.Fatal("isUsageTerminalError returned false for wrapped UsageRateLimitedError")
	}
	if isUsageRateLimited(fmt.Errorf("HTTP 403: account cannot access this endpoint")) {
		t.Fatal("isUsageRateLimited returned true for ordinary error")
	}
	if !looksLikeHTML("<html><body></body></html>") {
		t.Fatal("looksLikeHTML returned false for html")
	}
}

func TestUsageTerminalErrorClassification(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "wrapped 401",
			err:  fmt.Errorf("wrapped: %w", &UsageHTTPError{StatusCode: 401, Message: "unauthorized"}),
			want: true,
		},
		{
			name: "wrapped 403",
			err:  fmt.Errorf("wrapped: %w", &UsageHTTPError{StatusCode: 403, Message: "forbidden"}),
			want: true,
		},
		{
			name: "wrapped 500",
			err:  fmt.Errorf("wrapped: %w", &UsageHTTPError{StatusCode: 500, Message: "server error"}),
			want: false,
		},
		{
			name: "ordinary error",
			err:  fmt.Errorf("ordinary"),
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isUsageTerminalError(tt.err); got != tt.want {
				t.Fatalf("isUsageTerminalError = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTailLastLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "codex_ping.log")
	if err := os.WriteFile(path, []byte("a\nb\nc\nd\n"), 0644); err != nil {
		t.Fatal(err)
	}

	got, err := tailLastLines(path, 2)
	if err != nil {
		t.Fatalf("tailLastLines returned error: %v", err)
	}
	if got != "c\nd" {
		t.Fatalf("tailLastLines = %q, want %q", got, "c\\nd")
	}

	got, err = tailLastLines(filepath.Join(dir, "missing.log"), 2)
	if err != nil {
		t.Fatalf("tailLastLines missing file returned error: %v", err)
	}
	if got != "" {
		t.Fatalf("tailLastLines missing file = %q, want empty", got)
	}
}

func TestNormalizeCommandArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "flags before command",
			args: []string{"--raw-json", "check"},
			want: []string{"--raw-json", "check"},
		},
		{
			name: "flags after command",
			args: []string{"check", "--raw-json"},
			want: []string{"--raw-json", "check"},
		},
		{
			name: "config value is not command",
			args: []string{"--config", "check", "ping_once"},
			want: []string{"--config", "check", "ping_once"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeCommandArgs(tt.args); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("normalizeCommandArgs = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestBuildPingCommand(t *testing.T) {
	cfg := AppConfig{
		PingDockerImage:     "codex-ping",
		PingCodexMount:      "/host/codex:/root/.codex",
		PingModel:           "gpt-5.5",
		PingReasoningEffort: "high",
		PingExecArgs:        "--skip-git-repo-check --ignore-user-config",
	}

	cmd := buildPingCommand(cfg, "prompt text")
	want := []string{
		"docker",
		"run", "--rm",
		"-v", "/host/codex:/root/.codex",
		"--security-opt", "seccomp=unconfined",
		"codex-ping",
		"bash", "-l", "-c",
		`codex -c 'model = "gpt-5.5"' -c 'model_reasoning_effort = "high"' exec --skip-git-repo-check --ignore-user-config "$1"`,
		"codex-ping",
		"prompt text",
	}

	got := cmd.Args
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("command args mismatch\ngot:  %#v\nwant: %#v", got, want)
	}
}

func TestBuildCodexShellScriptWithoutExecArgs(t *testing.T) {
	cfg := AppConfig{
		PingModel:           "gpt-test",
		PingReasoningEffort: "low",
	}

	got := buildCodexShellScript(cfg)
	want := `codex -c 'model = "gpt-test"' -c 'model_reasoning_effort = "low"' exec "$1"`
	if got != want {
		t.Fatalf("buildCodexShellScript = %q, want %q", got, want)
	}
}

func TestOptionalConfigString(t *testing.T) {
	key := "test_optional_config_string"
	delete(*config.GetModel(), key)

	if got := optionalConfigString(key, "default-value"); got != "default-value" {
		t.Fatalf("missing optional config = %q, want default value", got)
	}

	config.Set(key, "")
	if got := optionalConfigString(key, "default-value"); got != "" {
		t.Fatalf("empty optional config = %q, want empty string", got)
	}
}

func TestLoadAppConfigPingSettings(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "codex_usage.cfg")
	content := `codex_dir="~/custom-codex"
chatgpt_url="https://example.test/usage"
time_zone="Asia/Shanghai"
ping_log_file="~/codex_ping.log"
ping_tail_lines=7
ping_repeat=2
ping_docker_image="custom-codex-ping"
ping_codex_mount="~/codex:/root/.codex"
ping_model="gpt-test"
ping_reasoning_effort="low"
ping_exec_args="--skip-git-repo-check --ignore-user-config"
ping_prompt_template="hello\n{{LAST_OUTPUT}}\n"
ping_auto_max_iterations=9
`
	if err := os.WriteFile(cfgPath, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadAppConfig(cfgPath)
	if err != nil {
		t.Fatalf("loadAppConfig returned error: %v", err)
	}

	if cfg.UsageURL != "https://example.test/usage" {
		t.Fatalf("UsageURL = %q", cfg.UsageURL)
	}
	if cfg.TimeZone != "Asia/Shanghai" {
		t.Fatalf("TimeZone = %q", cfg.TimeZone)
	}
	if cfg.PingTailLines != 7 || cfg.PingRepeat != 2 || cfg.PingAutoMaxIterations != 9 {
		t.Fatalf("integer config mismatch: %#v", cfg)
	}
	if cfg.PingDockerImage != "custom-codex-ping" || cfg.PingModel != "gpt-test" || cfg.PingReasoningEffort != "low" || cfg.PingExecArgs != "--skip-git-repo-check --ignore-user-config" {
		t.Fatalf("string config mismatch: %#v", cfg)
	}
	if !strings.Contains(cfg.PingPromptTemplate, "\n{{LAST_OUTPUT}}\n") {
		t.Fatalf("PingPromptTemplate did not unescape newlines: %q", cfg.PingPromptTemplate)
	}
	if !strings.HasSuffix(cfg.PingCodexMount, "/codex:/root/.codex") {
		t.Fatalf("PingCodexMount = %q", cfg.PingCodexMount)
	}
}

func TestResolveConfigFileExplicitMissing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.cfg")
	if got, err := resolveConfigFile(missing); err == nil {
		t.Fatalf("resolveConfigFile(%q) = %q, nil error", missing, got)
	}
}

func TestParseUsageLimits(t *testing.T) {
	resetAt := time.Date(2026, 6, 2, 17, 0, 0, 0, time.UTC).UnixMilli()
	usage := map[string]interface{}{
		"rate_limits": map[string]interface{}{
			"primary": map[string]interface{}{
				"remaining_percent":    99.5,
				"reset_time_ms":        float64(resetAt),
				"limit_window_seconds": float64(5 * 3600),
			},
			"secondary": map[string]interface{}{
				"used_percent":         25.0,
				"reset_at":             "2026-06-09T00:00:00Z",
				"limit_window_seconds": float64(7 * 24 * 3600),
			},
		},
	}

	fiveHour, weekly := parseUsageLimits(usage)
	if fiveHour == nil || weekly == nil {
		t.Fatalf("parseUsageLimits returned fiveHour=%v weekly=%v", fiveHour, weekly)
	}
	if fiveHour.PercentLeft == nil || *fiveHour.PercentLeft != 99.5 {
		t.Fatalf("fiveHour percent = %v, want 99.5", fiveHour.PercentLeft)
	}
	if weekly.PercentLeft == nil || *weekly.PercentLeft != 75 {
		t.Fatalf("weekly percent = %v, want 75", weekly.PercentLeft)
	}
	if fiveHour.Name != "five_hour" || weekly.Name != "weekly" {
		t.Fatalf("names = %s/%s, want five_hour/weekly", fiveHour.Name, weekly.Name)
	}
}
