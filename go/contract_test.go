package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestRegistrationContract(t *testing.T) {
	out, err := handleMethod("plugin.register", nil)
	if err != nil {
		t.Fatal(err)
	}
	reg, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("registration = %T", out)
	}
	if reg["schema_version"] != pluginabi.SchemaVersion || pluginabi.SchemaVersion != 10 {
		t.Fatalf("schema = %v", reg["schema_version"])
	}
	meta := reg["metadata"].(pluginapi.Metadata)
	if meta.Name != "OMC WorkBuddy OAuth" || meta.Version != pluginVersion {
		t.Fatalf("metadata = %+v", meta)
	}
	if meta.Logo != publicAssetBaseURL+pluginLogo {
		t.Fatalf("logo = %q", meta.Logo)
	}
	if len(meta.ConfigFields) != 8 {
		t.Fatalf("config fields = %+v", meta.ConfigFields)
	}
	for _, field := range meta.ConfigFields {
		if field.Default == nil || field.Description == "" {
			t.Fatalf("field %q has no default or description", field.Name)
		}
	}
	fieldsByName := map[string]pluginapi.ConfigField{}
	for _, field := range meta.ConfigFields {
		fieldsByName[field.Name] = field
	}
	if exclude, ok := fieldsByName["exclude_models"]; !ok || exclude.Type != pluginapi.ConfigFieldTypeArray {
		t.Fatalf("exclude_models field = %+v", exclude)
	}
	if ch, ok := fieldsByName["cooldown_hours"]; !ok || ch.Type != pluginapi.ConfigFieldTypeInteger || ch.Default != defaultCooldownHours {
		t.Fatalf("cooldown_hours field = %+v", ch)
	}
	if codes, ok := fieldsByName["cooldown_status_codes"]; !ok || codes.Type != pluginapi.ConfigFieldTypeArray || !reflect.DeepEqual(codes.Default, []int{http.StatusTooManyRequests}) {
		t.Fatalf("cooldown_status_codes field = %+v", codes)
	}
	if rl, ok := fieldsByName["rate_limit_cooldown_minutes"]; !ok || rl.Type != pluginapi.ConfigFieldTypeInteger || rl.Default != defaultRateLimitCooldownMinutes {
		t.Fatalf("rate_limit_cooldown_minutes field = %+v", rl)
	}
	if rl := fieldsByName["rate_limit_cooldown_minutes"]; rl.Default != 5 {
		t.Fatalf("rate_limit_cooldown_minutes default = %v, want 5", rl.Default)
	}
	caps := reg["capabilities"].(map[string]any)
	if caps["executor_input_formats"].([]string)[0] != "openai" || caps["executor_output_formats"].([]string)[0] != "openai" {
		t.Fatalf("formats = %v", caps)
	}
	if caps["executor_model_scope"] != "oauth" {
		t.Fatalf("scope = %v", caps["executor_model_scope"])
	}
	if caps["scheduler"] != true || caps["scheduler_across_priorities"] != true {
		t.Fatalf("scheduler capabilities = %v", caps)
	}
}

func TestAuthIdentifierPublishesTwoEntries(t *testing.T) {
	out, err := handleMethod("auth.identifier", nil)
	if err != nil {
		t.Fatal(err)
	}
	got := out.(map[string]any)
	if got["identifier"] != credentialProvider || got["credential_providers"].([]string)[0] != credentialProvider {
		t.Fatalf("identifier = %v", got)
	}
	ids := got["identifiers"].([]string)
	if len(ids) != 2 || ids[0] != siteWorkBuddy || ids[1] != siteWorkBuddyAI {
		t.Fatalf("identifiers = %v", ids)
	}
	entries := got["entries"].([]pluginapi.AuthProviderEntry)
	if len(entries) != 2 {
		t.Fatalf("entries = %v", entries)
	}
	if entries[0].Identifier != siteWorkBuddy || entries[0].Name != "WorkBuddy" || entries[1].Name != "WorkBuddy AI" {
		t.Fatalf("entries = %+v", entries)
	}
	if entries[0].Logo == entries[1].Logo {
		t.Fatal("the two entries share one logo")
	}
	if entries[0].Logo != publicAssetBaseURL+"workbuddy.svg" || entries[1].Logo != publicAssetBaseURL+"codebuddy-color.svg" {
		t.Fatalf("logos = %q %q", entries[0].Logo, entries[1].Logo)
	}
	for _, method := range []string{"executor.identifier", "quota.identifier"} {
		out, err := handleMethod(method, nil)
		if err != nil {
			t.Fatal(err)
		}
		if out.(map[string]string)["identifier"] != credentialProvider {
			t.Fatalf("%s = %v", method, out)
		}
	}
}

