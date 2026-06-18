package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nagae-memooff/config"
)

type AppConfig struct {
	CodexDir              string
	UsageURL              string
	TimeZone              string
	ConfigFile            string
	PingLogFile           string
	PingTailLines         int
	PingRepeat            int
	PingDockerImage       string
	PingCodexMount        string
	PingModel             string
	PingReasoningEffort   string
	PingExecArgs          string
	PingPromptTemplate    string
	PingAutoMaxIterations int
}

type UsageSnapshot struct {
	Raw       map[string]interface{}
	FiveHour  *LimitEntry
	Weekly    *LimitEntry
	AuthPath  string
	AccountID string
}

type LimitEntry struct {
	Name          string
	PercentLeft   *float64
	ResetAt       *time.Time
	WindowSeconds *float64
}

type UsageRateLimitedError struct {
	StatusCode int
	Body       string
}

func (e *UsageRateLimitedError) Error() string {
	return fmt.Sprintf("usage endpoint temporarily returned HTTP %d, likely rate limited", e.StatusCode)
}

type UsageHTTPError struct {
	StatusCode int
	Message    string
	Body       string
}

func (e *UsageHTTPError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("usage endpoint returned HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("usage endpoint returned HTTP %d: %s: %s", e.StatusCode, e.Message, e.Body)
}

func main() {
	log.SetFlags(0)
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	var configFile string
	var rawJSON bool

	fs := flag.NewFlagSet("codex_ping", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&configFile, "config", "", "config file path")
	fs.BoolVar(&rawJSON, "raw-json", false, "print raw usage JSON for debugging")

	if err := fs.Parse(normalizeCommandArgs(args)); err != nil {
		return 2
	}

	command := fs.Arg(0)
	if command == "" || command == "help" || command == "-h" || command == "--help" {
		printUsage(stderr)
		if command == "" {
			return 2
		}
		return 0
	}

	appCfg, err := loadAppConfig(configFile)
	if err != nil {
		fmt.Fprintf(stderr, "load config failed: %v\n", err)
		return 1
	}

	loc, err := loadLocation(appCfg.TimeZone)
	if err != nil {
		fmt.Fprintf(stderr, "load time zone failed: %v\n", err)
		return 1
	}

	switch command {
	case "check":
		snapshot, err := checkUsage(appCfg, loc)
		if err != nil {
			if isUsageRateLimited(err) {
				fmt.Fprintf(stderr, "check usage skipped: %v. 请稍后再试，或降低 check / ping_auto 的调用频率。\n", err)
				return 0
			}
			fmt.Fprintf(stderr, "check usage failed: %v\n", err)
			return 1
		}
		printUsageSnapshot(stdout, snapshot, loc, rawJSON)
	case "ping_once":
		if err := pingOnce(appCfg, stdout); err != nil {
			fmt.Fprintf(stderr, "ping_once failed: %v\n", err)
			return 1
		}
	case "ping_auto":
		if err := pingAuto(appCfg, loc, rawJSON, stdout); err != nil {
			if isUsageTerminalError(err) {
				fmt.Fprintf(stderr, "ping_auto stopped: %v. 已终止后续行为，不再重试 usage，也不会继续触发 ping_once。\n", err)
				return 0
			}
			fmt.Fprintf(stderr, "ping_auto failed: %v\n", err)
			return 1
		}
	default:
		fmt.Fprintf(stderr, "unknown command: %s\n\n", command)
		printUsage(stderr)
		return 2
	}

	return 0
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "用法: codex_ping [--config codex_usage.cfg] [--raw-json] <check|ping_once|ping_auto>")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "命令:")
	fmt.Fprintln(w, "  check      查询并打印 5 小时额度和每周额度")
	fmt.Fprintln(w, "  ping_once  执行一次 Codex ping")
	fmt.Fprintln(w, "  ping_auto  按额度状态自动执行 Codex ping")
}

