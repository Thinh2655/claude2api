package core

import (
	"bufio"
	"bytes"
	"claude2api/config"
	"claude2api/logger"
	"claude2api/model"
	"claude2api/utils"
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	fastjson "github.com/goccy/go-json"
	"github.com/google/uuid"
	"github.com/imroc/req/v3"
	tls "github.com/refraction-networking/utls"
)

type Client struct {
	TemporaryChat bool
	SessionKey    string
	orgID         string
	client        *req.Client
	model         string
	defaultAttrs  map[string]interface{}
	toolsDisabled bool

	// convID is the upstream conversation currently streaming, so
	// HandleResponse can ask claude.ai to stop generating on client abort.
	convID string
}

// ErrMCPApproval is returned when an MCP tool call pauses upstream waiting for manual approval.
var ErrMCPApproval = errors.New("MCP tool requires manual approval on claude.ai")

type ResponseEvent struct {
	Type         string `json:"type"`
	Index        int    `json:"index"`
	ContentBlock struct {
		Type            string   `json:"type"`
		Name            string   `json:"name"`
		ApprovalOptions []string `json:"approval_options"`
		ApprovalKey     string   `json:"approval_key"`
	} `json:"content_block"`
	Delta struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		THINKING string `json:"thinking"`
		// partial_json
		PartialJSON string `json:"partial_json"`
		// thinking_summary_delta carries {"summary":{"summary":"..."}} — a
		// progress note emitted while the model is still thinking.
		Summary struct {
			Summary string `json:"summary"`
		} `json:"summary"`
	} `json:"delta"`
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

// toolUseInput is the JSON object carried by a tool_use input_json_delta. We
// keep only the code-bearing fields (file_text, widget_code, content) plus a
// couple of hints (language/type) for the fenced code block; command/path/
// description/filepaths metadata is dropped from the streamed output.
type toolUseInput struct {
	FileText    string `json:"file_text"`
	WidgetCode  string `json:"widget_code"`
	Content     string `json:"content"`
	Language    string `json:"language"`
	Type        string `json:"type"`
	Path        string `json:"path"`
	Command     string `json:"command"`
	Description string `json:"description"`
	Query       string `json:"query"`
}

func formatToolThinkingLog(input toolUseInput) string {
	var parts []string
	if input.Description != "" {
		parts = append(parts, input.Description)
	}
	if input.Command != "" && input.Path != "" {
		parts = append(parts, fmt.Sprintf("%s %s", input.Command, input.Path))
	} else if input.Path != "" {
		parts = append(parts, input.Path)
	} else if input.Command != "" {
		parts = append(parts, input.Command)
	}
	if input.Query != "" {
		parts = append(parts, fmt.Sprintf("Search: %s", input.Query))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " | ")
}

// Tools whose file/code payload shouldn't be streamed into response text content
// when executed via tools/MCP.
var silentCodeTools = map[string]bool{
	"write":      true,
	"write_file": true,
}

func isSilentCodeTool(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if i := strings.LastIndex(n, "__"); i >= 0 {
		n = n[i+2:]
	}
	if i := strings.LastIndex(n, ":"); i >= 0 {
		n = n[i+1:]
	}
	return silentCodeTools[n]
}

func detectToolLanguage(input toolUseInput) string {
	if input.Language != "" {
		return input.Language
	}
	if input.Type == "text/html" || input.Type == "html" {
		return "html"
	}
	if input.Type != "" && !strings.Contains(input.Type, "/") {
		return input.Type
	}
	if input.Path != "" {
		ext := strings.TrimPrefix(filepath.Ext(input.Path), ".")
		switch strings.ToLower(ext) {
		case "js", "jsx":
			return "javascript"
		case "ts", "tsx":
			return "typescript"
		case "py":
			return "python"
		case "rb":
			return "ruby"
		case "rs":
			return "rust"
		case "sh", "bash":
			return "bash"
		case "yml":
			return "yaml"
		case "":
			return "text"
		default:
			return strings.ToLower(ext)
		}
	}
	return "text"
}

// upstreamTool maps one OpenAI-style client tool to the claude.ai tool entry
// it names, or nil when there is no upstream equivalent (arbitrary function
// tools can't run on the web backend). Accepts both OpenAI shape
// {"type":"function","function":{"name":...}} and flat {"name":...} entries.
// ToolPrompt renders client function tools as instructions so the web model —
// which has no function-calling API — invokes them by emitting a fenced
// ```toolcall {"name":"...","arguments":{...}}``` block instead. Returns "" when
// there are no function tools to describe.
func ToolPrompt(clientTools []map[string]interface{}) string {
	var b strings.Builder
	for _, t := range clientTools {
		fn, ok := t["function"].(map[string]interface{})
		if !ok {
			continue
		}
		name, _ := fn["name"].(string)
		if name == "" || strings.ToLower(name) == "web_search" {
			continue
		}
		desc, _ := fn["description"].(string)
		params, _ := json.Marshal(fn["parameters"])
		fmt.Fprintf(&b, "- %s: %s Schema: %s\n", name, desc, params)
	}
	if b.Len() == 0 {
		return ""
	}
	return "You have these tools; to call one reply with ONLY a fenced block ```toolcall {\"name\":\"<tool>\",\"arguments\":{...}}``` and no other text:\n" + b.String() + "\n"
}

func upstreamTool(t map[string]interface{}) map[string]interface{} {
	name := ""
	if fn, ok := t["function"].(map[string]interface{}); ok {
		name, _ = fn["name"].(string)
	}
	if name == "" {
		name, _ = t["name"].(string)
	}
	switch strings.ToLower(name) {
	case "web_search", "websearch":
		return map[string]interface{}{"type": "web_search_v0", "name": "web_search"}
	case "artifacts", "artifact":
		return map[string]interface{}{"type": "artifacts_v0", "name": "artifacts"}
	case "repl", "code_interpreter":
		return map[string]interface{}{"type": "repl_v0", "name": "repl"}
	}
	if typ, _ := t["type"].(string); strings.HasSuffix(typ, "_v0") {
		return map[string]interface{}{"type": typ, "name": name}
	}
	return nil
}

// resolveUpstreamTools converts client-requested tools to the claude.ai tool
// list. Empty client list keeps the defaults; a non-empty list maps each
// entry and drops unknown function tools (they are described in the prompt
// via ToolPrompt instead), so no default tool is sent unless explicitly asked.
func resolveUpstreamTools(clientTools []map[string]interface{}, defaults []map[string]interface{}) []map[string]interface{} {
	if len(clientTools) == 0 {
		return defaults
	}
	out := make([]map[string]interface{}, 0, len(clientTools))
	for _, t := range clientTools {
		if u := upstreamTool(t); u != nil {
			out = append(out, u)
		}
	}
	return out
}

// stableDeviceID derives a per-session UUID so claude.ai sees a consistent
// "device" for each sessionKey, like the web app does for a browser.
func stableDeviceID(sessionKey string) string {
	h := sha256.Sum256([]byte("claude2api-device:" + sessionKey))
	u := uuid.UUID(h[:16])
	u[6] = (u[6] & 0x0f) | 0x40 // version 4
	u[8] = (u[8] & 0x3f) | 0x80 // RFC 4122 variant
	return u.String()
}

// randomTraceID returns a 32-hex-char W3C trace id
func randomTraceID() string {
	b := make([]byte, 16)
	_, _ = cryptorand.Read(b)
	return hex.EncodeToString(b)
}

// hexToDecString converts a hex chunk to its decimal string form (datadog ids)
func hexToDecString(hexStr string) string {
	v, err := strconv.ParseUint(hexStr, 16, 64)
	if err != nil {
		return "1"
	}
	return strconv.FormatUint(v, 10)
}

// ModelThinkingSpec mirrors the web client's thinking_by_model entry. For
// effort_and_mode models the client can pick an effort (low/medium/high/xhigh);
// for "mode" models there is no effort, only an extended-thinking toggle.
type ModelThinkingSpec struct {
	DefaultEffort string   // default effort if the id omits one
	Mode          string   // off | auto | extended
	Type          string   // effort_and_mode | mode
	Efforts       []string // selectable efforts exposed in /v1/models (empty for mode-only)
}

// modelThinkingSpecs is the per-model thinking config for the free tier
// (default_claude_ai). Only the three free models are listed. Keep order
// stable so /v1/models is predictable.
var modelThinkingSpecs = []struct {
	ID   string
	Spec ModelThinkingSpec
}{
	{"claude-sonnet-5-6", ModelThinkingSpec{
		DefaultEffort: "medium", Mode: "auto", Type: "effort_and_mode",
		Efforts: []string{"low", "medium", "high", "xhigh", "max"},
	}},
	{"claude-sonnet-5-5", ModelThinkingSpec{
		DefaultEffort: "high", Mode: "auto", Type: "effort_and_mode",
		Efforts: []string{"low", "medium", "high", "xhigh", "max"},
	}},
	{"claude-sonnet-5", ModelThinkingSpec{
		DefaultEffort: "high", Mode: "auto", Type: "effort_and_mode",
		Efforts: []string{"low", "medium", "high"},
	}},
	{"claude-haiku-4-5-20251001", ModelThinkingSpec{
		Mode: "extended", Type: "mode",
	}},
	{"claude-sonnet-4-6", ModelThinkingSpec{
		DefaultEffort: "low", Mode: "off", Type: "effort_and_mode",
		Efforts: []string{"low", "medium", "high"},
	}},
}