func TestParseAuthReadsPersistedFile(t *testing.T) {
	raw := map[string]any{
		"type":            "workbuddy",
		"site":            siteWorkBuddyAI,
		"access":          "at",
		"refresh":         "rt",
		"expires":         1900000000000,
		"uid":             "u-1",
		"name":            "Ada",
		"enterprise_id":   "ent-1",
		"enterprise_name": "Acme",
		"oauth_provider":  siteWorkBuddyAI,
	}
	body, _ := json.Marshal(raw)
	req, _ := json.Marshal(pluginapi.AuthParseRequest{Provider: siteWorkBuddyAI, FileName: "workbuddy-x.json", RawJSON: body})
	out, err := handleMethod("auth.parse", req)
	if err != nil {
		t.Fatal(err)
	}
	resp := out.(pluginapi.AuthParseResponse)
	if !resp.Handled || resp.Auth.Provider != credentialProvider {
		t.Fatalf("parse = %+v", resp)
	}
	if resp.Auth.Metadata["oauth_provider"] != siteWorkBuddyAI {
		t.Fatalf("auth = %+v", resp.Auth)
	}
	if resp.Auth.Label != "Ada · Acme" {
		t.Fatalf("label = %q", resp.Auth.Label)
	}
	if resp.Auth.ID != "workbuddy-x.json" || resp.Auth.FileName != "workbuddy-x.json" {
		t.Fatalf("identity = %q %q", resp.Auth.ID, resp.Auth.FileName)
	}
}

// The management API writes fields such as note next to the credential, and CPA
// rebuilds the runtime auth from parseAuth's metadata on every reload. A parser
// that republishes identity keys alone makes those writes read back as
// unpersisted (the console reports "CPA did not persist note").
func TestParseAuthPreservesManagementFields(t *testing.T) {
	persisted := map[string]any{
		"type":            "workbuddy",
		"site":            siteWorkBuddyAI,
		"access":          "at",
		"refresh":         "rt",
		"expires":         1900000000000,
		"uid":             "u-1",
		"name":            "Ada",
		"enterprise_id":   "ent-1",
		"enterprise_name": "Acme",
		"email":           "dev@example.test",
		"oauth_provider":  "stale-entry",
		"note":            "work account",
		"prefix":          "w",
		"priority":        7,
		"weight":          3,
		"proxy_url":       "http://proxy.test:8080",
		"disable_cooling": true,
		"websockets":      false,
		"using_api":       true,
		"expired":         "2030-01-01T00:00:00Z",
		"request_retry":   2,
		"headers":         map[string]any{"X-Test": "1"},
		"excluded_models": []any{"m1"},
		"model_aliases":   []any{map[string]any{"name": "m", "alias": "a"}},
	}
	body, err := json.Marshal(persisted)
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	if err := json.Unmarshal(body, &want); err != nil {
		t.Fatal(err)
	}
	credentialKeys := map[string]bool{"site": true, "access": true, "refresh": true, "expires": true, "uid": true, "name": true, "enterprise_id": true, "enterprise_name": true}
	resp := parseAuth(pluginapi.AuthParseRequest{Provider: siteWorkBuddyAI, FileName: "workbuddy-x.json", RawJSON: body})
	if !resp.Handled {
		t.Fatal("credential not recognized")
	}
	for key, expected := range want {
		switch key {
		case "type", "email", "oauth_provider":
			continue
		}
		if credentialKeys[key] {
			continue
		}
		if got := resp.Auth.Metadata[key]; !reflect.DeepEqual(got, expected) {
			t.Fatalf("metadata[%q] = %#v, want %#v", key, got, expected)
		}
	}
	if got := resp.Auth.Metadata["type"]; got != credentialProvider {
		t.Fatalf("type = %#v", got)
	}
	if got := resp.Auth.Metadata["email"]; got != want["email"] {
		t.Fatalf("email = %#v", got)
	}
	if got := resp.Auth.Metadata["oauth_provider"]; got != siteWorkBuddyAI {
		t.Fatalf("oauth_provider = %#v", got)
	}
	for key := range credentialKeys {
		if _, ok := resp.Auth.Metadata[key]; ok {
			t.Fatalf("metadata[%q] echoed the credential; a stale copy would overwrite refreshed storage", key)
		}
	}
	if string(resp.Auth.StorageJSON) != string(body) {
		t.Fatal("storage did not round-trip the auth file")
	}
}

