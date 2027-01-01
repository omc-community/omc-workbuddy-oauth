package main

import (
	_ "embed"
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	cooldownsResourcePath = "/cooldowns"
	cooldownsMenuTitle    = "WorkBuddy Cooldowns"
	cooldownsAPIPath      = "/workbuddy/cooldowns"
	cooldownsClearAPIPath = "/workbuddy/cooldowns/clear"
)

//go:embed webui/cooldowns.html
var cooldownsPageHTML []byte

var (
	mgmtResourceBaseMu   sync.RWMutex
	mgmtResourceBasePath = resourcePrefix
)

// listHostAuthFiles is a testable seam around host.auth.list so GET /workbuddy/cooldowns
// can enrich account labels/sites when CPA provides them, and degrade cleanly offline.
var listHostAuthFiles = fetchHostAuthFiles

func fetchHostAuthFiles(callbackID string) ([]pluginapi.HostAuthFileEntry, error) {
	if strings.TrimSpace(callbackID) == "" {
		return nil, nil
	}
	var resp struct {
		Files []pluginapi.HostAuthFileEntry `json:"files"`
	}
	if err := hostRPC("host.auth.list", map[string]any{"host_callback_id": callbackID}, &resp); err != nil {
		return nil, err
	}
	return resp.Files, nil
}

func setManagementResourceBasePath(base string) {
	trimmed := strings.TrimRight(strings.TrimSpace(base), "/")
	if trimmed == "" {
		return
	}
	mgmtResourceBaseMu.Lock()
	mgmtResourceBasePath = trimmed
	mgmtResourceBaseMu.Unlock()
}

func getManagementResourceBasePath() string {
	mgmtResourceBaseMu.RLock()
	defer mgmtResourceBaseMu.RUnlock()
	if mgmtResourceBasePath == "" {
		return resourcePrefix
	}
	return mgmtResourceBasePath
}

func resetManagementState() {
	mgmtResourceBaseMu.Lock()
	mgmtResourceBasePath = resourcePrefix
	mgmtResourceBaseMu.Unlock()
	listHostAuthFiles = fetchHostAuthFiles
}

func managementRegistration(raw []byte) map[string]any {
	if len(raw) > 0 {
		var req pluginapi.ManagementRegistrationRequest
		if json.Unmarshal(raw, &req) == nil && strings.TrimSpace(req.ResourceBasePath) != "" {
			setManagementResourceBasePath(req.ResourceBasePath)
		}
	}
	return map[string]any{
		"routes": []map[string]any{
			{
				"method":      http.MethodGet,
				"path":        cooldownsAPIPath,
				"description": "List WorkBuddy per-account per-model cooldowns, 24h quota reset timers, and current cooldown configuration.",
			},
			{
				"method":      http.MethodPost,
				"path":        cooldownsClearAPIPath,
				"description": "Manually clear active cooldown for one WorkBuddy account and model while retaining post-cooldown quota reset tracking.",
			},
		},
		"resources": []map[string]any{
			{"path": "/" + pluginLogo, "menu": "", "description": "Plugin sticker mark: the plugin's face in a store."},
			{"path": "/" + workbuddyMark, "menu": "", "description": "WorkBuddy mark for the China build's sign-in entry."},
			{"path": "/" + aiLogo, "menu": "", "description": "CodeBuddy mark for the WorkBuddy AI sign-in entry."},
			{"path": "/omc.json", "menu": "", "description": "Public, optional OMC plugin declaration."},
			{"path": cooldownsResourcePath, "menu": cooldownsMenuTitle, "description": "WorkBuddy per-account per-model cooldown and 24h quota reset countdown panel."},
		},
	}
}

func isPassiveStaticAssetPath(path string) bool {
	switch path {
	case resourcePrefix + "/" + pluginLogo,
		resourcePrefix + "/" + workbuddyMark,
		resourcePrefix + "/" + aiLogo,
		omcResourcePath:
		return true
	default:
		return false
	}
}

func isCooldownsResourcePath(rawPath string) bool {
	if rawPath == "" {
		return false
	}
	switch rawPath {
	case resourcePrefix + cooldownsResourcePath,
		"/v8/resource/plugins/" + pluginStoreID + cooldownsResourcePath,
		getManagementResourceBasePath() + cooldownsResourcePath,
		cooldownsResourcePath:
		return true
	default:
		return false
	}
}

func stripQuery(rawPath string) string {
	p := strings.TrimSpace(rawPath)
	if idx := strings.IndexByte(p, '?'); idx >= 0 {
		p = p[:idx]
	}
	return p
}

