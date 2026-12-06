package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

type gatewayOrigin struct{}

const artifactLocalSuffix = ".frame.localhost"
const artifactUpstreamSuffix = ".frame.claudeusercontent.com"

// Claude's realtime client hardcodes wss://location.host, but the local mirror
// serves HTTP. Keep all other WebSocket destinations and native behavior intact.
const gatewayLocalWebSocket = `<script>if(location.protocol==="http:"){window.WebSocket=class extends window.WebSocket{constructor(address,protocols){const u=new URL(address,location.href);if(u.protocol==="wss:"&&u.host===location.host)u.protocol="ws:";super(u.href,...(protocols===undefined?[]:[protocols]));}}}</script>`

// Only known artifact host shapes can select an upstream; never accept arbitrary targets.
var gatewayArtifactName = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}(?:-top)?\.frame\.localhost$`)
var gatewayFrameAttribute = regexp.MustCompile(`data-frame-(uchost|tophost)="([0-9a-z-]+)\.frame\.claudeusercontent\.com"`)
var gatewayRuntimeScript = regexp.MustCompile(`(?s)(<script[^>]*>)(.*?)(</script>)`)

// IsGatewayArtifactHost also catches malformed names so they cannot reach main-site APIs.
func IsGatewayArtifactHost(host string) bool {
	return strings.HasSuffix(strings.ToLower((&url.URL{Host: host}).Hostname()), artifactLocalSuffix)
}

func gatewayArtifactOrigin(r *http.Request) bool {
	for _, name := range []string{"Origin", "Referer"} {
		if u, err := url.Parse(r.Header.Get(name)); err == nil && IsGatewayArtifactHost(u.Host) {
			return true
		}
	}
	return false
}

func gatewayLocalOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func gatewayRewriteFrameShell(resp *http.Response) error {
	local, _ := resp.Request.Context().Value(gatewayOrigin{}).(string)
	u, err := url.Parse(local)
	if err != nil || u.Hostname() != "localhost" || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		return nil
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		return fmt.Errorf("cannot rewrite artifact shell encoding %q", enc)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return err
	}
	body = gatewayFrameAttribute.ReplaceAllFunc(body, func(attr []byte) []byte {
		parts := gatewayFrameAttribute.FindSubmatch(attr)
		host := string(parts[2]) + artifactLocalSuffix
		if !gatewayArtifactName.MatchString(host) {
			return attr
		}
		if u.Port() != "" {
			host += ":" + u.Port()
		}
		value := `data-frame-` + string(parts[1]) + `="` + host + `"`
		if string(parts[1]) == "uchost" {
			value += ` data-frame-ucscheme="` + u.Scheme + `:" data-frame-readscheme="` + u.Scheme + `:"`
		}
		return []byte(value)
	})
	if u.Scheme == "http" {
		body = bytes.Replace(body, []byte("<head>"), []byte("<head>"+gatewayLocalWebSocket), 1)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	resp.Header.Del("ETag")
	return nil
}

func gatewayRewriteArtifactRequest(r *http.Request, local string) {
	u, _ := url.Parse(local)
	r.URL.Scheme = "https"
	r.URL.Host = strings.TrimSuffix(u.Hostname(), artifactLocalSuffix) + artifactUpstreamSuffix
	r.Host = r.URL.Host
	r.Header.Set("Accept-Encoding", "identity")
	// Artifact grants belong to this host. Never inject Claude account cookies here.
	cookies := r.Cookies()
	for _, name := range []string{"Authorization", "X-Claude2Api-Key", "Cookie"} {
		r.Header.Del(name)
	}
	for _, cookie := range cookies {
		if cookie.Name != "sessionKey" && cookie.Name != "sessionKeyV3" && cookie.Name != localTokenCookie {
			r.AddCookie(cookie)
		}
	}
	for _, name := range []string{"Origin", "Referer"} {
		if origin, err := url.Parse(r.Header.Get(name)); err == nil {
			if origin.Hostname() == "localhost" {
				origin.Scheme, origin.Host = "https", "claude.ai"
			} else if gatewayArtifactName.MatchString(origin.Hostname()) {
				origin.Scheme = "https"
				origin.Host = strings.TrimSuffix(origin.Hostname(), artifactLocalSuffix) + artifactUpstreamSuffix
			}
			r.Header.Set(name, origin.String())
		}
	}
	*r = *r.WithContext(context.WithValue(r.Context(), gatewayOrigin{}, local))
}

func gatewayModifyArtifactResponse(resp *http.Response) error {
	local, _ := resp.Request.Context().Value(gatewayOrigin{}).(string)
	u, _ := url.Parse(local)
	parent := u.Scheme + "://localhost"
	if u.Port() != "" {
		parent += ":" + u.Port()
	}
	rewrite := strings.NewReplacer("https://"+resp.Request.URL.Host, local, claudeBaseURL, parent)
	// Keep script hashes, sandbox restrictions, and all other directives intact.
	for _, name := range []string{"Content-Security-Policy", "Content-Security-Policy-Report-Only", "Access-Control-Allow-Origin", "Location"} {
		values := resp.Header.Values(name)
		resp.Header.Del(name)
		for _, value := range values {
			resp.Header.Add(name, rewrite.Replace(value))
		}
	}
	resp.Header.Del("X-Frame-Options")
	cookies := resp.Cookies()
	resp.Header.Del("Set-Cookie")
	for _, cookie := range cookies {
		cookie.Domain = ""
		resp.Header.Add("Set-Cookie", cookie.String())
	}
	return gatewayRewriteArtifactRuntime(resp, parent)
}

// The platform's Docs handshake also pins the shell origin in its bootstrap
// and hello module. Translate that exact origin, retaining source/origin checks.
func gatewayRewriteArtifactRuntime(resp *http.Response, parent string) error {
	path := resp.Request.URL.Path
	typedHello := (strings.Contains(path, "/artifact-type/hello-early.") || strings.HasPrefix(path, "/_runtime/")) && strings.HasSuffix(path, ".js")
	html := strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html")
	if !typedHello && !html {
		return nil
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		return fmt.Errorf("cannot rewrite artifact runtime encoding %q", enc)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return err
	}
	rewrite := strings.NewReplacer(`"https://claude.ai"`, `"`+parent+`"`, "`https://claude.ai`", "`"+parent+"`", `'https://claude.ai'`, `'`+parent+`'`)
	if typedHello {
		body = []byte(rewrite.Replace(string(body)))
	} else {
		body = gatewayRuntimeScript.ReplaceAllFunc(body, func(script []byte) []byte {
			parts := gatewayRuntimeScript.FindSubmatch(script)
			if !bytes.Contains(parts[2], []byte("__FRAME_PREAMBLE")) {
				return script
			}
			updated := rewrite.Replace(string(parts[2]))
			oldHash, newHash := sha256.Sum256(parts[2]), sha256.Sum256([]byte(updated))
			for _, name := range []string{"Content-Security-Policy", "Content-Security-Policy-Report-Only"} {
				values := resp.Header.Values(name)
				resp.Header.Del(name)
				for _, value := range values {
					resp.Header.Add(name, strings.ReplaceAll(value, base64.StdEncoding.EncodeToString(oldHash[:]), base64.StdEncoding.EncodeToString(newHash[:])))
				}
			}
			return []byte(string(parts[1]) + updated + string(parts[3]))
		})
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	resp.Header.Set("Cache-Control", "no-store")
	resp.Header.Del("ETag")
	return nil
}