func normalizeCommandArgs(args []string) []string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--config" || arg == "-config" {
			i++
			continue
		}
		if strings.HasPrefix(arg, "--config=") || strings.HasPrefix(arg, "-config=") {
			continue
		}
		if isCommandArg(arg) {
			normalized := append([]string{}, args[:i]...)
			normalized = append(normalized, args[i+1:]...)
			normalized = append(normalized, arg)
			return normalized
		}
	}
	return args
}

func isCommandArg(arg string) bool {
	switch arg {
	case "check", "ping_once", "ping_auto", "help", "-h", "--help":
		return true
	default:
		return false
	}
}

func checkUsage(appCfg AppConfig, loc *time.Location) (*UsageSnapshot, error) {
	authPath := filepath.Join(appCfg.CodexDir, "auth.json")
	accessToken, accountID, err := loadAuth(authPath)
	if err != nil {
		return nil, err
	}

	if strings.HasPrefix(accessToken, "sess-") {
		return nil, fmt.Errorf("invalid token type: got sess-* token, expected JWT access_token from tokens.access_token")
	}

	if exp, ok := decodeJWTExp(accessToken); ok {
		if time.Now().After(exp) {
			return nil, fmt.Errorf("access_token expired at %s", exp.In(loc).Format("2006-01-02 15:04:05 MST"))
		}
	}

	usage, err := fetchUsage(appCfg.UsageURL, accessToken, accountID)
	if err != nil {
		return nil, fmt.Errorf("fetch usage failed for auth_path=%s account_id=%s: %w", authPath, maskAccountID(accountID), err)
	}

	fiveHour, weekly := parseUsageLimits(usage)

	return &UsageSnapshot{
		Raw:       usage,
		FiveHour:  fiveHour,
		Weekly:    weekly,
		AuthPath:  authPath,
		AccountID: accountID,
	}, nil
}

func isUsageRateLimited(err error) bool {
	var rateLimited *UsageRateLimitedError
	return errors.As(err, &rateLimited)
}

func isUsageTerminalError(err error) bool {
	if isUsageRateLimited(err) {
		return true
	}
	var httpErr *UsageHTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	return httpErr.StatusCode == http.StatusUnauthorized || httpErr.StatusCode == http.StatusForbidden
}

func parseUsageLimits(usage map[string]interface{}) (*LimitEntry, *LimitEntry) {
	rateLimits := firstMap(usage, "rate_limit", "rate_limits")
	if rateLimits == nil {
		// 保底：如果接口返回结构变成顶层就是 limit 数据，也尝试按顶层解析一次。
		rateLimits = usage
	}
	return parseRateLimits(rateLimits)
}

func printUsageSnapshot(w io.Writer, snapshot *UsageSnapshot, loc *time.Location, rawJSON bool) {
	if rawJSON {
		b, _ := json.MarshalIndent(snapshot.Raw, "", "  ")
		fmt.Fprintln(w, string(b))
		fmt.Fprintln(w)
	}

	fmt.Fprintf(w, "auth_path: %s\n", snapshot.AuthPath)
	fmt.Fprintf(w, "account_id: %s\n", maskAccountID(snapshot.AccountID))
	fmt.Fprintln(w)

	printLimit(w, "5小时额度", snapshot.FiveHour, loc)
	printLimit(w, "每周额度", snapshot.Weekly, loc)
}