// normalizeManagementAPIPath strips CPA v0/v8 management route prefixes so handlers
// work identically under /v0/management/..., /v8/management/..., and
// /v8/management/plugin-routes/<plugin-id>/... proxy paths.
func normalizeManagementAPIPath(rawPath string) string {
	p := stripQuery(rawPath)
	if p == "" {
		return ""
	}
	for _, prefix := range []string{
		"/v8/management/plugin-routes/" + pluginStoreID,
		"/v0/management/plugin-routes/" + pluginStoreID,
		"/v8/management",
		"/v0/management",
	} {
		if strings.HasPrefix(p, prefix) {
			rest := p[len(prefix):]
			if rest == "" || strings.HasPrefix(rest, "/") {
				p = rest
				break
			}
		}
	}
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	if p != "" && !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p
}

func handleManagement(req pluginapi.ManagementRequest, callbackID string) (pluginapi.ManagementResponse, error) {
	if isPassiveStaticAssetPath(req.Path) {
		return handleManagementResource(req)
	}
	if isCooldownsResourcePath(req.Path) {
		return handleCooldownsPage(req), nil
	}
	apiPath := normalizeManagementAPIPath(req.Path)
	switch apiPath {
	case cooldownsAPIPath:
		if !strings.EqualFold(strings.TrimSpace(req.Method), http.MethodGet) {
			return methodNotAllowedResponse(http.MethodGet), nil
		}
		return handleGetCooldowns(callbackID), nil
	case cooldownsClearAPIPath:
		if !strings.EqualFold(strings.TrimSpace(req.Method), http.MethodPost) {
			return methodNotAllowedResponse(http.MethodPost), nil
		}
		return handleClearCooldown(req), nil
	default:
		return pluginapi.ManagementResponse{
			StatusCode: http.StatusNotFound,
			Headers:    http.Header{"Content-Type": {"application/json; charset=utf-8"}},
			Body:       []byte(`{"error":"not found"}`),
		}, nil
	}
}

func handleCooldownsPage(req pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	if req.Method != http.MethodGet {
		return methodNotAllowedResponse(http.MethodGet)
	}
	return pluginapi.ManagementResponse{
		StatusCode: http.StatusOK,
		Headers: http.Header{
			"Content-Type":           {"text/html; charset=utf-8"},
			"Cache-Control":          {"no-store"},
			"X-Content-Type-Options": {"nosniff"},
		},
		Body: append([]byte(nil), cooldownsPageHTML...),
	}
}

func methodNotAllowedResponse(allow string) pluginapi.ManagementResponse {
	return pluginapi.ManagementResponse{
		StatusCode: http.StatusMethodNotAllowed,
		Headers: http.Header{
			"Allow":        {allow},
			"Content-Type": {"text/plain; charset=utf-8"},
		},
		Body: []byte("method not allowed"),
	}
}

func jsonManagementResponse(status int, payload any) pluginapi.ManagementResponse {
	body, err := json.Marshal(payload)
	if err != nil {
		return pluginapi.ManagementResponse{
			StatusCode: http.StatusInternalServerError,
			Headers:    http.Header{"Content-Type": {"application/json; charset=utf-8"}},
			Body:       []byte(`{"error":"failed to encode response"}`),
		}
	}
	return pluginapi.ManagementResponse{
		StatusCode: status,
		Headers: http.Header{
			"Content-Type":           {"application/json; charset=utf-8"},
			"Cache-Control":          {"no-store"},
			"X-Content-Type-Options": {"nosniff"},
		},
		Body: body,
	}
}

type cooldownAccountView struct {
	AuthID   string `json:"auth_id"`
	Label    string `json:"label"`
	Site     string `json:"site,omitempty"`
	Provider string `json:"provider,omitempty"`
	Status   string `json:"status,omitempty"`
	Disabled bool   `json:"disabled,omitempty"`
}

type cooldownItemView struct {
	AuthID                     string  `json:"auth_id"`
	AccountLabel               string  `json:"account_label,omitempty"`
	Site                       string  `json:"site,omitempty"`
	Model                      string  `json:"model"`
	InCooldown                 bool    `json:"in_cooldown"`
	CooldownUntil              *string `json:"cooldown_until"`
	CooldownRemainingSeconds   int     `json:"cooldown_remaining_seconds"`
	CooldownSource             string  `json:"cooldown_source,omitempty"`
	CooldownReason             string  `json:"cooldown_reason"`
	StatusCode                 int     `json:"status_code,omitempty"`
	BusinessCode               string  `json:"business_code,omitempty"`
	QuotaResetAt               *string `json:"quota_reset_at"`
	QuotaResetRemainingSeconds int     `json:"quota_reset_remaining_seconds"`
	AwaitingPostCooldownReset  bool    `json:"awaiting_post_cooldown_reset"`
	LastSuccessAt              *string `json:"last_success_at"`
	LastCooldownAt             *string `json:"last_cooldown_at"`
	UpdatedAt                  *string `json:"updated_at"`
}