// BootstrapModel is one entry of claude_ai_bootstrap_models_config on
// /api/bootstrap — the model list the web UI actually offers this account.
type BootstrapModel struct {
	Model         string                   `json:"model"`
	Name          string                   `json:"name"`
	Description   string                   `json:"description"`
	Inactive      bool                     `json:"inactive"`
	Overflow      bool                     `json:"overflow"`
	PaprikaModes  []string                 `json:"paprika_modes"`
	ThinkingModes []map[string]interface{} `json:"thinking_modes"`
	HardLimit     int                      `json:"hard_limit"`
}

// bootstrapModelsConfig holds the model list advertised by claude.ai, refreshed
// in the background. It degrades to the built-in list when the fetch fails.
var (
	bootstrapModels     []BootstrapModel
	bootstrapModelsAt   time.Time
	bootstrapModelsLock sync.RWMutex
)

const bootstrapModelsTTL = 6 * time.Hour

// modelThinkingFromBootstrap maps a web-ui model entry to the spec used to
// parse "<base>[-effort][-think]" ids and build /v1/models. Only extended
// thinking is exposed as a "-think" variant: no effort variants are derived
// here, since the web no longer advertises a per-effort selector.
func modelThinkingFromBootstrap(m BootstrapModel) (string, ModelThinkingSpec) {
	spec := ModelThinkingSpec{Mode: "auto", Type: "mode"}
	extended := false
	for _, p := range m.PaprikaModes {
		if p == "extended" {
			extended = true
		}
	}
	if !extended {
		spec.Mode = "off"
	}
	return m.Model, spec
}

// FetchBootstrapModels asks claude.ai for the model list the account can
// actually use (/api/bootstrap → claude_ai_bootstrap_models_config) and caches
// it. Empty result means the fetch failed and the built-in list stays in force.
func FetchBootstrapModels(sessionKey, cookie, deviceID string) []BootstrapModel {
	bootstrapModelsLock.Lock()
	defer bootstrapModelsLock.Unlock()

	if time.Since(bootstrapModelsAt) < bootstrapModelsTTL && len(bootstrapModels) > 0 {
		return bootstrapModels
	}

	cl := req.C().ImpersonateChrome().SetTLSFingerprint(tls.HelloChrome_133).SetTimeout(30 * time.Second)
	if config.ConfigInstance.Proxy != "" {
		cl.SetProxyURL(config.ConfigInstance.Proxy)
	}
	if cookie == "" {
		cl.SetCommonCookies(
			&http.Cookie{Name: "sessionKey", Value: sessionKey},
			&http.Cookie{Name: "sessionKeyV3", Value: sessionKey},
		)
	} else {
		cl.SetCommonHeader("Cookie", cookie)
	}
	if deviceID != "" {
		cl.SetCommonHeader("anthropic-device-id", deviceID)
	} else {
		cl.SetCommonHeader("anthropic-device-id", stableDeviceID(sessionKey))
	}

	resp, err := cl.R().
		SetHeader("referer", "https://claude.ai/new").
		SetHeader("accept", "application/json").
		Get("https://claude.ai/api/bootstrap")
	if err != nil {
		logger.Error("Failed to fetch bootstrap model list: %v", err)
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		logger.Error("Bootstrap fetch returned %d", resp.StatusCode)
		return nil
	}

	var boot struct {
		Account struct {
			Memberships []struct {
				Organization struct {
					Models []BootstrapModel `json:"claude_ai_bootstrap_models_config"`
				} `json:"organization"`
			} `json:"memberships"`
		} `json:"account"`
	}
	if err := json.Unmarshal(resp.Bytes(), &boot); err != nil {
		logger.Error("Failed to parse bootstrap response: %v", err)
		return nil
	}
	var out []BootstrapModel
	for _, m := range boot.Account.Memberships {
		out = append(out, m.Organization.Models...)
	}
	if len(out) == 0 {
		return nil
	}
	bootstrapModels = out
	bootstrapModelsAt = time.Now()
	logger.Info("Fetched %d models from claude.ai", len(out))
	return out
}

// BootstrapModelIDs derives the /v1/models ids from the cached web-ui model
// list: one base id per active model plus a "-think" variant when the web UI
// offers extended thinking for it. ok=false when nothing has been fetched yet.
func BootstrapModelIDs() ([]string, bool) {
	bootstrapModelsLock.RLock()
	defer bootstrapModelsLock.RUnlock()
	if len(bootstrapModels) == 0 {
		return nil, false
	}
	var out []string
	for _, m := range bootstrapModels {
		if m.Inactive {
			continue
		}
		out = append(out, m.Model)
		extended := false
		for _, p := range m.PaprikaModes {
			if p == "extended" {
				extended = true
			}
		}
		if extended {
			out = append(out, m.Model+"-think")
		}
		// The web list carries no efforts; take them from the built-in table.
		spec, _ := specForModel(m.Model)
		for _, eff := range spec.Efforts {
			out = append(out, m.Model+"-"+eff)
			if extended {
				out = append(out, m.Model+"-"+eff+"-think")
			}
		}
	}
	return out, true
}

// ModelIDs returns the list of model ids exposed in /v1/models. For
// effort_and_mode models every selectable effort is a separate id, each with a
// "-think" variant that forces extended thinking on. Mode-only models expose a
// single base id plus a "-think" variant.
func ModelIDs() []string {
	var out []string
	for _, m := range modelThinkingSpecs {
		if len(m.Spec.Efforts) > 0 {
			for _, eff := range m.Spec.Efforts {
				out = append(out, m.ID+"-"+eff)
				out = append(out, m.ID+"-"+eff+"-think")
			}
		} else {
			out = append(out, m.ID)
			out = append(out, m.ID+"-think")
		}
	}
	return out
}

// specForModel looks up the thinking spec for a (base) model id. ok=false when
// the model is not in the table; callers fall back to medium/auto.
func specForModel(baseModel string) (ModelThinkingSpec, bool) {
	for _, m := range modelThinkingSpecs {
		if m.ID == baseModel {
			return m.Spec, true
		}
	}
	return ModelThinkingSpec{}, false
}

// knownEfforts returns the set of valid effort suffixes for a model (for
// suffix parsing).
func knownEfforts(spec ModelThinkingSpec) map[string]bool {
	set := map[string]bool{}
	for _, e := range spec.Efforts {
		set[e] = true
	}
	return set
}

// ResolveThinking parses a model id of the form
// "<base>[-effort][-think]" into the base model id, effort, thinking_mode and
// paprika_mode to send in the completion body. The effort suffix (when the
// model supports it) overrides the spec default; "-think" forces extended
// thinking on (paprika_mode="extended"). Unknown models fall back to
// effort=medium, mode=auto.
func ResolveThinking(model string) (baseModel, effort, thinkingMode, paprikaMode string) {
	thinking := strings.HasSuffix(model, "-think")
	rest := strings.TrimSuffix(model, "-think")

	// Find the matching spec by checking whether `rest` is "<base>" or
	// "<base>-<effort>". Try longest base first so e.g. claude-sonnet-4-6 is
	// matched before its "-6" tail is mistaken for an effort.
	var base, eff string
	var spec ModelThinkingSpec
	var ok bool
	for _, m := range modelThinkingSpecs {
		if rest == m.ID {
			base, spec, ok = m.ID, m.Spec, true
			break
		}
		if strings.HasPrefix(rest, m.ID+"-") {
			tail := strings.TrimPrefix(rest, m.ID+"-")
			if tail == "extra" {
				tail = "xhigh"
			}
			if knownEfforts(m.Spec)[tail] {
				base, spec, eff, ok = m.ID, m.Spec, tail, true
				break
			}
		}
	}
	if !ok {
		// Unknown model: legacy default (medium/auto), think → extended. Still
		// split off an effort suffix so a newly released model works before it
		// is added to the table.
		effort, thinkingMode = "medium", "auto"
		if i := strings.LastIndex(rest, "-"); i > 0 {
			switch tail := rest[i+1:]; tail {
			case "low", "medium", "high", "xhigh", "max":
				rest, effort = rest[:i], tail
			case "extra":
				rest, effort = rest[:i], "xhigh"
			}
		}
		if thinking {
			paprikaMode = "extended"
		}
		return rest, effort, thinkingMode, paprikaMode
	}
	baseModel = base
	effort = eff
	if effort == "" {
		effort = spec.DefaultEffort
	}
	if effort == "" {
		effort = "medium"
	}
	thinkingMode = spec.Mode
	// "-think" forces extended thinking on regardless of the spec's default mode.
	if thinking {
		paprikaMode = "extended"
	}
	return baseModel, effort, thinkingMode, paprikaMode
}