func pingOnce(appCfg AppConfig, stdout io.Writer) error {
	if appCfg.PingRepeat <= 0 {
		return fmt.Errorf("ping_repeat must be greater than 0")
	}
	if strings.TrimSpace(appCfg.PingDockerImage) == "" {
		return fmt.Errorf("ping_docker_image is empty")
	}
	if strings.TrimSpace(appCfg.PingLogFile) == "" {
		return fmt.Errorf("ping_log_file is empty")
	}

	lastOutput, err := tailLastLines(appCfg.PingLogFile, appCfg.PingTailLines)
	if err != nil {
		return err
	}
	prompt := strings.ReplaceAll(appCfg.PingPromptTemplate, "{{LAST_OUTPUT}}", lastOutput)

	if err := os.MkdirAll(filepath.Dir(appCfg.PingLogFile), 0755); err != nil {
		return err
	}

	logFile, err := os.OpenFile(appCfg.PingLogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	defer logFile.Close()

	fmt.Fprintln(logFile, time.Now().Format(time.RFC3339))

	for i := 1; i <= appCfg.PingRepeat; i++ {
		fmt.Fprintf(stdout, "ping_once: run %d/%d\n", i, appCfg.PingRepeat)
		cmd := buildPingCommand(appCfg, prompt)
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("run %d/%d failed: %w", i, appCfg.PingRepeat, err)
		}
	}

	fmt.Fprintf(stdout, "ping_once: done, log_file=%s\n", appCfg.PingLogFile)
	return nil
}

func buildPingCommand(appCfg AppConfig, prompt string) *exec.Cmd {
	args := []string{"run", "--rm"}
	if strings.TrimSpace(appCfg.PingCodexMount) != "" {
		args = append(args, "-v", appCfg.PingCodexMount)
	}
	args = append(args,
		"--security-opt", "seccomp=unconfined",
		appCfg.PingDockerImage,
		"bash", "-l", "-c",
		buildCodexShellScript(appCfg),
		"codex-ping",
		prompt,
	)
	return exec.Command("docker", args...)
}

func buildCodexShellScript(appCfg AppConfig) string {
	modelConfig := fmt.Sprintf(`model = "%s"`, appCfg.PingModel)
	effortConfig := fmt.Sprintf(`model_reasoning_effort = "%s"`, appCfg.PingReasoningEffort)
	script := "codex -c " + shellQuote(modelConfig) +
		" -c " + shellQuote(effortConfig) +
		" exec"
	if execArgs := strings.TrimSpace(appCfg.PingExecArgs); execArgs != "" {
		script += " " + execArgs
	}
	return script + ` "$1"`
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func pingAuto(appCfg AppConfig, loc *time.Location, rawJSON bool, stdout io.Writer) error {
	for iteration := 1; ; iteration++ {
		if appCfg.PingAutoMaxIterations > 0 && iteration > appCfg.PingAutoMaxIterations {
			return fmt.Errorf("ping_auto exceeded ping_auto_max_iterations=%d", appCfg.PingAutoMaxIterations)
		}

		fmt.Fprintf(stdout, "ping_auto: ping %d\n", iteration)
		if err := pingOnce(appCfg, stdout); err != nil {
			return err
		}

		snapshot, err := checkUsage(appCfg, loc)
		if err != nil {
			return err
		}

		needToPing, resetMinutes, err := needToPing(snapshot.FiveHour, time.Now())
		if err != nil {
			return err
		}

		fmt.Fprintf(stdout, "ping_auto: check after ping %d, remaining_percent=%s, reset_after_minutes=%d, need_to_ping=%v\n",
			iteration,
			formatPercent(snapshot.FiveHour.PercentLeft),
			resetMinutes,
			needToPing,
		)

		if !needToPing {
			fmt.Fprintln(stdout)
			printUsageSnapshot(stdout, snapshot, loc, rawJSON)
			return nil
		}
	}
}

func needToPing(fiveHour *LimitEntry, now time.Time) (bool, int, error) {
	if fiveHour == nil {
		return false, 0, fmt.Errorf("missing five hour rate limit")
	}
	if fiveHour.PercentLeft == nil {
		return false, 0, fmt.Errorf("missing five hour remaining_percent")
	}
	if fiveHour.ResetAt == nil {
		return false, 0, fmt.Errorf("missing five hour reset_at")
	}

	resetMinutes := int(fiveHour.ResetAt.Sub(now) / time.Minute)
	remaining := *fiveHour.PercentLeft

	if remaining >= 99 && (resetMinutes == 300 || resetMinutes == 299) {
		return true, resetMinutes, nil
	}
	return false, resetMinutes, nil
}

func tailLastLines(path string, maxLines int) (string, error) {
	if maxLines <= 0 {
		return "", nil
	}

	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}

	text := strings.TrimRight(string(b), "\n")
	if text == "" {
		return "", nil
	}

	lines := strings.Split(text, "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n"), nil
}