type cooldownConfigView struct {
	CooldownHours            int   `json:"cooldown_hours"`
	CooldownStatusCodes      []int `json:"cooldown_status_codes"`
	RateLimitCooldownMinutes int   `json:"rate_limit_cooldown_minutes"`
}

type cooldownSummaryView struct {
	TotalEntries       int `json:"total_entries"`
	ActiveCooldowns    int `json:"active_cooldowns"`
	AwaitingReset      int `json:"awaiting_reset"`
	TrackingQuotaReset int `json:"tracking_quota_reset"`
	KnownAccounts      int `json:"known_accounts"`
}

type cooldownListResponse struct {
	ServerTime string                `json:"server_time"`
	Config     cooldownConfigView    `json:"config"`
	Summary    cooldownSummaryView   `json:"summary"`
	Accounts   []cooldownAccountView `json:"accounts"`
	Items      []cooldownItemView    `json:"items"`
}

func formatRFC3339Ptr(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

func remainingSeconds(until, now time.Time) int {
	if until.IsZero() || !until.After(now) {
		return 0
	}
	secs := int(math.Ceil(until.Sub(now).Seconds()))
	if secs < 1 {
		return 1
	}
	return secs
}

func buildCooldownItemView(authID, model string, rec cooldownRecord, acct *cooldownAccountView, now time.Time) cooldownItemView {
	inCooldown := rec.CooldownUntil.After(now)
	site := normalizeCooldownSite(rec.Site)
	label := authID
	if acct != nil {
		if acct.Label != "" {
			label = acct.Label
		}
		if site == "" {
			site = normalizeCooldownSite(acct.Site)
		}
	}
	if site == "" {
		site = siteWorkBuddy
	}
	var cooldownUntilPtr *string
	cooldownSource := ""
	if inCooldown {
		cooldownUntilPtr = formatRFC3339Ptr(rec.CooldownUntil)
		cooldownSource = rec.CooldownSource
	}
	return cooldownItemView{
		AuthID:                     authID,
		AccountLabel:               label,
		Site:                       site,
		Model:                      model,
		InCooldown:                 inCooldown,
		CooldownUntil:              cooldownUntilPtr,
		CooldownRemainingSeconds:   remainingSeconds(rec.CooldownUntil, now),
		CooldownSource:             cooldownSource,
		CooldownReason:             normalizeCooldownReason(rec.CooldownReason),
		StatusCode:                 rec.StatusCode,
		BusinessCode:               rec.BusinessCode,
		QuotaResetAt:               formatRFC3339Ptr(rec.QuotaResetAt),
		QuotaResetRemainingSeconds: remainingSeconds(rec.QuotaResetAt, now),
		AwaitingPostCooldownReset:  rec.AwaitingPostCooldownReset,
		LastSuccessAt:              formatRFC3339Ptr(rec.LastSuccessAt),
		LastCooldownAt:             formatRFC3339Ptr(rec.LastCooldownAt),
		UpdatedAt:                  formatRFC3339Ptr(rec.UpdatedAt),
	}
}

func sanitizeHostWorkBuddyAccounts(callbackID string) map[string]cooldownAccountView {
	out := map[string]cooldownAccountView{}
	if listHostAuthFiles == nil {
		return out
	}
	files, err := listHostAuthFiles(callbackID)
	if err != nil || len(files) == 0 {
		return out
	}
	for _, entry := range files {
		if !isWorkBuddyProvider(entry.Provider) && !isWorkBuddyProvider(entry.Type) {
			continue
		}
		authID := firstNonEmpty(strings.TrimSpace(entry.ID), strings.TrimSpace(entry.Name))
		if authID == "" {
			continue
		}
		label := firstNonEmpty(
			strings.TrimSpace(entry.Label),
			strings.TrimSpace(entry.Account),
			strings.TrimSpace(entry.Email),
			strings.TrimSpace(entry.Name),
			authID,
		)
		site := firstNonEmpty(
			normalizeCooldownSite(entry.AccountType),
			normalizeCooldownSite(entry.Type),
			normalizeCooldownSite(entry.Provider),
			siteWorkBuddy,
		)
		out[authID] = cooldownAccountView{
			AuthID:   authID,
			Label:    label,
			Site:     site,
			Provider: firstNonEmpty(strings.TrimSpace(entry.Provider), strings.TrimSpace(entry.Type), credentialProvider),
			Status:   strings.TrimSpace(entry.Status),
			Disabled: entry.Disabled,
		}
	}
	return out
}

func handleGetCooldowns(callbackID string) pluginapi.ManagementResponse {
	now := cooldownNow().UTC()
	cfg := getConfig()
	accountsByID := sanitizeHostWorkBuddyAccounts(callbackID)
	snapshot := snapshotCooldownMap()

	items := make([]cooldownItemView, 0)
	summary := cooldownSummaryView{}

	for authID, models := range snapshot {
		acct, hasAcct := accountsByID[authID]
		var acctPtr *cooldownAccountView
		if hasAcct {
			acctPtr = &acct
		}
		for model, rec := range models {
			if !hasAcct {
				site := firstNonEmpty(normalizeCooldownSite(rec.Site), siteWorkBuddy)
				accountsByID[authID] = cooldownAccountView{
					AuthID:   authID,
					Label:    authID,
					Site:     site,
					Provider: credentialProvider,
				}
				tmp := accountsByID[authID]
				acctPtr = &tmp
				hasAcct = true
			} else if rec.Site != "" && acct.Site == siteWorkBuddy && normalizeCooldownSite(rec.Site) == siteWorkBuddyAI {
				acct.Site = siteWorkBuddyAI
				accountsByID[authID] = acct
				acctPtr = &acct
			}

			view := buildCooldownItemView(authID, model, rec, acctPtr, now)
			items = append(items, view)
			summary.TotalEntries++
			if view.InCooldown {
				summary.ActiveCooldowns++
			}
			if view.AwaitingPostCooldownReset {
				summary.AwaitingReset++
			}
			if view.QuotaResetRemainingSeconds > 0 {
				summary.TrackingQuotaReset++
			}
		}
	}

	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.InCooldown != b.InCooldown {
			return a.InCooldown
		}
		if a.InCooldown && b.InCooldown && a.CooldownRemainingSeconds != b.CooldownRemainingSeconds {
			return a.CooldownRemainingSeconds < b.CooldownRemainingSeconds
		}
		if a.AwaitingPostCooldownReset != b.AwaitingPostCooldownReset {
			return a.AwaitingPostCooldownReset
		}
		aTrack := a.QuotaResetRemainingSeconds > 0
		bTrack := b.QuotaResetRemainingSeconds > 0
		if aTrack != bTrack {
			return aTrack
		}
		if aTrack && bTrack && a.QuotaResetRemainingSeconds != b.QuotaResetRemainingSeconds {
			return a.QuotaResetRemainingSeconds < b.QuotaResetRemainingSeconds
		}
		if a.AuthID != b.AuthID {
			return a.AuthID < b.AuthID
		}
		return a.Model < b.Model
	})

	accounts := make([]cooldownAccountView, 0, len(accountsByID))
	for _, acct := range accountsByID {
		accounts = append(accounts, acct)
	}
	sort.Slice(accounts, func(i, j int) bool {
		if accounts[i].Label != accounts[j].Label {
			return strings.ToLower(accounts[i].Label) < strings.ToLower(accounts[j].Label)
		}
		return accounts[i].AuthID < accounts[j].AuthID
	})
	summary.KnownAccounts = len(accounts)

	return jsonManagementResponse(http.StatusOK, cooldownListResponse{
		ServerTime: now.Format(time.RFC3339),
		Config: cooldownConfigView{
			CooldownHours:            cfg.CooldownHours,
			CooldownStatusCodes:      configuredCooldownStatusCodes(),
			RateLimitCooldownMinutes: configuredRateLimitCooldownMinutes(),
		},
		Summary:  summary,
		Accounts: accounts,
		Items:    items,
	})
}

