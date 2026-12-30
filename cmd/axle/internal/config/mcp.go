package config

import (
	"time"

	"github.com/skoowoo/axle/mcpclient"
)

// MCPServerConfig is the CLI/TOML/JSON shape of one MCP server.
// mcpclient.ServerConfig is the runtime connection contract and does not own file tags.
type MCPServerConfig struct {
	Name                string            `json:"name,omitempty" toml:"name,omitempty"`
	Type                string            `json:"type,omitempty" toml:"type,omitempty"`
	URL                 string            `json:"url,omitempty" toml:"url,omitempty"`
	Headers             map[string]string `json:"headers,omitempty" toml:"headers,omitempty"`
	Command             string            `json:"command,omitempty" toml:"command,omitempty"`
	Args                []string          `json:"args,omitempty" toml:"args,omitempty"`
	Env                 map[string]string `json:"env,omitempty" toml:"env,omitempty"`
	AllowTools          []string          `json:"allowTools,omitempty" toml:"allow_tools,omitempty"`
	EnableNotifications bool              `json:"enableNotifications,omitempty" toml:"enable_notifications,omitempty"`
	TimeoutSeconds      int               `json:"timeoutSeconds,omitempty" toml:"timeout_seconds,omitempty"`
}

func (c MCPServerConfig) ClientConfig() mcpclient.ServerConfig {
	return mcpclient.ServerConfig{
		Name:                c.Name,
		Type:                c.Type,
		URL:                 c.URL,
		Headers:             c.Headers,
		Command:             c.Command,
		Args:                c.Args,
		Env:                 c.Env,
		AllowTools:          c.AllowTools,
		EnableNotifications: c.EnableNotifications,
		Timeout:             time.Duration(c.TimeoutSeconds) * time.Second,
	}
}