func loadAppConfig(configFile string) (AppConfig, error) {
	resolvedConfigFile, statErr := resolveConfigFile(configFile)
	if statErr != nil {
		return AppConfig{ConfigFile: configFile}, statErr
	}
	cfg := AppConfig{ConfigFile: resolvedConfigFile}

	if err := config.Parse(resolvedConfigFile); err != nil {
		return cfg, err
	}

	var err error
	if cfg.CodexDir, err = requiredConfigString("codex_dir", expandPath); err != nil {
		return cfg, err
	}
	if cfg.UsageURL, err = requiredConfigString("chatgpt_url", nil); err != nil {
		return cfg, err
	}
	if cfg.TimeZone, err = requiredConfigString("time_zone", nil); err != nil {
		return cfg, err
	}
	if cfg.PingLogFile, err = requiredConfigString("ping_log_file", expandPath); err != nil {
		return cfg, err
	}
	if cfg.PingTailLines, err = requiredConfigInt("ping_tail_lines"); err != nil {
		return cfg, err
	}
	if cfg.PingRepeat, err = requiredConfigInt("ping_repeat"); err != nil {
		return cfg, err
	}
	if cfg.PingDockerImage, err = requiredConfigString("ping_docker_image", nil); err != nil {
		return cfg, err
	}
	if cfg.PingCodexMount, err = requiredConfigString("ping_codex_mount", expandMount); err != nil {
		return cfg, err
	}
	if cfg.PingModel, err = requiredConfigString("ping_model", nil); err != nil {
		return cfg, err
	}
	if cfg.PingReasoningEffort, err = requiredConfigString("ping_reasoning_effort", nil); err != nil {
		return cfg, err
	}
	cfg.PingExecArgs = optionalConfigString("ping_exec_args", "--skip-git-repo-check")
	if strings.ContainsAny(cfg.PingExecArgs, "\r\n") {
		return cfg, fmt.Errorf("config key %q must be a single-line string", "ping_exec_args")
	}
	if cfg.PingPromptTemplate, err = requiredConfigString("ping_prompt_template", unescapeConfigString); err != nil {
		return cfg, err
	}
	if cfg.PingAutoMaxIterations, err = requiredConfigInt("ping_auto_max_iterations"); err != nil {
		return cfg, err
	}

	return cfg, nil
}

func resolveConfigFile(configFile string) (string, error) {
	if configFile != "" {
		_, err := os.Stat(configFile)
		return configFile, err
	}

	const defaultConfigFile = "codex_usage.cfg"
	candidates := []string{defaultConfigFile}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), defaultConfigFile))
	}

	var lastErr error
	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		} else {
			lastErr = err
		}
	}
	if lastErr == nil {
		lastErr = os.ErrNotExist
	}
	return defaultConfigFile, lastErr
}

func requiredConfigString(key string, transform func(string) string) (string, error) {
	value := cleanConfigString(config.Get(key))
	if value == "" {
		return "", fmt.Errorf("missing required config key %q", key)
	}
	if transform != nil {
		value = transform(value)
	}
	return value, nil
}

func optionalConfigString(key, defaultValue string) string {
	model := config.GetModel()
	if model == nil {
		return defaultValue
	}
	raw, ok := (*model)[key]
	if !ok {
		return defaultValue
	}
	return cleanConfigString(raw)
}

func requiredConfigInt(key string) (int, error) {
	raw := cleanConfigString(config.Get(key))
	if raw == "" {
		return 0, fmt.Errorf("missing required config key %q", key)
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid integer config key %q: %w", key, err)
	}
	return n, nil
}

