package main

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// defaultAppVersion and defaultCLIVersion are the desktop build and the CLI it
// bundles that the plugin presents itself as for the China build, with the
// international build's own defaults beside them. WorkBuddy refuses a chat whose
// User-Agent does not start "WorkBuddy/<version>" (error 10085), so both are
// configuration: a vendor build bump is a config change, not a new release.
const (
	defaultAppVersion    = "5.13.2"
	defaultCLIVersion    = "2.185.0"
	defaultAIAppVersion  = "5.12.5"
	defaultAICLIVersion  = "2.181.0"
	defaultCooldownHours = 24
	maxCooldownHours     = 744
	// defaultRateLimitCooldownMinutes is the fallback window for a short
	// per-(account, model) 429 rate limit, which is kept distinct from the 24h
	// quota-exhaustion cooldown. It cannot be disabled with 0.
	defaultRateLimitCooldownMinutes = 5
	maxRateLimitCooldownMinutes     = 60
)

type config struct {
	// Site is the fallback build for a login request that names no entry.
	Site string `yaml:"site"`
	// MaxConcurrency bounds simultaneous requests per credential.
	MaxConcurrency int `yaml:"max_concurrency"`
	// AppVersion is the WorkBuddy desktop version the client claims.
	AppVersion string `yaml:"app_version"`
	// CLIVersion is the CLI version the client claims.
	CLIVersion string `yaml:"cli_version"`
	// ExcludeModels are model ids this plugin never advertises. WorkBuddy's
	// product config lists models an account's plan does not include, and the
	// only way to learn that is to be refused; naming them here keeps them out
	// of the list from the first request, so CPA never routes one to this
	// credential.
	ExcludeModels []string `yaml:"exclude_models"`
	// CooldownHours is the fallback per-account×model cooldown window (and 24h
	// quota reset tracking window) in hours when upstream omits an explicit reset
	// instant. Defaults to 24.
	CooldownHours int `yaml:"cooldown_hours"`
	// CooldownStatusCodes are upstream HTTP status codes (including mapped
	// business codes such as 14018 -> 429) that trigger per-account×model
	// cooldown. Defaults to [429].
	CooldownStatusCodes []int `yaml:"cooldown_status_codes"`
	// RateLimitCooldownMinutes is the short per-account×model cooldown window
	// applied to a plain 429 rate limit (distinct from the 24h quota-exhaustion
	// cooldown). Valid range is 1..60; 0 is rejected so short rate limiting
	// cannot be silently turned off. Defaults to 5.
	RateLimitCooldownMinutes int `yaml:"rate_limit_cooldown_minutes"`

	appVersionExplicit bool
	cliVersionExplicit bool
}

var configMu sync.RWMutex
var currentConfig = defaults()

func defaults() config {
	return config{
		Site:                siteWorkBuddy,
		MaxConcurrency:      3,
		AppVersion:          defaultAppVersion,
		CLIVersion:          defaultCLIVersion,
		CooldownHours:            defaultCooldownHours,
		CooldownStatusCodes:      []int{http.StatusTooManyRequests},
		RateLimitCooldownMinutes: defaultRateLimitCooldownMinutes,
	}
}

func getConfig() config { configMu.RLock(); defer configMu.RUnlock(); return currentConfig }