func handleClearCooldown(req pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	var body struct {
		AuthID string `json:"auth_id"`
		Model  string `json:"model"`
	}
	if len(req.Body) == 0 || json.Unmarshal(req.Body, &body) != nil {
		return jsonManagementResponse(http.StatusBadRequest, map[string]any{
			"error": "invalid JSON body; auth_id and model are required",
		})
	}
	authID := strings.TrimSpace(body.AuthID)
	model := normalizeCooldownModel(body.Model)
	if authID == "" || model == "" {
		return jsonManagementResponse(http.StatusBadRequest, map[string]any{
			"error": "auth_id and model are required",
		})
	}

	now := cooldownNow().UTC()
	rec, cleared := clearModelCooldown(authID, model, now)
	resp := map[string]any{
		"ok":                           true,
		"cleared":                      cleared,
		"auth_id":                      authID,
		"model":                        model,
		"cooldown_reason":              normalizeCooldownReason(rec.CooldownReason),
		"awaiting_post_cooldown_reset": rec.AwaitingPostCooldownReset,
		"server_time":                  now.Format(time.RFC3339),
	}
	if _, exists := cooldownRecordFor(authID, model); exists {
		resp["item"] = buildCooldownItemView(authID, model, rec, nil, now)
	}
	return jsonManagementResponse(http.StatusOK, resp)
}