func cleanConfigString(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			if unquoted, err := strconv.Unquote(s); err == nil {
				return strings.TrimSpace(unquoted)
			}
			return strings.TrimSpace(s[1 : len(s)-1])
		}
	}
	return s
}

func unescapeConfigString(s string) string {
	quoted := `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
	if unescaped, err := strconv.Unquote(quoted); err == nil {
		return unescaped
	}
	return s
}

func expandMount(mount string) string {
	parts := strings.SplitN(mount, ":", 2)
	if len(parts) != 2 {
		return expandPath(mount)
	}
	return expandPath(parts[0]) + ":" + parts[1]
}

func expandPath(path string) string {
	path = os.ExpandEnv(cleanConfigString(path))
	if path == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
	}
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

func loadLocation(name string) (*time.Location, error) {
	name = strings.TrimSpace(name)
	if name == "" || strings.EqualFold(name, "Local") {
		return time.Local, nil
	}
	return time.LoadLocation(name)
}

func loadAuth(authPath string) (accessToken string, accountID string, err error) {
	b, err := os.ReadFile(authPath)
	if err != nil {
		return "", "", err
	}

	auth, err := decodeJSONObject(b)
	if err != nil {
		return "", "", err
	}

	accessToken = nestedString(auth, "tokens", "access_token")
	accountID = nestedString(auth, "tokens", "account_id")

	// 轻量 fallback，防止 auth.json 结构以后出现顶层字段。
	if accessToken == "" {
		accessToken = stringValue(auth["access_token"])
	}
	if accountID == "" {
		accountID = stringValue(auth["account_id"])
	}

	if accessToken == "" {
		return "", "", fmt.Errorf("missing tokens.access_token in %s", authPath)
	}
	if accountID == "" {
		return "", "", fmt.Errorf("missing tokens.account_id in %s", authPath)
	}

	return accessToken, accountID, nil
}

func fetchUsage(url, accessToken, accountID string) (map[string]interface{}, error) {
	client := &http.Client{Timeout: 60 * time.Second}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("ChatGPT-Account-Id", accountID)
	req.Header.Set("OAI-Language", "en-US")
	req.Header.Set("Origin", "https://chatgpt.com")
	req.Header.Set("Pragma", "no-cache")
	req.Header.Set("Referer", "https://chatgpt.com/")
	req.Header.Set("Sec-CH-UA", `"Chromium";v="125", "Not.A/Brand";v="24"`)
	req.Header.Set("Sec-CH-UA-Mobile", "?0")
	req.Header.Set("Sec-CH-UA-Platform", `"Linux"`)
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/125.0.0.0 Safari/537.36")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode == http.StatusUnauthorized {
		return nil, &UsageHTTPError{
			StatusCode: resp.StatusCode,
			Message:    "access_token expired or invalid",
			Body:       truncateResponseBody(body),
		}
	}
	if resp.StatusCode == http.StatusForbidden {
		bodyText := truncateResponseBody(body)
		if looksLikeHTML(bodyText) {
			return nil, &UsageRateLimitedError{StatusCode: resp.StatusCode, Body: bodyText}
		}
		return nil, &UsageHTTPError{
			StatusCode: resp.StatusCode,
			Message:    "account cannot access this endpoint or is forbidden",
			Body:       bodyText,
		}
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncateResponseBody(body))
	}

	data, err := decodeJSONObject(body)
	if err != nil {
		return nil, fmt.Errorf("decode JSON failed: %w; body=%s", err, string(body))
	}

	return data, nil
}

func looksLikeHTML(text string) bool {
	text = strings.TrimSpace(strings.ToLower(text))
	return strings.HasPrefix(text, "<html") || strings.Contains(text, "<!doctype html")
}

func truncateResponseBody(body []byte) string {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return "<empty response body>"
	}
	const maxLen = 500
	if len(text) > maxLen {
		return text[:maxLen] + "...<truncated>"
	}
	return text
}

func decodeJSONObject(b []byte) (map[string]interface{}, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()

	var data map[string]interface{}
	if err := dec.Decode(&data); err != nil {
		return nil, err
	}
	return data, nil
}

func parseRateLimits(data map[string]interface{}) (*LimitEntry, *LimitEntry) {
	var fiveHour *LimitEntry
	var weekly *LimitEntry

	for _, key := range []string{"five_hour", "five_hour_limit", "five_hour_rate_limit", "primary"} {
		if v, ok := data[key]; ok {
			fiveHour = parseLimitEntry("five_hour", v)
			if fiveHour != nil {
				break
			}
		}
	}

	for _, key := range []string{"weekly", "weekly_limit", "weekly_rate_limit", "secondary"} {
		if v, ok := data[key]; ok {
			weekly = parseLimitEntry("weekly", v)
			if weekly != nil {
				break
			}
		}
	}

	if fiveHour == nil {
		fiveHour = parseLimitEntry("five_hour", data["primary_window"])
	}
	if weekly == nil {
		weekly = parseLimitEntry("weekly", data["secondary_window"])
	}

	return relabelRateLimits(fiveHour, weekly)
}

func parseLimitEntry(name string, v interface{}) *LimitEntry {
	m := asMap(v)
	if m == nil {
		return nil
	}

	m = resolveLimitWindow(m)

	percent, hasPercent := getPercentLeft(m)
	resetAt, hasResetAt := parseTimeValue(firstValue(m, "reset_time_ms", "reset_at", "resets_at"))
	windowSeconds, hasWindowSeconds := numberValue(firstValue(m, "limit_window_seconds", "window_seconds"))

	entry := &LimitEntry{Name: name}

	if hasPercent {
		entry.PercentLeft = &percent
	}
	if hasResetAt {
		entry.ResetAt = &resetAt
	}
	if hasWindowSeconds {
		entry.WindowSeconds = &windowSeconds
	}

	return entry
}

func resolveLimitWindow(m map[string]interface{}) map[string]interface{} {
	if _, ok := m["reset_at"]; ok {
		return m
	}
	if _, ok := m["reset_time_ms"]; ok {
		return m
	}
	if child := asMap(m["primary_window"]); child != nil {
		return child
	}
	return m
}

func getPercentLeft(m map[string]interface{}) (float64, bool) {
	for _, key := range []string{"percent_left", "remaining_percent", "percent_remaining"} {
		if n, ok := numberValue(m[key]); ok {
			return n, true
		}
	}

	for _, key := range []string{"used_percent", "used_percentage"} {
		if used, ok := numberValue(m[key]); ok {
			left := 100 - used
			if left < 0 {
				left = 0
			}
			if left > 100 {
				left = 100
			}
			return left, true
		}
	}

	return 0, false
}

func relabelRateLimits(primary, secondary *LimitEntry) (*LimitEntry, *LimitEntry) {
	for _, entry := range []*LimitEntry{primary, secondary} {
		if entry == nil || entry.WindowSeconds == nil {
			continue
		}
		if inferred := inferLimitName(*entry.WindowSeconds); inferred != "" {
			entry.Name = inferred
		}
	}

	if primary != nil && secondary != nil && primary.Name == secondary.Name {
		if primary.Name == "weekly" {
			primary.Name = "five_hour"
		} else {
			secondary.Name = "weekly"
		}
	}

	if primary != nil && primary.Name == "weekly" && secondary == nil {
		return nil, primary
	}
	if secondary != nil && secondary.Name == "five_hour" && primary == nil {
		return secondary, nil
	}

	return primary, secondary
}

func inferLimitName(windowSeconds float64) string {
	if windowSeconds <= 6*3600 {
		return "five_hour"
	}
	if windowSeconds >= 6*24*3600 {
		return "weekly"
	}
	return ""
}

func printLimit(w io.Writer, label string, entry *LimitEntry, loc *time.Location) {
	if entry == nil {
		fmt.Fprintf(w, "%s: 未解析到\n", label)
		return
	}

	fmt.Fprintf(w, "%s:\n", label)
	fmt.Fprintf(w, "  remaining_percent: %s\n", formatPercent(entry.PercentLeft))
	fmt.Fprintf(w, "  reset_at:          %s\n", formatTime(entry.ResetAt, loc))
	fmt.Fprintf(w, "  window:            %s\n", formatWindow(entry.WindowSeconds))
}

func formatPercent(p *float64) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprintf("%.2f%%", *p)
}

func formatTime(t *time.Time, loc *time.Location) string {
	if t == nil {
		return "-"
	}
	return t.In(loc).Format("2006-01-02 15:04:05 MST")
}

func formatWindow(seconds *float64) string {
	if seconds == nil {
		return "-"
	}

	s := int64(*seconds)

	if s%86400 == 0 {
		return fmt.Sprintf("%dd", s/86400)
	}
	if s%3600 == 0 {
		return fmt.Sprintf("%dh", s/3600)
	}
	return fmt.Sprintf("%ds", s)
}

func firstMap(data map[string]interface{}, keys ...string) map[string]interface{} {
	for _, key := range keys {
		if m := asMap(data[key]); m != nil {
			return m
		}
	}
	return nil
}

func firstValue(m map[string]interface{}, keys ...string) interface{} {
	for _, key := range keys {
		if v, ok := m[key]; ok && v != nil {
			return v
		}
	}
	return nil
}

func asMap(v interface{}) map[string]interface{} {
	if m, ok := v.(map[string]interface{}); ok {
		return m
	}
	return nil
}

func nestedString(data map[string]interface{}, keys ...string) string {
	var cur interface{} = data
	for _, key := range keys {
		m, ok := cur.(map[string]interface{})
		if !ok {
			return ""
		}
		cur = m[key]
	}
	return stringValue(cur)
}

func stringValue(v interface{}) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func numberValue(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case string:
		s := strings.TrimSpace(strings.TrimSuffix(n, "%"))
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func parseTimeValue(v interface{}) (time.Time, bool) {
	if n, ok := numberValue(v); ok {
		if n <= 0 {
			return time.Time{}, false
		}

		// 常见情况：
		// epoch seconds:      1710000000
		// epoch milliseconds: 1710000000000
		if n > 1e11 {
			ms := int64(n)
			return time.Unix(ms/1000, (ms%1000)*int64(time.Millisecond)), true
		}

		sec := int64(n)
		nsec := int64((n - float64(sec)) * 1e9)
		return time.Unix(sec, nsec), true
	}

	if s, ok := v.(string); ok {
		s = strings.TrimSpace(s)
		if s == "" {
			return time.Time{}, false
		}

		if n, ok := numberValue(s); ok {
			return parseTimeValue(n)
		}

		for _, layout := range []string{
			time.RFC3339,
			time.RFC3339Nano,
			"2006-01-02T15:04:05Z07:00",
			"2006-01-02 15:04:05",
		} {
			if t, err := time.Parse(layout, s); err == nil {
				return t, true
			}
		}
	}

	return time.Time{}, false
}

func decodeJWTExp(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}

	payload := parts[1]
	b, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		// 有些实现可能需要补 padding。
		payload += strings.Repeat("=", (4-len(payload)%4)%4)
		b, err = base64.URLEncoding.DecodeString(payload)
		if err != nil {
			return time.Time{}, false
		}
	}

	data, err := decodeJSONObject(b)
	if err != nil {
		return time.Time{}, false
	}

	exp, ok := numberValue(data["exp"])
	if !ok {
		return time.Time{}, false
	}

	return time.Unix(int64(exp), 0), true
}

func maskAccountID(accountID string) string {
	accountID = strings.TrimSpace(accountID)
	if len(accountID) <= 8 {
		return accountID
	}
	return accountID[:4] + "..." + accountID[len(accountID)-4:]
}
