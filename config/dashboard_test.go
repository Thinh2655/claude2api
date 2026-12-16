package config

import (
	"bytes"
	"testing"
)

func TestDashboardRestore(t *testing.T) {
	c := &Config{APIKey: "never-store", BuiltinTools: map[string]bool{"web_search": true}, EnableMCP: true}
	c.AddSessionFromCookies("sample", []CookieFile{{Domain: ".claude.ai", Name: "sessionKey", Value: "dummy"}})
	c.Sessions[0].Disabled = true
	data, err := c.DashboardJSON()
	if err != nil || bytes.Contains(data, []byte("never-store")) {
		t.Fatal("unexpected dashboard encoding")
	}
	next := &Config{APIKey: "different"}
	if err := next.RestoreDashboard(data); err != nil {
		t.Fatal(err)
	}
	if len(next.Sessions) != 1 || !next.Sessions[0].Disabled || next.Sessions[0].SessionKey != "dummy" || next.APIKey != "different" || !next.EnableMCP || !next.BuiltinTools["web_search"] {
		t.Fatal("restore lost dashboard state")
	}
}
