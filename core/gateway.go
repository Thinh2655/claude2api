package core

import (
	"claude2api/config"
	"claude2api/logger"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/imroc/req/v3"
)

const claudeBaseURL = "https://claude.ai"
const localTokenCookie = "claude2api_session"

// GatewayClient builds a browser-fingerprinted client for proxying requests
func GatewayClient(sessionKey string, timeout time.Duration) *req.Client {
	client := req.C().ImpersonateChrome().SetTimeout(timeout)
	client.Transport.SetResponseHeaderTimeout(time.Second * 120)
	if config.ConfigInstance.Proxy != "" {
		client.SetProxyURL(config.ConfigInstance.Proxy)
	}
	return client
}

// gatewayHandler reverse-proxies claude.ai onto the local port so the real
// web UI works from the browser against localhost, authenticated with one of
// the configured sessionKeys.
type gatewayHandler struct {
	proxy *httputil.ReverseProxy
}

type gatewayCompletionSession struct{}

type gatewayTransport struct {
	http, websocket http.RoundTripper
}

func (t gatewayTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return t.websocket.RoundTrip(r)
	}
	return t.http.RoundTrip(r)
}

func (h *gatewayHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if IsGatewayArtifactHost(r.Host) && !gatewayArtifactName.MatchString((&url.URL{Host: r.Host}).Hostname()) {
		http.NotFound(w, r)
		return
	}
	if !IsGatewayArtifactHost(r.Host) && gatewayArtifactOrigin(r) {
		http.Error(w, "Artifact content cannot access the gateway", http.StatusForbidden)
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if !IsGatewayArtifactHost(r.Host) && r.Method == http.MethodPost && len(parts) == 6 && parts[0] == "api" && parts[1] == "organizations" && parts[3] == "chat_conversations" && (parts[5] == "completion" || parts[5] == "retry_completion") {
		session := gatewaySession(r)
		client := NewClientWithCookie(session.SessionKey, config.ConfigInstance.Proxy, "", session.ExtraCookie, session.DeviceID)
		release, err := client.TryStartCompletion(r.Context())
		if err != nil {
			message := "Could not verify Claude account"
			if errors.Is(err, ErrAccountBusy) {
				w.Header().Set("Retry-After", "1")
				message = ErrAccountBusy.Error()
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
			return
		}
		defer release()
		defer func() {
			if r.Context().Err() != nil {
				client.SetOrgID(parts[2])
				if err := client.StopResponse(parts[4]); err != nil {
					logger.Warn("Could not stop gateway completion: %v", err)
				}
			}
		}()
		r = r.WithContext(context.WithValue(r.Context(), gatewayCompletionSession{}, session))
	}
	h.proxy.ServeHTTP(w, r)
}

func NewGatewayHandler() http.Handler {
	target, _ := url.Parse(claudeBaseURL)
	h := &gatewayHandler{
		proxy: httputil.NewSingleHostReverseProxy(target),
	}
	// Use the browser-fingerprinted transport from imroc/req so Cloudflare
	// sees a Chrome TLS/HTTP2 signature instead of Go's default client
	gwClient := req.C().ImpersonateChrome().SetTimeout(5 * time.Minute)
	wsClient := req.C().EnableForceHTTP1()
	if config.ConfigInstance.Proxy != "" {
		gwClient.SetProxyURL(config.ConfigInstance.Proxy)
		wsClient.SetProxyURL(config.ConfigInstance.Proxy)
	}
	// WebSocket upgrades need HTTP/1.1; Chrome impersonation otherwise uses HTTP/2.
	h.proxy.Transport = gatewayTransport{gwClient.Transport, wsClient.Transport}
	origDirector := h.proxy.Director
	h.proxy.Director = func(req *http.Request) {
		local := gatewayLocalOrigin(req)
		artifact := IsGatewayArtifactHost(req.Host)
		origDirector(req)
		if artifact {
			gatewayRewriteArtifactRequest(req, local)
			return
		}
		req.Host = "claude.ai"
		gatewayRewriteRequest(req)
		req.Header.Set("Accept-Encoding", "identity")
		*req = *req.WithContext(context.WithValue(req.Context(), gatewayOrigin{}, local))
	}
	h.proxy.ModifyResponse = func(resp *http.Response) error {
		if strings.HasSuffix(resp.Request.URL.Hostname(), ".frame.claudeusercontent.com") {
			return gatewayModifyArtifactResponse(resp)
		}
		return gatewayModifyResponse(resp)
	}
	h.proxy.FlushInterval = 100 * time.Millisecond // stream SSE promptly
	h.proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		logger.Error("gateway error for %s %s: %v", r.Method, r.URL.Path, err)
		w.WriteHeader(http.StatusBadGateway)
	}
	return h
}

// pickSession picks the session for gateway upstream requests. Order:
// (1) the explicit GATEWAY_KEY the user selected (always honored, cookie or not);
// (2) the first session that carries a full browser cookie file, so the
// proxied web UI reaches claude.ai with the same cookie state the real browser
// uses when no account is pinned;
// (3) the first pool session.
func pickSession(sessions []config.SessionInfo, gatewayKey string) config.SessionInfo {
	if len(sessions) == 0 {
		return config.SessionInfo{}
	}
	usable := func(s config.SessionInfo) bool {
		if s.Disabled {
			return false
		}
		if _, _, _, limited := config.SessionLimited(s.SessionKey); limited {
			return false
		}
		return true
	}
	if gatewayKey != "" {
		for i := range sessions {
			if sessions[i].SessionKey == gatewayKey {
				if usable(sessions[i]) {
					return sessions[i]
				}
				break
			}
		}
	}
	for i := range sessions {
		if sessions[i].ExtraCookie != "" && usable(sessions[i]) {
			return sessions[i]
		}
	}
	for i := range sessions {
		if usable(sessions[i]) {
			return sessions[i]
		}
	}
	return sessions[0]
}

// chromeCommonHeaders are what ImpersonateChrome would set. The gateway
// transport carries the Chrome TLS fingerprint but NOT the header set (that
// lives in req.Client), and Cloudflare rejects claude.ai requests that have
// the TLS signature without matching browser headers, so we apply them here.
var chromeCommonHeaders = map[string]string{
	"pragma":             "no-cache",
	"cache-control":      "no-cache",
	"sec-ch-ua":          `"Not_A Brand";v="8", "Chromium";v="120", "Google Chrome";v="120"`,
	"sec-ch-ua-mobile":   "?0",
	"sec-ch-ua-platform": `"Windows"`,
	"user-agent":         "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
	"accept":             "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7",
	"accept-language":    "en-US,en;q=0.9",
}

// gatewayRewriteRequest strips hop-by-hop/browser headers, injects browser
// headers + the sessionKey cookie before forwarding to claude.ai.
func gatewayRewriteRequest(req *http.Request) {
	dropHeaders := []string{
		"x-forwarded-for", "x-forwarded-host", "x-forwarded-proto",
		"x-real-ip", "cf-connecting-ip", "cf-ray", "cf-visitor",
		"forwarded", "via",
	}
	for _, name := range dropHeaders {
		req.Header.Del(name)
	}

	for k, v := range chromeCommonHeaders {
		req.Header.Set(k, v)
	}
	if req.Method == http.MethodPost || req.Method == http.MethodPut ||
		req.Method == http.MethodPatch || req.Method == http.MethodDelete {
		req.Header.Set("sec-fetch-site", "same-origin")
		req.Header.Set("sec-fetch-mode", "cors")
		req.Header.Set("sec-fetch-dest", "empty")
	} else {
		req.Header.Set("sec-fetch-site", "none")
		req.Header.Set("sec-fetch-mode", "navigate")
		req.Header.Set("sec-fetch-user", "?1")
		req.Header.Set("sec-fetch-dest", "document")
	}

	session, reserved := req.Context().Value(gatewayCompletionSession{}).(config.SessionInfo)
	if !reserved {
		session = gatewaySession(req)
	}
	req.Header.Del("X-Claude2Api-Key")

	// Forward the same browser cookie state the client path uses: start from
	// the full cookie file header (cf_bm, routingHint, …) when the session has
	// one, then ensure sessionKey is present.
	cookie := session.ExtraCookie
	if !strings.Contains(cookie, "sessionKey=") {
		cookie = strings.TrimSpace(cookie)
		if cookie != "" {
			cookie += "; "
		}
		cookie += "sessionKey=" + session.SessionKey
	}
	req.Header.Set("Cookie", cookie)
	if session.DeviceID != "" {
		req.Header.Set("anthropic-device-id", session.DeviceID)
	}
	req.Header.Set("Origin", claudeBaseURL)
	req.Header.Set("Referer", claudeBaseURL+"/")

	// The browser sends Host: localhost; claude.ai expects its own host,
	// already set by Director via req.Host
}

func gatewaySession(req *http.Request) config.SessionInfo {
	sessionKey := req.Header.Get("X-Claude2Api-Key")
	if sessionKey == "" {
		if cookie, err := req.Cookie(localTokenCookie); err == nil {
			sessionKey, _ = url.QueryUnescape(cookie.Value)
		}
	}
	cfg := config.ConfigInstance
	cfg.RwMutx.RLock()
	defer cfg.RwMutx.RUnlock()
	if sessionKey != "" {
		for _, session := range cfg.Sessions {
			if session.SessionKey == sessionKey {
				return session
			}
		}
	}
	return pickSession(cfg.Sessions, cfg.GatewayKey)
}

// gatewayModifyResponse rewrites claude.ai responses so they work when served
// from localhost: strip CSP/frame guards and rewrite redirects.
func gatewayModifyResponse(resp *http.Response) error {
	// Drop security headers that break same-origin assumptions on localhost
	resp.Header.Del("Content-Security-Policy")
	resp.Header.Del("Content-Security-Policy-Report-Only")
	resp.Header.Del("X-Frame-Options")
	resp.Header.Del("Clear-Site-Data")

	// Rewrite Set-Cookie domains so claude.ai cookies apply on localhost
	if cookies := resp.Header.Values("Set-Cookie"); len(cookies) > 0 {
		resp.Header.Del("Set-Cookie")
		for _, c := range cookies {
			c = rewriteSetCookie(c)
			resp.Header.Add("Set-Cookie", c)
		}
	}

	// Rewrite redirect Location headers to stay on localhost
	if loc := resp.Header.Get("Location"); loc != "" && strings.HasPrefix(loc, claudeBaseURL) {
		resp.Header.Set("Location", strings.TrimPrefix(loc, claudeBaseURL))
	}
	return gatewayRewriteFrameShell(resp)
}

func rewriteSetCookie(value string) string {
	parts := strings.Split(value, ";")
	kept := parts[:1]
	for _, attr := range parts[1:] {
		attr = strings.TrimSpace(attr)
		lower := strings.ToLower(attr)
		if strings.HasPrefix(lower, "domain=") || lower == "secure" || strings.HasPrefix(lower, "samesite=none") {
			continue
		}
		kept = append(kept, attr)
	}
	return strings.Join(kept, "; ")
}

// GatewayStatusHandler reports whether the gateway is enabled
func GatewayStatusHandler(gc interface{ JSON(int, interface{}) }) {
	gc.JSON(http.StatusOK, map[string]interface{}{
		"gateway": "enabled",
	})
}

var _ = io.Discard // keep io import if unused in future edits