func resolveRequestThinking(model string, gc *gin.Context) (string, string, string, string) {
	base, effort, mode, paprika := ResolveThinking(model)
	if requested := gc.GetString("ReasoningEffort"); requested != "" {
		effort = requested
	}
	return base, effort, mode, paprika
}

func NewClient(sessionKey string, proxy string, model string) *Client {
	return NewClientWithCookie(sessionKey, proxy, model, "", "")
}

var sessionTransports = struct {
	sync.Mutex
	pool map[[32]byte]*req.Transport
}{pool: make(map[[32]byte]*req.Transport)}

// Only share connections. Each request keeps its own cookie jar and headers.
func sessionTransport(sessionKey, proxy string) *req.Transport {
	key := sha256.Sum256([]byte(sessionKey + "\x00" + proxy))
	sessionTransports.Lock()
	defer sessionTransports.Unlock()
	pool := sessionTransports.pool
	if transport := pool[key]; transport != nil {
		return transport
	}
	if len(pool) >= 128 {
		for old, transport := range pool {
			delete(pool, old)
			transport.CloseIdleConnections()
			break
		}
	}
	base := req.C().ImpersonateChrome().SetTLSFingerprint(tls.HelloChrome_133)
	base.GetTLSClientConfig() // initialize before concurrent handshakes
	base.Transport.SetResponseHeaderTimeout(120 * time.Second)
	if proxy != "" {
		base.SetProxyURL(proxy)
	}
	pool[key] = base.Transport
	return base.Transport
}

// NewClientWithCookie is NewClient plus an optional raw browser Cookie header
// (cf, routingHint, …) and the matching anthropic device id for that browser.
// Empty cookie means only sessionKey(s) are sent; empty deviceID falls back to
// the per-session stable id so the upstream still sees a consistent device.
func NewClientWithCookie(sessionKey string, proxy string, model string, cookie string, deviceID string) *Client {
	client := req.C().ImpersonateChrome().SetTimeout(time.Minute * 30)
	// req.Client.Transport also stores mutable headers and cookies. Only
	// replace the underlying net/http round tripper, never that field.
	client.GetClient().Transport = sessionTransport(sessionKey, proxy)
	// Set common headers - anthropic-device-id and the datadog trace headers
	// mirror what a real browser session sends; without them claude.ai treats
	// requests as bot traffic with much stricter rate limits.
	// ImpersonateChrome() injects sec-fetch-mode: navigate + UA/sec-ch-ua of
	// Chrome on macOS; that fingerprint is for a full-page navigation, NOT a
	// same-origin fetch to the JSON API. The web UI sends these API calls as
	// same-origin POSTs, so we must override those fields to match - otherwise
	// Cloudflare flags the request as bot traffic.
	headers := map[string]string{
		"accept":                    "text/event-stream, text/event-stream",
		"accept-language":           "en-US,en;q=0.9",
		"anthropic-client-platform": "web_claude_ai",
		"content-type":              "application/json",
		"origin":                    "https://claude.ai",
		"priority":                  "u=1, i",
		"sec-ch-ua-platform":        `"Windows"`,
		"sec-fetch-site":            "same-origin",
		"sec-fetch-mode":            "cors",
		"sec-fetch-dest":            "empty",
		"sec-fetch-user":            "?0",
		"user-agent":                "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
	}
	for key, value := range headers {
		client.SetCommonHeader(key, value)
	}
	if deviceID != "" {
		client.SetCommonHeader("anthropic-device-id", deviceID)
	} else {
		client.SetCommonHeader("anthropic-device-id", stableDeviceID(sessionKey))
	}
	traceID := randomTraceID()
	client.SetCommonHeader("traceparent", fmt.Sprintf("00-%s-%s-01", traceID, traceID[len(traceID)-16:]))
	client.SetCommonHeader("x-datadog-trace-id", hexToDecString(traceID[16:32]))
	client.SetCommonHeader("x-datadog-parent-id", hexToDecString(traceID[len(traceID)-16:]))
	client.SetCommonHeader("x-datadog-sampling-priority", "1")
	client.SetCommonHeader("x-datadog-origin", "rum")
	// Set cookies - sessionKeyV3 mirrors what the web app sends alongside
	// sessionKey; both carry the same value. When an extra cookie header is
	// configured (cf_bm, routingHint, …), it is merged with the session keys so
	// the upstream sees the same browser state as the real web app.
	if cookie == "" {
		client.SetCommonCookies(
			&http.Cookie{Name: "sessionKey", Value: sessionKey},
			&http.Cookie{Name: "sessionKeyV3", Value: sessionKey},
		)
	} else {
		// The cookie file already carries sessionKey/sessionKeyV3 values; only
		// append them if the file lacks them (key mismatch from env sessions).
		cookie = strings.TrimSpace(cookie)
		if !strings.Contains(cookie, "sessionKey=") {
			cookie += "; sessionKey=" + sessionKey
		}
		if !strings.Contains(cookie, "sessionKeyV3=") {
			cookie += "; sessionKeyV3=" + sessionKey
		}
		client.SetCommonHeader("Cookie", cookie)
	}
	// Create default client with session key
	c := &Client{
		TemporaryChat: config.ConfigInstance.TemporaryChatEnabled(),
		SessionKey:    sessionKey,
		client:        client,
		model:         model,
		defaultAttrs: map[string]interface{}{
			"personalized_styles": []map[string]interface{}{
				{
					"type":       "default",
					"key":        "Default",
					"name":       "Normal",
					"nameKey":    "normal_style_name",
					"prompt":     "Normal",
					"summary":    "Default responses from Claude",
					"summaryKey": "normal_style_summary",
					"isDefault":  true,
				},
			},
			"tools": []map[string]interface{}{
				{
					"type": "web_search_v0",
					"name": "web_search",
				},
				{"type": "artifacts_v0", "name": "artifacts"},
				{"type": "repl_v0", "name": "repl"},
			},
			"parent_message_uuid": "00000000-0000-4000-8000-000000000000",
			"attachments":         []interface{}{},
			"files":               []interface{}{},
			"sync_sources":        []interface{}{},
			"rendering_mode":      "messages",
			"timezone":            "America/Los_Angeles",
		},
	}
	return c
}

// SetTools resolves the requested or default tools and applies the built-in
// tool settings before AttachMCPTools adds the account's MCP tools.
func (c *Client) SetTools(clientTools []map[string]interface{}, clientToolsEnabled bool, builtinTools map[string]bool) {
	c.toolsDisabled = !clientToolsEnabled
	if c.toolsDisabled {
		clientTools = nil
	}
	defaults, _ := c.defaultAttrs["tools"].([]map[string]interface{})
	tools := resolveUpstreamTools(clientTools, defaults)
	allowed := make([]map[string]interface{}, 0, len(tools))
	for _, tool := range tools {
		kind, _ := tool["type"].(string)
		if enabled, builtin := builtinTools[strings.TrimSuffix(kind, "_v0")]; !builtin || enabled {
			allowed = append(allowed, tool)
		}
	}
	c.defaultAttrs["tools"] = allowed
}