func TestParseAuthRejectsForeignFiles(t *testing.T) {
	cases := []string{
		`{"type":"qoder","site":"workbuddy","uid":"u","access":"a"}`,
		`{"type":"workbuddy","site":"elsewhere","uid":"u","access":"a"}`,
		`{"type":"workbuddy","site":"workbuddy","uid":"u"}`,
		`{"type":"workbuddy","site":"workbuddy","access":"a"}`,
	}
	for _, body := range cases {
		req, _ := json.Marshal(pluginapi.AuthParseRequest{RawJSON: []byte(body)})
		out, err := handleMethod("auth.parse", req)
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if out.(pluginapi.AuthParseResponse).Handled {
			t.Fatalf("%s was accepted", body)
		}
	}
	req, _ := json.Marshal(pluginapi.AuthParseRequest{Provider: "qoder", RawJSON: []byte(`{"type":"workbuddy","site":"workbuddy","uid":"u","access":"a"}`)})
	out, err := handleMethod("auth.parse", req)
	if err != nil {
		t.Fatal(err)
	}
	if out.(pluginapi.AuthParseResponse).Handled {
		t.Fatal("a qoder login entry claimed a WorkBuddy auth file")
	}
}

func TestManagementServesPublishedBytes(t *testing.T) {
	for name, contentType := range map[string]string{"logo.png": "image/png", "workbuddy.svg": "image/svg+xml", "codebuddy-color.svg": "image/svg+xml"} {
		want, err := os.ReadFile("../assets/" + name)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := handleMethod("management.handle", mustJSON(t, map[string]any{
			"Method": http.MethodGet,
			"Path":   resourcePrefix + "/" + name,
		}))
		if err != nil {
			t.Fatal(err)
		}
		got := resp.(pluginapi.ManagementResponse)
		if got.StatusCode != http.StatusOK || !bytes.Equal(got.Body, want) {
			t.Fatalf("%s: status %d, %d bytes", name, got.StatusCode, len(got.Body))
		}
		if got.Headers.Get("Content-Type") != contentType || got.Headers.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s headers = %v", name, got.Headers)
		}
	}
	resp, _ := handleMethod("management.handle", mustJSON(t, map[string]any{"Method": http.MethodGet, "Path": omcResourcePath}))
	descriptor := resp.(pluginapi.ManagementResponse)
	if descriptor.Headers.Get("Content-Type") != "application/json; charset=utf-8" || string(descriptor.Body) != omcDescriptorJSON {
		t.Fatal("the declaration is not served as the bytes the plugin embeds")
	}
	var document map[string]any
	if err := json.Unmarshal(descriptor.Body, &document); err != nil {
		t.Fatal(err)
	}
	if document["plugin_id"] != pluginStoreID || document["plugin_version"] != pluginVersion {
		t.Fatalf("declaration = %v", document)
	}
}

