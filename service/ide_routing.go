package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

var ideRequestPattern = regexp.MustCompile("^[a-f0-9]{48}$")
var ideSlotPathPattern = regexp.MustCompile("^/mcp/([A-Za-z0-9_-]{1,64})$")

// A request from the IDE carries a private capability in an HTTP header, not in
// the model prompt. Bind the selected account's actual MCP URLs before Claude runs.
func bindIDERouting(ctx context.Context, requestID string, toolURLs []string) (busy bool, err error) {
	if requestID == "" {
		return false, nil
	}
	if !ideRequestPattern.MatchString(requestID) {
		return false, fmt.Errorf("invalid IDE request ID")
	}
	seen := make(map[string]bool)
	for _, raw := range toolURLs {
		u, parseErr := url.Parse(raw)
		if parseErr != nil || (u.Scheme != "http" && u.Scheme != "https") {
			continue
		}
		if strings.TrimRight(u.Path, "/") == "/mcp" {
			seen[""] = true
			continue
		}
		if match := ideSlotPathPattern.FindStringSubmatch(u.Path); match != nil {
			seen[match[1]] = true
		}
	}
	slots := make([]string, 0, len(seen))
	for slot := range seen {
		slots = append(slots, slot)
	}
	sort.Strings(slots)
	if len(slots) == 0 {
		return false, fmt.Errorf("selected account has no MCP slot URL; sync MCP with per-account slots enabled")
	}
	endpoint := strings.TrimSpace(os.Getenv("IDE_MCP_BIND_URL"))
	if endpoint == "" {
		endpoint = "http://127.0.0.1:3001/chat/bind"
	}
	// The destination is operator-configured, never supplied by the API client.
	payload, err := json.Marshal(map[string]any{"requestId": requestID, "slots": slots})
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 5 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("cannot bind IDE MCP slot: %w", err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 8192))
	if err != nil {
		return false, err
	}
	if res.StatusCode == http.StatusConflict {
		var data struct{ Code string }
		if json.Unmarshal(body, &data) == nil && data.Code == "slot_busy" {
			return true, nil
		}
	}
	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("IDE MCP bind returned HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(body)))
	}
	return false, nil
}
