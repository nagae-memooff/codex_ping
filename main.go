package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nagae-memooff/config"
)

const defaultUsageURL = "https://chatgpt.com/backend-api/wham/usage"

type AppConfig struct {
	CodexDir   string
	UsageURL   string
	TimeZone   string
	ConfigFile string
}

type LimitEntry struct {
	Name          string
	PercentLeft   *float64
	ResetAt       *time.Time
	WindowSeconds *float64
}

func main() {
	var configFile string
	var rawJSON bool

	flag.StringVar(&configFile, "config", "codex_usage.cfg", "config file path")
	flag.BoolVar(&rawJSON, "raw-json", false, "print raw usage JSON for debugging")
	flag.Parse()

	appCfg, err := loadAppConfig(configFile)
	if err != nil {
		log.Fatalf("load config failed: %v", err)
	}

	loc, err := loadLocation(appCfg.TimeZone)
	if err != nil {
		log.Fatalf("load time zone failed: %v", err)
	}

	authPath := filepath.Join(appCfg.CodexDir, "auth.json")
	accessToken, accountID, err := loadAuth(authPath)
	if err != nil {
		log.Fatalf("load auth failed: %v", err)
	}

	if strings.HasPrefix(accessToken, "sess-") {
		log.Fatalf("invalid token type: got sess-* token, expected JWT access_token from tokens.access_token")
	}

	if exp, ok := decodeJWTExp(accessToken); ok {
		if time.Now().After(exp) {
			log.Fatalf("access_token expired at %s", exp.In(loc).Format("2006-01-02 15:04:05 MST"))
		}
	}

	usage, err := fetchUsage(appCfg.UsageURL, accessToken, accountID)
	if err != nil {
		log.Fatalf("fetch usage failed: %v", err)
	}

	if rawJSON {
		b, _ := json.MarshalIndent(usage, "", "  ")
		fmt.Println(string(b))
		fmt.Println()
	}

	rateLimits := firstMap(usage, "rate_limit", "rate_limits")
	if rateLimits == nil {
		// 保底：如果接口返回结构变成顶层就是 limit 数据，也尝试按顶层解析一次。
		rateLimits = usage
	}

	fiveHour, weekly := parseRateLimits(rateLimits)

	fmt.Printf("auth_path: %s\n", authPath)
	fmt.Printf("account_id: %s\n", maskAccountID(accountID))
	fmt.Println()

	printLimit("5小时额度", fiveHour, loc)
	printLimit("每周额度", weekly, loc)
}

func loadAppConfig(configFile string) (AppConfig, error) {
	home, _ := os.UserHomeDir()

	cfg := AppConfig{
		CodexDir:   filepath.Join(home, ".codex"),
		UsageURL:   defaultUsageURL,
		TimeZone:   "Local",
		ConfigFile: configFile,
	}

	if configFile == "" {
		return cfg, nil
	}

	_, statErr := os.Stat(configFile)
	if statErr != nil {
		// 默认配置文件不存在时，不报错，直接走 ~/.codex。
		// 如果用户显式指定了别的配置文件，则报错。
		if os.IsNotExist(statErr) && configFile == "codex_usage.cfg" {
			return cfg, nil
		}
		return cfg, statErr
	}

	if err := config.Parse(configFile); err != nil {
		return cfg, err
	}

	if v := cleanConfigString(config.Get("codex_dir")); v != "" {
		cfg.CodexDir = expandPath(v)
	}
	if v := cleanConfigString(config.Get("chatgpt_url")); v != "" {
		cfg.UsageURL = v
	}
	if v := cleanConfigString(config.Get("time_zone")); v != "" {
		cfg.TimeZone = v
	}

	return cfg, nil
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
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("ChatGPT-Account-Id", accountID)
	req.Header.Set("Origin", "https://chatgpt.com")
	req.Header.Set("Referer", "https://chatgpt.com/")
	req.Header.Set("User-Agent", "Mozilla/5.0")

	client := &http.Client{Timeout: 60 * time.Second}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("HTTP 401: access_token expired or invalid")
	}
	if resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("HTTP 403: account cannot access this endpoint or is forbidden")
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	data, err := decodeJSONObject(body)
	if err != nil {
		return nil, fmt.Errorf("decode JSON failed: %w; body=%s", err, string(body))
	}

	return data, nil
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

func printLimit(label string, entry *LimitEntry, loc *time.Location) {
	if entry == nil {
		fmt.Printf("%s: 未解析到\n", label)
		return
	}

	fmt.Printf("%s:\n", label)
	fmt.Printf("  remaining_percent: %s\n", formatPercent(entry.PercentLeft))
	fmt.Printf("  reset_at:          %s\n", formatTime(entry.ResetAt, loc))
	fmt.Printf("  window:            %s\n", formatWindow(entry.WindowSeconds))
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