func configure(raw []byte) error {
	c := defaults()
	if len(raw) > 0 {
		var in struct {
			Site                *string   `yaml:"site"`
			MaxConcurrency      *int      `yaml:"max_concurrency"`
			AppVersion          *string   `yaml:"app_version"`
			CLIVersion          *string   `yaml:"cli_version"`
			ExcludeModels       []string  `yaml:"exclude_models"`
			CooldownHours            *int      `yaml:"cooldown_hours"`
			CooldownStatusCodes      yaml.Node `yaml:"cooldown_status_codes"`
			RateLimitCooldownMinutes *int      `yaml:"rate_limit_cooldown_minutes"`
		}
		if err := yaml.Unmarshal(raw, &in); err != nil {
			return fmt.Errorf("invalid plugin configuration")
		}
		if in.Site != nil {
			c.Site = *in.Site
		}
		if in.MaxConcurrency != nil {
			c.MaxConcurrency = *in.MaxConcurrency
		}
		if in.AppVersion != nil {
			c.AppVersion = *in.AppVersion
			c.appVersionExplicit = true
		}
		if in.CLIVersion != nil {
			c.CLIVersion = *in.CLIVersion
			c.cliVersionExplicit = true
		}
		c.ExcludeModels = in.ExcludeModels
		if in.CooldownHours != nil {
			c.CooldownHours = *in.CooldownHours
		}
		if in.CooldownStatusCodes.Kind != 0 {
			codes, err := parseCooldownStatusCodes(&in.CooldownStatusCodes)
			if err != nil {
				return err
			}
			c.CooldownStatusCodes = codes
		}
		if in.RateLimitCooldownMinutes != nil {
			c.RateLimitCooldownMinutes = *in.RateLimitCooldownMinutes
		}
	}
	c.Site = strings.ToLower(strings.TrimSpace(c.Site))
	if c.Site == "" {
		c.Site = siteWorkBuddy
	}
	if _, ok := siteFor(c.Site); !ok {
		return fmt.Errorf("invalid workbuddy plugin configuration: site must be workbuddy or workbuddy-ai")
	}
	if c.MaxConcurrency < 1 || c.MaxConcurrency > 100 {
		return fmt.Errorf("invalid workbuddy plugin configuration: max_concurrency must be 1-100")
	}
	if c.CooldownHours < 1 || c.CooldownHours > maxCooldownHours {
		return fmt.Errorf("invalid workbuddy plugin configuration: cooldown_hours must be 1-%d", maxCooldownHours)
	}
	if c.RateLimitCooldownMinutes < 1 || c.RateLimitCooldownMinutes > maxRateLimitCooldownMinutes {
		return fmt.Errorf("invalid workbuddy plugin configuration: rate_limit_cooldown_minutes must be 1-%d", maxRateLimitCooldownMinutes)
	}
	var err error
	if c.AppVersion, err = cleanVersion(c.AppVersion, "app_version"); err != nil {
		return err
	}
	if c.CLIVersion, err = cleanVersion(c.CLIVersion, "cli_version"); err != nil {
		return err
	}
	excluded, err := cleanModelList(c.ExcludeModels)
	if err != nil {
		return err
	}
	c.ExcludeModels = excluded
	configMu.Lock()
	currentConfig = c
	configMu.Unlock()
	return nil
}

// parseCooldownStatusCodes accepts a YAML scalar (integer or comma/space-separated
// string) or sequence of integers/strings. Null or blank scalar falls back to the
// default [429]; an explicit empty sequence [] disables status-code cooldowns.
func parseCooldownStatusCodes(node *yaml.Node) ([]int, error) {
	if node == nil || node.Kind == 0 {
		return []int{http.StatusTooManyRequests}, nil
	}
	if node.Kind == yaml.AliasNode && node.Alias != nil {
		node = node.Alias
	}
	if node.Tag == "!!null" {
		return []int{http.StatusTooManyRequests}, nil
	}
	var rawTokens []string
	switch node.Kind {
	case yaml.ScalarNode:
		val := strings.TrimSpace(node.Value)
		if val == "" {
			return []int{http.StatusTooManyRequests}, nil
		}
		rawTokens = append(rawTokens, splitStatusTokens(val)...)
	case yaml.SequenceNode:
		if len(node.Content) == 0 {
			return []int{}, nil
		}
		for _, item := range node.Content {
			if item == nil {
				continue
			}
			if item.Kind == yaml.AliasNode && item.Alias != nil {
				item = item.Alias
			}
			if item.Kind != yaml.ScalarNode || item.Tag == "!!null" {
				return nil, fmt.Errorf("invalid workbuddy plugin configuration: cooldown_status_codes entries must be HTTP status codes")
			}
			parts := splitStatusTokens(item.Value)
			if len(parts) == 0 {
				return nil, fmt.Errorf("invalid workbuddy plugin configuration: cooldown_status_codes entry must not be empty")
			}
			rawTokens = append(rawTokens, parts...)
		}
	default:
		return nil, fmt.Errorf("invalid workbuddy plugin configuration: cooldown_status_codes must be an HTTP status code or list of status codes")
	}
	seen := make(map[int]struct{}, len(rawTokens))
	out := make([]int, 0, len(rawTokens))
	for _, tok := range rawTokens {
		code, err := strconv.Atoi(tok)
		if err != nil || code < 100 || code > 599 {
			return nil, fmt.Errorf("invalid workbuddy plugin configuration: cooldown_status_codes entry %q must be an HTTP status code (100-599)", tok)
		}
		if _, dup := seen[code]; dup {
			continue
		}
		seen[code] = struct{}{}
		out = append(out, code)
	}
	return out, nil
}

