package config

import (
	"encoding/json"
	"errors"
)

// RemoteDashboard delegates file persistence to the serverless handler.
var RemoteDashboard bool

// Only fields editable from the dashboard belong in the encrypted record.
type dashboard struct {
	TemporaryChat                                                                       *bool `json:",omitempty"`
	ChatDelete                                                                          *bool `json:",omitempty"` // Older snapshots omit this setting.
	Accounts                                                                            []CookieAccount
	EnableTools, OnlyLastImage, EnableMCP, EnableGeolocation, EnableGrove, EnableMemory bool
	BuiltinTools                                                                        map[string]bool
	MCPToolMode, GatewayKey                                                             string
	MCPToolModes                                                                        map[string]string
}

func (c *Config) DashboardJSON() ([]byte, error) {
	c.RwMutx.RLock()
	defer c.RwMutx.RUnlock()
	d := dashboard{ChatDelete: &c.ChatDelete, TemporaryChat: &c.TemporaryChat,
		EnableTools: c.EnableTools, OnlyLastImage: c.OnlyLastImage, EnableMCP: c.EnableMCP,
		EnableGeolocation: c.EnableGeolocation, EnableGrove: c.EnableGrove, EnableMemory: c.EnableMemory,
		BuiltinTools: c.BuiltinTools, MCPToolMode: c.MCPToolMode, MCPToolModes: c.MCPToolModes, GatewayKey: c.GatewayKey}
	for _, s := range c.Sessions {
		d.Accounts = append(d.Accounts, CookieAccount{Name: s.DisplayName, Disabled: s.Disabled, Cookies: s.CookieJSON})
	}
	return json.Marshal(d)
}

func (c *Config) RestoreDashboard(data []byte) error {
	var d dashboard
	if err := json.Unmarshal(data, &d); err != nil {
		return err
	}
	if d.BuiltinTools == nil {
		return errors.New("invalid dashboard settings")
	}
	var sessions []SessionInfo
	for _, a := range d.Accounts {
		s, ok := buildSessionFromCookies(a.Name, a.Cookies)
		if !ok {
			return errors.New("invalid stored account")
		}
		s.Disabled = a.Disabled
		sessions = append(sessions, s)
	}
	c.RwMutx.Lock()
	defer c.RwMutx.Unlock()
	c.Sessions = sessions
	if d.TemporaryChat != nil {
		c.TemporaryChat = *d.TemporaryChat
	}
	if d.ChatDelete != nil {
		c.ChatDelete = *d.ChatDelete
	}
	c.EnableTools, c.OnlyLastImage, c.EnableMCP = d.EnableTools, d.OnlyLastImage, d.EnableMCP
	c.EnableGeolocation, c.EnableGrove, c.EnableMemory = d.EnableGeolocation, d.EnableGrove, d.EnableMemory
	c.BuiltinTools, c.MCPToolMode, c.MCPToolModes, c.GatewayKey = d.BuiltinTools, d.MCPToolMode, d.MCPToolModes, d.GatewayKey
	return nil
}