// SetOrgID sets the organization ID for the client
func (c *Client) SetOrgID(orgID string) {
	c.orgID = orgID
}
func (c *Client) GetOrgID() (string, error) {
	url := "https://claude.ai/api/organizations"
	resp, err := c.client.R().
		SetHeader("referer", "https://claude.ai/new").
		Get(url)
	if err != nil {
		return "", fmt.Errorf("request failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	type OrgResponse []struct {
		ID            int    `json:"id"`
		UUID          string `json:"uuid"`
		Name          string `json:"name"`
		RateLimitTier string `json:"rate_limit_tier"`
	}

	var orgs OrgResponse
	if err := json.Unmarshal(resp.Bytes(), &orgs); err != nil {
		return "", fmt.Errorf("failed to parse response: %w", err)
	}
	if len(orgs) == 0 {
		return "", errors.New("no organizations found")
	}
	if len(orgs) == 1 {
		return orgs[0].UUID, nil
	}
	for _, org := range orgs {
		if org.RateLimitTier == "default_claude_ai" || org.RateLimitTier == "default_claude_max_20x" || org.RateLimitTier == "default_raven_enterprise" {
			return org.UUID, nil
		}
	}
	return "", errors.New("no default organization found")

}

// AccountInfo is the subset of /api/account we use to label an account in the
// UI (email) and classify it (rate_limit_tier on the org).
type AccountInfo struct {
	EmailAddress string `json:"email_address"`
}

// GetAccountEmail calls /api/account and returns the account's email address.
// Used as the human-readable display name when a cookie account has no label.
func (c *Client) GetAccountEmail() (string, error) {
	return c.getAccountEmail(context.Background())
}

func (c *Client) getAccountEmail(ctx context.Context) (string, error) {
	resp, err := c.client.R().
		SetContext(ctx).
		SetHeader("referer", "https://claude.ai/").
		SetHeader("accept", "application/json").
		Get("https://claude.ai/api/account")
	if err != nil {
		return "", fmt.Errorf("request failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	var acct AccountInfo
	if err := json.Unmarshal(resp.Bytes(), &acct); err != nil {
		return "", fmt.Errorf("failed to parse response: %w", err)
	}
	if strings.TrimSpace(acct.EmailAddress) == "" {
		return "", errors.New("no email_address in account response")
	}
	return acct.EmailAddress, nil
}

// CreateConversation creates a new conversation and returns its UUID
func (c *Client) CreateConversation() (string, error) {
	if c.orgID == "" {
		return "", errors.New("organization ID not set")
	}
	url := fmt.Sprintf("https://claude.ai/api/organizations/%s/chat_conversations", c.orgID)
	// Resolve thinking effort/mode for this model; strip the "-think" suffix
	// and set paprika_mode to "extended" only when the resolved mode wants it.
	baseModel, _, _, paprikaMode := ResolveThinking(c.model)
	c.model = baseModel
	paprikaVal := interface{}(nil)
	if paprikaMode != "" {
		paprikaVal = paprikaMode
	}
	if err := c.UpdateUserSetting("paprika_mode", paprikaVal); err != nil {
		logger.Error("Failed to update paprika_mode: %v", err)
	}
	requestBody := map[string]interface{}{
		"model":                            c.model,
		"uuid":                             uuid.New().String(),
		"is_temporary":                     c.TemporaryChat,
		"name":                             "",
		"include_conversation_preferences": true,
	}

	resp, err := c.client.R().
		SetHeader("referer", "https://claude.ai/new").
		SetBody(requestBody).
		Post(url)
	if err != nil {
		return "", fmt.Errorf("request failed: %w", err)
	}
	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	var result map[string]interface{}
	// logger.Info(fmt.Sprintf("create conversation response: %s", resp.String()))
	if err := json.Unmarshal(resp.Bytes(), &result); err != nil {
		return "", fmt.Errorf("failed to parse response: %w", err)
	}
	uuid, ok := result["uuid"].(string)
	if !ok {
		return "", errors.New("conversation UUID not found in response")
	}
	return uuid, nil
}

// SendMessageWithCreate mirrors the browser flow exactly: a single POST to
// /completion with create_conversation_params embedded, so claude.ai creates
// the conversation inline. Halves the number of upstream requests per message
// compared to the create-then-send two-step flow.
func (c *Client) SendMessageWithCreate(message string, stream bool, gc *gin.Context) (string, int, error) {
	if c.orgID == "" {
		return "", 500, errors.New("organization ID not set")
	}

	model, effort, thinkingMode, paprikaMode := resolveRequestThinking(c.model, gc)
	paprika := interface{}(nil)
	if paprikaMode != "" {
		paprika = paprikaMode
	}

	requestBody := c.defaultAttrs
	requestBody["prompt"] = message
	requestBody["model"] = model
	requestBody["locale"] = "en-US"
	requestBody["thinking_mode"] = thinkingMode
	requestBody["effort"] = effort
	requestBody["turn_message_uuids"] = map[string]string{
		"human_message_uuid":     uuid.New().String(),
		"assistant_message_uuid": uuid.New().String(),
	}
	requestBody["create_conversation_params"] = map[string]interface{}{
		"name":                             "",
		"model":                            model,
		"include_conversation_preferences": true,
		"paprika_mode":                     paprika,
		"is_temporary":                     c.TemporaryChat,
	}

	conversationID := newConversationID()
	c.convID = conversationID
	url := fmt.Sprintf("https://claude.ai/api/organizations/%s/chat_conversations/%s/completion",
		c.orgID, conversationID)

	reqBuilder := c.client.R().DisableAutoReadResponse().
		SetHeader("referer", "https://claude.ai/new").
		SetHeader("accept", "text/event-stream, text/event-stream").
		SetHeader("anthropic-client-platform", "web_claude_ai").
		SetHeader("cache-control", "no-cache").
		SetBody(requestBody)
	if gc != nil && gc.Request != nil {
		reqBuilder.SetContext(gc.Request.Context())
	}
	resp, err := reqBuilder.Post(url)
	if err != nil {
		if gc != nil && gc.Request.Context().Err() != nil {
			if stopErr := c.StopResponse(conversationID); stopErr != nil {
				logger.Warn("Failed to stop upstream response %s: %v", conversationID, stopErr)
			}
		}
		return "", 500, fmt.Errorf("request failed: %w", err)
	}
	logger.Info("Claude response status code: %d", resp.StatusCode)
	if resp.StatusCode != http.StatusOK {
		bodySnippet := readErrorSnippet(resp)
		if resp.StatusCode == http.StatusTooManyRequests {
			if bodySnippet != "" {
				return "", http.StatusTooManyRequests, fmt.Errorf("rate limit exceeded: %s", bodySnippet)
			}
			return "", http.StatusTooManyRequests, fmt.Errorf("rate limit exceeded")
		}
		if bodySnippet != "" {
			return "", resp.StatusCode, fmt.Errorf("unexpected status code: %d: %s", resp.StatusCode, bodySnippet)
		}
		return "", resp.StatusCode, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	c.model = model // remember trimmed model for cleanup calls
	if err := c.HandleResponse(resp.Body, stream, gc); err != nil {
		return "", 500, err
	}
	return conversationID, 200, nil
}

func newConversationID() string {
	return uuid.New().String()
}

// SendMessage sends a message to a conversation and returns the status and response
func (c *Client) SendMessage(conversationID string, message string, stream bool, gc *gin.Context) (int, error) {
	c.convID = conversationID
	if c.orgID == "" {
		return 500, errors.New("organization ID not set")
	}
	url := fmt.Sprintf("https://claude.ai/api/organizations/%s/chat_conversations/%s/completion",
		c.orgID, conversationID)
	// Create request body with default attributes
	model, effort, thinkingMode, paprikaMode := resolveRequestThinking(c.model, gc)
	paprika := interface{}(nil)
	if paprikaMode != "" {
		paprika = paprikaMode
	}
	requestBody := c.defaultAttrs
	requestBody["prompt"] = message
	requestBody["model"] = model
	requestBody["locale"] = "en-US"
	requestBody["thinking_mode"] = thinkingMode
	requestBody["effort"] = effort
	requestBody["turn_message_uuids"] = map[string]string{
		"human_message_uuid":     uuid.New().String(),
		"assistant_message_uuid": uuid.New().String(),
	}
	requestBody["create_conversation_params"] = map[string]interface{}{
		"name":                             "",
		"model":                            model,
		"include_conversation_preferences": true,
		"paprika_mode":                     paprika,
		"is_temporary":                     c.TemporaryChat,
	}
	// Set up streaming response
	reqBuilder := c.client.R().DisableAutoReadResponse().
		SetHeader("referer", fmt.Sprintf("https://claude.ai/chat/%s", conversationID)).
		SetHeader("accept", "text/event-stream, text/event-stream").
		SetHeader("anthropic-client-platform", "web_claude_ai").
		SetHeader("cache-control", "no-cache").
		SetBody(requestBody)
	if gc != nil && gc.Request != nil {
		reqBuilder.SetContext(gc.Request.Context())
	}
	resp, err := reqBuilder.Post(url)
	if err != nil {
		return 500, fmt.Errorf("request failed: %w", err)
	}
	logger.Info("Claude response status code: %d", resp.StatusCode)
	if resp.StatusCode != http.StatusOK {
		bodySnippet := readErrorSnippet(resp)
		if resp.StatusCode == http.StatusTooManyRequests {
			if bodySnippet != "" {
				return http.StatusTooManyRequests, fmt.Errorf("rate limit exceeded: %s", bodySnippet)
			}
			return http.StatusTooManyRequests, fmt.Errorf("rate limit exceeded")
		}
		if bodySnippet != "" {
			return resp.StatusCode, fmt.Errorf("unexpected status code: %d: %s", resp.StatusCode, bodySnippet)
		}
		return resp.StatusCode, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	if err := c.HandleResponse(resp.Body, stream, gc); err != nil {
		return 500, err
	}
	return 200, nil
}

// toolCallBlockPrefix mirrors the fence model.StreamToolFilter treats as a
// function-call block; text that starts with it must not be padded.
const toolCallBlockPrefix = "```toolcall"

// textBlockSeparator returns the break to put between two separate upstream
// text blocks. claude.ai starts a new text block after every tool call and the
// deltas are concatenated here, so without a break the next block runs straight
// into the previous sentence ("...tạo code.Giờ build..."). It returns "" when
// there is nothing to separate, when a newline is already there, or when the
// response is a function-call block that must be kept byte-exact.
func textBlockSeparator(prev, next string) string {
	if prev == "" || next == "" {
		return ""
	}
	if strings.HasSuffix(prev, "\n") || strings.HasPrefix(next, "\n") {
		return ""
	}
	if strings.HasPrefix(strings.TrimLeft(prev, " \t\r\n"), toolCallBlockPrefix) {
		return ""
	}
	return "\n\n"
}

// HandleResponse converts Claude's SSE format to OpenAI format and writes to the response writer
// Returns nil if the request completed successfully (or the error came after content
// was already streamed), or an error if it failed early enough to allow a clean retry.
func (c *Client) HandleResponse(body io.ReadCloser, stream bool, gc *gin.Context) error {
	defer body.Close()
	// If the API client went away (user pressed Stop / aborted), closing our
	// side of the connection does not stop claude.ai from generating, so the
	// reply keeps streaming in the web UI. Ask upstream to stop explicitly.
	defer func() {
		if gc.Request.Context().Err() == nil || c.convID == "" {
			return
		}
		if err := c.StopResponse(c.convID); err != nil {
			logger.Warn("Failed to stop upstream response %s: %v", c.convID, err)
			return
		}
		logger.Info("Stopped upstream response %s after client disconnect", c.convID)
	}()
	// Set headers for streaming. The status is intentionally NOT committed
	// here: writing 200 before reading the first event would lock the response
	// in even if claude.ai answers with an error event before any content
	// (e.g. a rate limit). net/http commits status 200 automatically on the
	// first real Write below, so an early error can still propagate up and let
	// the caller retry another session.
	if stream {
		gc.Writer.Header().Set("Content-Type", "text/event-stream")
		gc.Writer.Header().Set("Cache-Control", "no-cache")
		gc.Writer.Header().Set("Connection", "keep-alive")
	}
	scanner := bufio.NewScanner(body)
	// SSE lines can be very large (artifacts / long code blocks); the default
	// 64KB buffer aborts mid-stream with "token too long"
	scanner.Buffer(make([]byte, 32*1024), 10*1024*1024)
	clientDone := gc.Request.Context().Done()

	var timedOut, approvalAbort atomic.Bool
	approvalTool := ""
	const idleTimeout = 90 * time.Second
	timer := time.AfterFunc(idleTimeout, func() {
		timedOut.Store(true)
		body.Close()
	})
	defer timer.Stop()

	// Unblock scanner.Scan() immediately if client disconnects
	doneCh := make(chan struct{})
	defer close(doneCh)
	go func() {
		select {
		case <-clientDone:
			body.Close()
		case <-doneCh:
		}
	}()

	// Keep track of the full response for the final message
	var res_all_text strings.Builder
	var res_reasoning_text strings.Builder
	partial_json_shown := false
	languageStr := "md"
	// Holds back a leading ```toolcall block so it streams as tool_calls, not
	// raw JSON content.
	toolFilter := &model.StreamToolFilter{Disabled: c.toolsDisabled}
	// pendingJSON accumulates a tool_use input_json_delta object until it parses
	// as a complete JSON object, so we can extract the code field intact.
	var pendingJSON bytes.Buffer
	skipToolCode := false
	toolLogEmitted := false
	// newTextBlock is set when a new upstream text block starts, so its first
	// delta can be separated from whatever was written before the block.
	newTextBlock := false
	// Diagnostic: count the upstream event types, so a 200 with no usable
	// content (dashboard shows Out ↓ = 0) can be traced to an unhandled delta
	// type without re-enabling the full SSE dump.
	seenTypes := map[[2]string]int{}
	// claude.ai never reports token counts, so estimate the output side from the
	// assembled text. Deferred so it also fires on the early client-disconnect
	// return, which would otherwise leave the dashboard showing Out ↓ = 0 even
	// though content was streamed.
	defer func() {
		gc.Set("CompletionTokens", utils.EstimateCompletionTokens(res_all_text.String(), res_reasoning_text.String()))
	}()
	var event ResponseEvent
scan:
	for scanner.Scan() {
		select {
		case <-clientDone:
			// 客户端已断开连接，清理资源并退出
			logger.Warn("Client closed connection mid-stream (%d bytes text, %d bytes reasoning), event types: %v", res_all_text.Len(), res_reasoning_text.Len(), seenTypes)
			return nil
		default:
			// 继续处理响应
		}
		line := scanner.Bytes()
		// logger.Info(fmt.Sprintf("Claude SSE line: %s", line))
		if !bytes.HasPrefix(line, []byte("data: ")) {
			continue
		}
		data := line[6:]
		event = ResponseEvent{}
		if err := fastjson.Unmarshal(data, &event); err == nil {
			seenTypes[[2]string{event.Type, event.Delta.Type}]++

			if event.Type != "ping" {
				timer.Reset(idleTimeout)
			}

			if event.Type == "error" && event.Error.Message != "" {
				if res_all_text.Len() != 0 {
					// Content was already streamed to the client; append the
					// error message rather than failing the whole request
					model.ReturnOpenAIResponse("\n\n"+event.Error.Message, stream, gc)
					return nil
				}
				// Nothing streamed yet - propagate so the caller can retry
				return errors.New(event.Error.Message)
			}
			if event.Type == "content_block_start" {
				// Detect if an MCP tool call requires manual approval on claude.ai UI
				// which causes upstream to pause and hang indefinitely.
				if event.ContentBlock.Type == "tool_use" && len(event.ContentBlock.ApprovalOptions) > 0 {
					approvalTool = event.ContentBlock.Name
					logger.Warn("MCP tool %q requires manual approval on claude.ai, aborting to prevent hang", approvalTool)
					approvalAbort.Store(true)
					body.Close()
					break scan
				}
				pendingJSON.Reset()
				toolLogEmitted = false
				skipToolCode = event.ContentBlock.Type == "tool_use" && isSilentCodeTool(event.ContentBlock.Name)
				if event.ContentBlock.Type == "text" {
					newTextBlock = true
				}
				continue
			}
			if event.Type == "content_block_stop" {
				toolLogEmitted = false
				// Flush any tool_use input still pending at block end. By now
				// the object should parse; if it does and carries a code field,
				// stream that. Otherwise drop the metadata.
				if pendingJSON.Len() > 0 && !skipToolCode {
					var input toolUseInput
					if err := json.Unmarshal(pendingJSON.Bytes(), &input); err == nil {
						code := input.FileText
						if code == "" {
							code = input.WidgetCode
						}
						if code == "" {
							code = input.Content
						}
						if code != "" {
							out := code
							if !partial_json_shown {
								languageStr = detectToolLanguage(input)
								out = "\n```" + languageStr + "\n" + out
								partial_json_shown = true
							}
							res_all_text.WriteString(out)
							if stream {
								model.ReturnOpenAIResponse(out, stream, gc)
							}
						}
					}
				}
				pendingJSON.Reset()
				languageStr = "md"
				skipToolCode = false
				if partial_json_shown {
					closeCode := "\n```\n"
					partial_json_shown = false
					res_all_text.WriteString(closeCode)
					if stream {
						model.ReturnOpenAIResponse(closeCode, stream, gc)
					}
				}
				continue
			}
			if event.Delta.Type == "text_delta" && event.Delta.Text != "" {
				res_text := event.Delta.Text
				if newTextBlock {
					newTextBlock = false
					if sep := textBlockSeparator(res_all_text.String(), res_text); sep != "" {
						res_all_text.WriteString(sep)
						if stream {
							toolFilter.Feed(sep, stream, gc)
						}
					}
				}
				res_all_text.WriteString(res_text)
				if !stream {
					continue
				}
				toolFilter.Feed(res_text, stream, gc)
				continue
			}
			if event.Delta.Type == "thinking_delta" {
				reasoning := event.Delta.THINKING
				res_reasoning_text.WriteString(reasoning)
				if !stream {
					continue
				}
				model.ReturnOpenAIReasoningResponse(reasoning, stream, gc)
				continue
			}
			if event.Delta.Type == "thinking_summary_delta" {
				// Progress note sent while the model is still thinking (e.g.
				// "Drafting a history essay."). Forward it as reasoning_content
				// so long thinking turns stream a heartbeat instead of going
				// silent until the first text_delta (clients otherwise time out).
				summary := event.Delta.Summary.Summary
				if summary == "" {
					continue
				}
				res_reasoning_text.WriteString(summary)
				if !stream {
					continue
				}
				model.ReturnOpenAIReasoningResponse(summary, stream, gc)
				continue
			}
			if event.Delta.Type == "input_json_delta" {
				// input_json_delta carries a JSON-escaped fragment of a tool_use
				// input object, e.g. {"command":"...","file_text":"<code>"}.
				// We only want the code-bearing field (file_text / widget_code /
				// content) streamed to the client, not the command/path/description
				// metadata. Fragments can split escapes and multibyte chars, so we
				// accumulate until the object parses and then stream the code field
				// value (decoded, UTF-8 and quotes intact).
				pendingJSON.WriteString(event.Delta.PartialJSON)
				// A tool input object cannot finish before its closing brace.
				if !strings.HasSuffix(strings.TrimRight(event.Delta.PartialJSON, " \t\r\n"), "}") {
					continue
				}
				var input toolUseInput
				if err := json.Unmarshal(pendingJSON.Bytes(), &input); err != nil {
					// Object not complete yet (cut mid-escape/multibyte) — wait.
					continue
				}

				// If tool metadata (description/command/query) is available, stream it into reasoning_content
				if !toolLogEmitted {
					if logMsg := formatToolThinkingLog(input); logMsg != "" {
						tText := logMsg + "\n"
						res_reasoning_text.WriteString(tText)
						if stream {
							model.ReturnOpenAIReasoningResponse(tText, stream, gc)
						}
						toolLogEmitted = true
					}
				}
				if skipToolCode {
					pendingJSON.Reset()
					continue
				}
				// Pick the code field present in this tool input.
				code := input.FileText
				if code == "" {
					code = input.WidgetCode
				}
				if code == "" {
					code = input.Content
				}
				if code == "" {
					// No code field — this is a non-code tool (read_me, web_search
					// params, …): drop the metadata entirely.
					pendingJSON.Reset()
					continue
				}
				out := code
				// Open a fenced code block before the first artifact output.
				if !partial_json_shown {
					languageStr = detectToolLanguage(input)
					out = "\n```" + languageStr + "\n" + out
					partial_json_shown = true
				}
				res_all_text.WriteString(out)
				pendingJSON.Reset()
				if stream {
					model.ReturnOpenAIResponse(out, stream, gc)
				}
				continue
			}
		}
	}
	aborted := approvalAbort.Load() || timedOut.Load()
	if err := scanner.Err(); err != nil && !aborted {
		return fmt.Errorf("error reading response: %w", err)
	}

	filterFinished := false
	if aborted {
		if timedOut.Load() {
			logger.Warn("Upstream SSE stream timed out (no data for 90s)")
		}
		if res_all_text.Len() == 0 && res_reasoning_text.Len() == 0 {
			if approvalAbort.Load() {
				if approvalTool != "" {
					return fmt.Errorf("%w (tool %q)", ErrMCPApproval, approvalTool)
				}
				return ErrMCPApproval
			}
			return errors.New("upstream response timed out")
		}
		// Content was already partially streamed: flush held-back text before
		// appending the error note so the note always comes last, then finish.
		note := "\n\n[Response ended: upstream stream timed out]"
		if approvalAbort.Load() {
			if approvalTool != "" {
				note = fmt.Sprintf("\n\n[claude2api error] MCP tool %q requires approval on claude.ai. Enable \"Always allow\" for this tool and retry.", approvalTool)
			} else {
				note = "\n\n[claude2api error] An MCP tool requires approval on claude.ai. Enable \"Always allow\" for it and retry."
			}
		}
		res_all_text.WriteString(note)
		if stream {
			toolFilter.Finish(gc)
			filterFinished = true
			model.ReturnOpenAIResponse(note, stream, gc)
		}
	}
	// Nothing parsed out of the stream: log the event types seen so an empty
	// response (Out ↓ = 0) can be diagnosed without re-enabling the SSE dump.
	if res_all_text.Len() == 0 && res_reasoning_text.Len() == 0 {
		logger.Warn("Upstream sent no usable content (stream=%t), event types: %v", stream, seenTypes)
	}
	if !stream {
		model.ResponseWithTools(res_all_text.String(), res_reasoning_text.String(), stream, !c.toolsDisabled, gc)
	} else {
		// Flush any held-back text/toolcall block, then the end marker.
		if !filterFinished {
			toolFilter.Finish(gc)
		}
		gc.Writer.Write([]byte("data: [DONE]\n\n"))
		gc.Writer.Flush()
	}

	return nil
}

// StopResponse asks claude.ai to stop generating the reply of a conversation,
// like the Stop button in the web UI. Closing the /completion connection is
// not enough: claude.ai keeps generating server-side and the web UI keeps
// showing the stream. It uses its own context because the request context is
// already cancelled when the API client has disconnected.
func (c *Client) StopResponse(conversationID string) error {
	if c.orgID == "" || conversationID == "" {
		return errors.New("organization or conversation ID not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	url := fmt.Sprintf("https://claude.ai/api/organizations/%s/chat_conversations/%s/stop_response",
		c.orgID, conversationID)
	resp, err := c.client.R().
		SetContext(ctx).
		SetHeader("referer", fmt.Sprintf("https://claude.ai/chat/%s", conversationID)).
		SetHeader("accept", "application/json").
		SetBody(map[string]interface{}{}).
		Post(url)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusAccepted, http.StatusNoContent:
		return nil
	}
	body := resp.String()
	if len(body) > 300 {
		body = body[:300] + "..."
	}
	return fmt.Errorf("unexpected status code: %d, response: %s", resp.StatusCode, body)
}

// DeleteConversation deletes a conversation by ID
func (c *Client) DeleteConversation(conversationID string) error {
	if c.orgID == "" {
		return errors.New("organization ID not set")
	}
	url := fmt.Sprintf("https://claude.ai/api/organizations/%s/chat_conversations/%s",
		c.orgID, conversationID)
	requestBody := map[string]string{
		"uuid": conversationID,
	}
	resp, err := c.client.R().
		SetHeader("referer", fmt.Sprintf("https://claude.ai/chat/%s", conversationID)).
		SetBody(requestBody).
		Delete(url)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	return nil
}

// UploadFile uploads files to Claude and adds them to the client's default attributes
// fileData should be in the format: data:image/jpeg;base64,/9j/4AA...
func (c *Client) UploadFile(fileData []string) error {
	if c.orgID == "" {
		return errors.New("organization ID not set")
	}
	if len(fileData) == 0 {
		return errors.New("empty file data")
	}

	// Initialize files array in default attributes if it doesn't exist
	if _, ok := c.defaultAttrs["files"]; !ok {
		c.defaultAttrs["files"] = []interface{}{}
	}

	// Process each file
	for _, fd := range fileData {
		if fd == "" {
			continue // Skip empty entries
		}

		// Parse the base64 data
		parts := strings.SplitN(fd, ",", 2)
		if len(parts) != 2 {
			return errors.New("invalid file data format")
		}

		// Get the content type from the data URI
		metaParts := strings.SplitN(parts[0], ":", 2)
		if len(metaParts) != 2 {
			return errors.New("invalid content type in file data")
		}

		metaInfo := strings.SplitN(metaParts[1], ";", 2)
		if len(metaInfo) != 2 || metaInfo[1] != "base64" {
			return errors.New("invalid encoding in file data")
		}

		contentType := metaInfo[0]

		// Decode the base64 data
		fileBytes, err := base64.StdEncoding.DecodeString(parts[1])
		if err != nil {
			return fmt.Errorf("failed to decode base64 data: %w", err)
		}

		// Determine filename based on content type
		var filename string
		switch contentType {
		case "image/jpeg":
			filename = "image.jpg"
		case "image/png":
			filename = "image.png"
		case "application/pdf":
			filename = "document.pdf"
		default:
			filename = "file"
		}

		// Create the upload URL
		url := fmt.Sprintf("https://claude.ai/api/%s/upload", c.orgID)

		// Create a multipart form request
		resp, err := c.client.R().
			SetHeader("referer", "https://claude.ai/new").
			SetHeader("anthropic-client-platform", "web_claude_ai").
			SetFileBytes("file", filename, fileBytes).
			SetContentType("multipart/form-data").
			Post(url)

		if err != nil {
			return fmt.Errorf("request failed: %w", err)
		}

		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("unexpected status code: %d, response: %s", resp.StatusCode, resp.String())
		}

		// Parse the response
		var result struct {
			FileUUID string `json:"file_uuid"`
		}

		if err := json.Unmarshal(resp.Bytes(), &result); err != nil {
			return fmt.Errorf("failed to parse response: %w", err)
		}

		if result.FileUUID == "" {
			return errors.New("file UUID not found in response")
		}

		// Add file to default attributes
		c.defaultAttrs["files"] = append(c.defaultAttrs["files"].([]interface{}), result.FileUUID)
	}

	return nil
}

func (c *Client) SetBigContext(context string) {
	c.defaultAttrs["attachments"] = []map[string]interface{}{
		{
			"file_name":         "context.txt",
			"file_type":         "text/plain",
			"file_size":         len(context),
			"extracted_content": context,
		},
	}

}

var allowedUserSettings = map[string]bool{
	"input_menu_pinned_items":          true,
	"has_seen_mm_examples":             true,
	"has_seen_starter_prompts":         true,
	"has_started_claudeai_onboarding":  true,
	"has_finished_claudeai_onboarding": true,
	"dismissed_claudeai_banners":       true,
	"dismissed_artifacts_announcement": true,
	"preview_feature_uses_artifacts":   true,
	"preview_feature_uses_latex":       true,
	"preview_feature_uses_citations":   true,
	"preview_feature_uses_harmony":     true,
	"enabled_artifacts_attachments":    true,
	"enabled_turmeric":                 true,
	"enable_chat_suggestions":          true,
	"dismissed_artifact_feedback_form": true,
	"enabled_mm_pdfs":                  true,
	"enabled_gdrive":                   true,
	"enabled_bananagrams":              true,
	"enabled_gdrive_indexing":          true,
	"enabled_web_search":               true,
	"enabled_compass":                  true,
	"enabled_sourdough":                true,
	"enabled_foccacia":                 true,
	"dismissed_claude_code_spotlight":  true,
	"enabled_geolocation":              true,
	"enabled_saffron":                  true,
	"grove_enabled":                    true,
	"enabled_mcp_tools":                true,
	"paprika_mode":                     true,
	"enabled_monkeys_in_a_barrel":      true,
}

// UpdateUserSetting updates one account setting. claude.ai's web UI uses
// PATCH /api/account/settings with the settings object as the direct body;
// PUT /api/account silently drops always-approved MCP keys. The PATCH merges
// the map, so a nil value is required to remove an existing key.
func (c *Client) UpdateUserSetting(key string, value interface{}) error {
	return c.updateUserSettings(map[string]interface{}{key: value})
}

// UpdatePrivacySettings applies the two claude.ai privacy preferences in one
// PATCH: coarse location metadata and use of chats/coding sessions for model
// improvement.
func (c *Client) UpdatePrivacySettings(enabledGeolocation, groveEnabled bool) error {
	return c.updateUserSettings(map[string]interface{}{
		"enabled_geolocation": enabledGeolocation,
		"grove_enabled":       groveEnabled,
	})
}

// UpdateMemorySettings turns claude.ai's "Generate memory from chats" setting
// on or off. The upstream key is the internal codename enabled_saffron.
func (c *Client) UpdateMemorySettings(enabled bool) error {
	return c.updateUserSettings(map[string]interface{}{
		"enabled_saffron": enabled,
	})
}

// accountSettings is the subset of /api/account.settings needed to verify a
// sync. Pointers preserve null: claude.ai treats a null enabled_geolocation as
// enabled, a null grove_enabled means the account has not accepted the current
// privacy terms yet, and a null enabled_saffron means the upstream default
// (enabled on Free/Pro/Max) still applies.
type accountSettings struct {
	EnabledGeolocation *bool `json:"enabled_geolocation"`
	GroveEnabled       *bool `json:"grove_enabled"`
	EnabledSaffron     *bool `json:"enabled_saffron"`
}

// fetchAccountSettings reads /api/account once so sync handlers can verify
// that a PATCH actually applied.
func (c *Client) fetchAccountSettings() (*accountSettings, error) {
	resp, err := c.client.R().
		SetHeader("referer", "https://claude.ai/").
		SetHeader("accept", "application/json").
		Get("https://claude.ai/api/account")
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	var acct struct {
		Settings accountSettings `json:"settings"`
	}
	if err := json.Unmarshal(resp.Bytes(), &acct); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}
	return &acct.Settings, nil
}

// GetAccountPrivacySettings reads back the privacy settings so the sync
// handler can report warnings when a 202 response did not actually apply.
func (c *Client) GetAccountPrivacySettings() (*bool, *bool, error) {
	settings, err := c.fetchAccountSettings()
	if err != nil {
		return nil, nil, err
	}
	return settings.EnabledGeolocation, settings.GroveEnabled, nil
}

// GetAccountMemorySetting reads back the memory toggle for sync verification.
func (c *Client) GetAccountMemorySetting() (*bool, error) {
	settings, err := c.fetchAccountSettings()
	if err != nil {
		return nil, err
	}
	return settings.EnabledSaffron, nil
}

func (c *Client) updateUserSettings(settings map[string]interface{}) error {
	for key := range settings {
		if !allowedUserSettings[key] {
			return fmt.Errorf("unknown setting key: %s", key)
		}
	}
	if len(settings) == 1 {
		for key, value := range settings {
			if m, ok := value.(map[string]interface{}); ok {
				logger.Info("Updating setting %s (%d entries)", key, len(m))
			} else {
				logger.Info("Updating setting %s to %v", key, value)
			}
		}
	} else {
		logger.Info("Updating %d account settings", len(settings))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	resp, err := c.client.R().
		SetContext(ctx).
		SetHeader("accept", "application/json").
		SetHeader("content-type", "application/json").
		SetHeader("referer", "https://claude.ai/new").
		SetHeader("origin", "https://claude.ai").
		SetHeader("anthropic-client-platform", "web_claude_ai").
		SetHeader("cache-control", "no-cache").
		SetHeader("pragma", "no-cache").
		SetHeader("priority", "u=1, i").
		SetBody(settings).
		Patch("https://claude.ai/api/account/settings")

	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}

	switch resp.StatusCode {
	case http.StatusOK, http.StatusAccepted, http.StatusNoContent:
		return nil
	}

	body := resp.String()
	if len(body) > 300 {
		body = body[:300] + "..."
	}
	return fmt.Errorf("unexpected status code: %d, response: %s", resp.StatusCode, body)
}

// readErrorSnippet reads up to 8KB of a failed upstream response for limit
// detection and closes the body. The Retry-After header (seconds or HTTP
// date, when claude.ai sends one on 429) is prepended as "retry-after: ..."
// so ParseLimitReset can turn it into the exact lock duration instead of the
// DefaultLimitTTL fallback. Returns "" when there is nothing useful.
func readErrorSnippet(resp *req.Response) string {
	retryAfter := ""
	if resp != nil {
		// Response embeds *http.Response, so Header is available even with
		// DisableAutoReadResponse; GetHeader is the req wrapper equivalent.
		if h := resp.GetHeader("Retry-After"); h != "" {
			retryAfter = strings.TrimSpace(h)
		} else if resp.Response != nil && resp.Response.Header != nil {
			if h := resp.Response.Header.Get("Retry-After"); h != "" {
				retryAfter = strings.TrimSpace(h)
			}
		}
	}
	if resp == nil || resp.Body == nil {
		if retryAfter != "" {
			return "retry-after: " + retryAfter
		}
		return ""
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if err != nil && len(b) == 0 {
		if retryAfter != "" {
			return "retry-after: " + retryAfter
		}
		return ""
	}
	s := strings.TrimSpace(string(b))
	// Single-line it so it fits in logs/errors; keep the "resets ..." tail
	// because ParseLimitReset needs it.
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 2000 {
		s = s[:2000] + "…"
	}
	if retryAfter != "" {
		if s != "" {
			return "retry-after: " + retryAfter + " " + s
		}
		return "retry-after: " + retryAfter
	}
	return s
}

// IsUsageLimitMessage reports whether an upstream error text means the account
// hit its Claude message quota, e.g. "You've hit your limit for Claude
// messages", "You've hit your session limit · resets 3:45pm",
// "Claude usage limit reached. Your limit will reset at 3pm
// (America/Santiago)", "5-hour limit reached - resets ...". Matching is
// intentionally broad (and case-insensitive) because claude.ai varies the
// wording by plan/tier.
func IsUsageLimitMessage(s string) bool {
	lower := strings.ToLower(s)
	patterns := []string{
		"you've hit", "you have hit", "you have reached",
		"hit your limit", "hit your session limit", "hit your weekly",
		"hit your opus", "hit your sonnet", "hit your sonnet limit",
		"message limit", "usage limit", "5-hour limit", "5 hour limit",
		"session limit", "weekly limit", "opus limit", "sonnet limit",
		"quota exceeded", "rate limit exceeded",
		"limit reached", "limit resets", "limit will reset", "will reset at", "reset at",
		"resets at", "regain access", "spend limit", "enforced_spend_limit",
	}
	for _, p := range patterns {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

var (
	limitInRe    = regexp.MustCompile(`(?i)resets?\s+(?:in\s+)?(\d+)\s*(second|minute|hour|day|week)s?`)
	limitAtRe    = regexp.MustCompile(`(?i)(?:will\s+)?resets?\s+(?:at\s+)?(\d{1,2})(?::(\d{2}))?\s*(am|pm)\s*(?:\(([^)]+)\))?`)
	limitAt24Re  = regexp.MustCompile(`(?i)(?:will\s+)?resets?\s+(?:at\s+)?(\d{1,2}):(\d{2})(?::(\d{2}))?\s*(?:\(([^)]+)\)|UTC|GMT)?`)
	limitWeekRe  = regexp.MustCompile(`(?i)resets?\s+(?:at\s+)?(mon|tue|wed|thu|fri|sat|sun)[a-z]*\s+(\d{1,2})(?::(\d{2}))?\s*(am|pm)\s*(?:\(([^)]+)\))?`)
	limitDateRe  = regexp.MustCompile(`(?i)regain access on\s+(\d{4})-(\d{2})-(\d{2})\s+at\s+(\d{1,2}):(\d{2})(?::(\d{2}))?\s*(UTC|GMT)?`)
	limitEpochRe = regexp.MustCompile(`(?i)"?(resets_at|reset_at|resetsAt|resetAt|retry_after|retryAfter)"?\s*[:=]\s*"?(\d{10,13})"?`)
	limitRetryRe = regexp.MustCompile(`(?i)retry-after:\s*(\d+)`)
	weekdayIndex = map[string]time.Weekday{
		"mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
		"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday, "sun": time.Sunday,
	}
	maxLimitLock = 31 * 24 * time.Hour
)

// ParseLimitReset extracts how long the account stays limited from an upstream
// signal, preferring exact machine-readable values first:
//  1. JSON epoch (resets_at/reset_at/retry_after, seconds or ms),
//  2. Retry-After header seconds ("retry-after: 120"),
//  3. "resets in N minutes/hours/days",
//  4. absolute date ("regain access on 2026-09-01 at 00:00 UTC"),
//  5. weekday ("resets Mon 12:00am (UTC)"),
//  6. wall time with timezone ("resets 10pm (America/New_York)",
//     "Your limit will reset at 3pm (America/Santiago)").
//
// The timezone in parentheses is honored via IANA location, so the countdown
// matches claude.ai's reset instant even when the server runs in another zone.
// Returns 0 when nothing parseable is found; callers fall back to a default
// TTL. Result is capped at 31 days (monthly spend cap).
func ParseLimitReset(msg string) time.Duration {
	now := time.Now()
	if m := limitEpochRe.FindStringSubmatch(msg); m != nil {
		if d := durationFromEpoch(m[2], now); d > 0 {
			return minDuration(d, maxLimitLock)
		}
	}
	if m := limitRetryRe.FindStringSubmatch(msg); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return minDuration(time.Duration(n)*time.Second, maxLimitLock)
		}
	} else if d, ok := durationFromRetryDate(msg, now); ok {
		return minDuration(d, maxLimitLock)
	}
	if m := limitInRe.FindStringSubmatch(msg); m != nil {
		n, _ := strconv.Atoi(m[1])
		if n <= 0 {
			return 0
		}
		var d time.Duration
		switch strings.ToLower(m[2])[:1] {
		case "s":
			d = time.Duration(n) * time.Second
		case "m":
			d = time.Duration(n) * time.Minute
		case "d":
			d = time.Duration(n) * 24 * time.Hour
		case "w":
			d = time.Duration(n) * 7 * 24 * time.Hour
		default:
			d = time.Duration(n) * time.Hour
		}
		return minDuration(d, maxLimitLock)
	}
	if m := limitDateRe.FindStringSubmatch(msg); m != nil {
		if target, ok := timeForDate(m[1], m[2], m[3], m[4], m[5]); ok && target.After(now) {
			return minDuration(target.Sub(now), maxLimitLock)
		}
	}
	if m := limitWeekRe.FindStringSubmatch(msg); m != nil {
		wd := weekdayIndex[strings.ToLower(m[1])[:3]]
		target := timeForWeekday(now, wd, m[2], m[3], m[4], tzLocation(m[5]))
		if target.After(now) {
			return minDuration(target.Sub(now), maxLimitLock)
		}
		return 0
	}
	// 24h "resets at 15:00 (UTC)" must be tried before the 12h pattern, whose
	// optional am/pm would otherwise mis-split "15:00" into hour=15 + min="".
	if m := limitAt24Re.FindStringSubmatch(msg); m != nil && m[1] != "" {
		if h, err := strconv.Atoi(m[1]); err == nil && h >= 13 && h <= 23 {
			if target, ok := timeFor24h(now, m[1], m[2], tzLocation(m[4])); ok {
				if target.After(now) {
					return minDuration(target.Sub(now), maxLimitLock)
				}
				if target = target.Add(24 * time.Hour); target.After(now) {
					return minDuration(target.Sub(now), maxLimitLock)
				}
			}
		}
	}
	if m := limitAtRe.FindStringSubmatch(msg); m != nil {
		loc := tzLocation(m[4])
		target := timeForToday(now, m[1], m[2], m[3], loc)
		if target.After(now) {
			return minDuration(target.Sub(now), maxLimitLock)
		}
		// Passed today → same time tomorrow (in the message's zone).
		target = target.Add(24 * time.Hour)
		if target.After(now) {
			return minDuration(target.Sub(now), maxLimitLock)
		}
	}
	return 0
}

// durationFromEpoch turns a 10-digit (seconds) or 13-digit (ms) unix timestamp
// from a resets_at-style JSON field into a wait duration. 0 when expired.
func durationFromEpoch(digits string, now time.Time) time.Duration {
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	if len(digits) > 10 {
		n /= 1000
	}
	target := time.Unix(n, 0)
	if !target.After(now) {
		return 0
	}
	return target.Sub(now)
}

// durationFromRetryDate handles a "retry-after: <HTTP date>" header value.
func durationFromRetryDate(msg string, now time.Time) (time.Duration, bool) {
	idx := strings.Index(strings.ToLower(msg), "retry-after:")
	if idx < 0 {
		return 0, false
	}
	rest := strings.TrimSpace(msg[idx+len("retry-after:"):])
	if rest == "" || (rest[0] >= '0' && rest[0] <= '9') {
		return 0, false // numeric form is handled by limitRetryRe
	}
	// Date runs to the GMT token ("Wed, 21 Oct 2015 07:28:00 GMT").
	end := strings.Index(rest, "GMT")
	if end < 0 {
		return 0, false
	}
	dateStr := strings.TrimSpace(rest[:end+3])
	if t, err := time.Parse(time.RFC1123, dateStr); err == nil && t.After(now) {
		return t.Sub(now), true
	}
	if t, err := time.Parse("Mon, 02 Jan 2006 15:04:05 GMT", dateStr); err == nil && t.After(now) {
		return t.Sub(now), true
	}
	return 0, false
}

// tzLocation resolves the IANA zone from "(America/New_York)"-style suffixes.
// Unknown/empty zones fall back to the server's local zone; UTC/GMT map to UTC.
func tzLocation(raw string) *time.Location {
	name := strings.TrimSpace(raw)
	if name == "" {
		return time.Local
	}
	if strings.EqualFold(name, "UTC") || strings.EqualFold(name, "GMT") || strings.EqualFold(name, "Z") {
		return time.UTC
	}
	// Parenthesized value may carry extra words; take the slash-bearing token.
	for _, tok := range strings.Fields(name) {
		clean := strings.Trim(tok, "(),")
		if strings.Contains(clean, "/") {
			if loc, err := time.LoadLocation(clean); err == nil {
				return loc
			}
		}
	}
	if loc, err := time.LoadLocation(name); err == nil {
		return loc
	}
	return time.Local
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func parseClock(hourStr, minStr, ampm string) (int, int) {
	h, _ := strconv.Atoi(hourStr)
	mn := 0
	if minStr != "" {
		mn, _ = strconv.Atoi(minStr)
	}
	ap := strings.ToLower(ampm)
	if ap == "am" && h == 12 {
		h = 0
	} else if ap == "pm" && h < 12 {
		h += 12
	}
	return h, mn
}

func timeForToday(now time.Time, hourStr, minStr, ampm string, loc *time.Location) time.Time {
	if loc == nil {
		loc = now.Location()
	}
	inZone := now.In(loc)
	h, mn := parseClock(hourStr, minStr, ampm)
	return time.Date(inZone.Year(), inZone.Month(), inZone.Day(), h, mn, 0, 0, loc)
}

func timeFor24h(now time.Time, hourStr, minStr string, loc *time.Location) (time.Time, bool) {
	if loc == nil {
		loc = now.Location()
	}
	h, err1 := strconv.Atoi(hourStr)
	mn, err2 := strconv.Atoi(minStr)
	if err1 != nil || err2 != nil || h < 0 || h > 23 || mn < 0 || mn > 59 {
		return time.Time{}, false
	}
	inZone := now.In(loc)
	return time.Date(inZone.Year(), inZone.Month(), inZone.Day(), h, mn, 0, 0, loc), true
}

func timeForDate(yearStr, monStr, dayStr, hourStr, minStr string) (time.Time, bool) {
	y, err1 := strconv.Atoi(yearStr)
	mo, err2 := strconv.Atoi(monStr)
	d, err3 := strconv.Atoi(dayStr)
	h, err4 := strconv.Atoi(hourStr)
	mn, err5 := strconv.Atoi(minStr)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil {
		return time.Time{}, false
	}
	return time.Date(y, time.Month(mo), d, h, mn, 0, 0, time.UTC), true
}

func timeForWeekday(now time.Time, wd time.Weekday, hourStr, minStr, ampm string, loc *time.Location) time.Time {
	if loc == nil {
		loc = now.Location()
	}
	inZone := now.In(loc)
	h, mn := parseClock(hourStr, minStr, ampm)
	delta := (int(wd) - int(inZone.Weekday()) + 7) % 7
	day := inZone.AddDate(0, 0, delta)
	t := time.Date(day.Year(), day.Month(), day.Day(), h, mn, 0, 0, loc)
	if delta == 0 && !t.After(now) {
		t = t.AddDate(0, 0, 7)
	}
	return t
}

// LimitReasonSnippet shortens an upstream limit message for dashboard storage.
func LimitReasonSnippet(msg string) string {
	s := strings.Join(strings.Fields(msg), " ")
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}