func splitStatusTokens(value string) []string {
	return strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
}

func cooldownDuration() time.Duration {
	hours := getConfig().CooldownHours
	if hours < 1 {
		hours = defaultCooldownHours
	}
	return time.Duration(hours) * time.Hour
}

// configuredRateLimitCooldownMinutes returns the effective short rate-limit
// window in minutes, falling back to the default when the current value is out
// of range.
func configuredRateLimitCooldownMinutes() int {
	minutes := getConfig().RateLimitCooldownMinutes
	if minutes < 1 || minutes > maxRateLimitCooldownMinutes {
		return defaultRateLimitCooldownMinutes
	}
	return minutes
}

// rateLimitCooldownDuration is the short per-(account, model) 429 rate-limit
// window. It is deliberately much shorter than the 24h quota-exhaustion
// window so a transient throttle does not remove an account for a day.
func rateLimitCooldownDuration() time.Duration {
	return time.Duration(configuredRateLimitCooldownMinutes()) * time.Minute
}

func configuredCooldownStatusCodes() []int {
	codes := getConfig().CooldownStatusCodes
	out := make([]int, len(codes))
	copy(out, codes)
	return out
}

func isCooldownStatusCode(status int) bool {
	if status < 100 || status > 599 {
		return false
	}
	for _, code := range getConfig().CooldownStatusCodes {
		if code == status {
			return true
		}
	}
	return false
}

// cleanModelList normalizes the model ids a config names: trimmed, lowercased,
// deduplicated, and kept to ids a model can actually have. A value that cannot
// be a model id is a configuration error rather than a silently ignored line.
func cleanModelList(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			id := strings.ToLower(strings.TrimSpace(part))
			if id == "" {
				continue
			}
			if len(id) > 128 || !modelIDLike.MatchString(id) {
				return nil, fmt.Errorf("invalid workbuddy plugin configuration: exclude_models entry %q is not a model id", part)
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out, nil
}

// modelExcluded reports a model the configuration keeps out of the published
// list, whatever WorkBuddy's own config says about it.
func modelExcluded(model string) bool {
	want := strings.ToLower(strings.TrimSpace(model))
	if want == "" {
		return false
	}
	for _, id := range getConfig().ExcludeModels {
		if id == want {
			return true
		}
	}
	return false
}

// cleanVersion keeps a version string usable in a User-Agent: digits and dots,
// short, and never blank.
func cleanVersion(value, field string) (string, error) {
	v := strings.TrimSpace(value)
	if v == "" {
		return "", fmt.Errorf("invalid workbuddy plugin configuration: %s must not be empty", field)
	}
	if len(v) > 32 {
		return "", fmt.Errorf("invalid workbuddy plugin configuration: %s must be at most 32 characters", field)
	}
	for _, r := range v {
		if (r < '0' || r > '9') && r != '.' && r != '-' && r != '+' && r != '_' {
			return "", fmt.Errorf("invalid workbuddy plugin configuration: %s must be a version string", field)
		}
	}
	return v, nil
}

// configuredSpec adopts the pinned client identity, so the build a config names
// is what every request claims. When app_version / cli_version are left at their
// defaults, each build keeps its own shipped desktop and CLI version.
func configuredSpec(id string) (siteSpec, bool) {
	s, ok := siteFor(id)
	if !ok {
		return s, false
	}
	cfg := getConfig()
	if cfg.appVersionExplicit {
		s.App = cfg.AppVersion
	}
	if cfg.cliVersionExplicit {
		s.CLI = cfg.CLIVersion
	}
	return s, true
}