// TestPublicDescriptorI18nDescriptions pins the baseline omc.json i18n contract:
// exactly the four approved public description locales, all present and nonempty,
// and kept in sync with the new cooldown features. The plugin exposes no other
// locale machinery (ConfigField.Description stays a single English string).
func TestPublicDescriptorI18nDescriptions(t *testing.T) {
	raw, err := os.ReadFile("assets/omc.json")
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != omcDescriptorJSON {
		t.Fatal("embedded descriptor differs from assets/omc.json")
	}
	var doc struct {
		PluginVersion string `json:"plugin_version"`
		I18n          struct {
			Description map[string]string `json:"description"`
		} `json:"i18n"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.PluginVersion != "0.1.17" || pluginVersion != "0.1.17" {
		t.Fatalf("version = %q / %q, want 0.1.17", doc.PluginVersion, pluginVersion)
	}
	if len(doc.I18n.Description) != 4 {
		t.Fatalf("i18n.description locales = %v, want zh/en/zh-Hant/ms", doc.I18n.Description)
	}
	for _, locale := range []string{"zh", "en", "zh-Hant", "ms"} {
		text := strings.TrimSpace(doc.I18n.Description[locale])
		if text == "" {
			t.Fatalf("locale %q description is empty", locale)
		}
		if !strings.Contains(text, "5") || !strings.Contains(text, "24") {
			t.Fatalf("locale %q description is out of sync with the 5m/24h cooldown feature: %q", locale, text)
		}
	}
}

func TestManagementRejectsWritesAndUnknownPaths(t *testing.T) {
	resp, _ := handleMethod("management.handle", mustJSON(t, map[string]any{"Method": http.MethodPost, "Path": resourcePrefix + "/workbuddy.svg"}))
	if got := resp.(pluginapi.ManagementResponse); got.StatusCode != http.StatusMethodNotAllowed || got.Headers.Get("Allow") != http.MethodGet {
		t.Fatalf("write = %+v", got)
	}
	resp, _ = handleMethod("management.handle", mustJSON(t, map[string]any{"Method": http.MethodGet, "Path": resourcePrefix + "/other.svg"}))
	if got := resp.(pluginapi.ManagementResponse); got.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown path = %+v", got)
	}
}

func TestEmbeddedAssetsMatchPublishedOnes(t *testing.T) {
	// The declaration is authored where the plugin embeds it; the three marks are
	// published from assets/ and embedded from go/assets/.
	for _, name := range []string{"logo.png", "workbuddy.svg", "codebuddy-color.svg"} {
		published, err := os.ReadFile("../assets/" + name)
		if err != nil {
			t.Fatal(err)
		}
		embedded, err := os.ReadFile("assets/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(published, embedded) {
			t.Fatalf("%s differs between assets/ and go/assets/", name)
		}
	}
}

func TestConfigurationValidation(t *testing.T) {
	valid := []string{
		"",
		"site: workbuddy-ai",
		"site: workbuddy\nmax_concurrency: 5",
		"app_version: 5.10.0\ncli_version: 2.200.0",
	}
	for _, raw := range valid {
		if err := configure([]byte(raw)); err != nil {
			t.Fatalf("%q: %v", raw, err)
		}
	}
	invalid := []string{
		"site: qoder",
		"max_concurrency: 0",
		"max_concurrency: 101",
		"app_version: \"\"",
		"cli_version: 2.165.0 ; rm -rf /",
	}
	for _, raw := range invalid {
		if err := configure([]byte(raw)); err == nil {
			t.Fatalf("%q was accepted", raw)
		}
	}
	if err := configure(nil); err != nil {
		t.Fatal(err)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
