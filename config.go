package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// chainAddr returns the address this node advertises to the ring:
// the host:port the previous hop should dial. The user may configure
// a bare host (or bare IP); the listen port is appended then. An
// empty result means the node does not advertise an address (chain
// disabled, or no public address configured).
func (c *ClientConfig) chainAddr() string {
	if !c.ChainEnabled {
		return ""
	}
	addr := strings.TrimSpace(c.ChainPublicAddr)
	if addr == "" {
		return ""
	}
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr // already host:port
	}
	port := c.ChainListenPort
	if port <= 0 {
		port = 48097
	}
	if ip := net.ParseIP(strings.Trim(addr, "[]")); ip != nil && strings.Contains(addr, ":") {
		return fmt.Sprintf("[%s]:%d", strings.Trim(addr, "[]"), port) // bare IPv6 literal needs brackets
	}
	return fmt.Sprintf("%s:%d", addr, port)
}

// dtLayout is the canonical storage format for datetimes in the
// config and reports: minute precision, local time.
const dtLayout = "2006-01-02 15:04"

// parseDateTime parses a stored datetime ("YYYY-MM-DD HH:MM"); a
// legacy date-only value ("YYYY-MM-DD") is accepted as midnight.
func parseDateTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.ParseInLocation(dtLayout, s, time.Local); err == nil {
		return t, true
	}
	if t, err := time.ParseInLocation("2006-01-02", s, time.Local); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// v1.0 unified configuration. One file, managed by the program itself:
// the install script creates it (vpsmon init), the WebUI edits it, the
// daemon hot-applies changes. Sections: web (panel), server
// (aggregator), client (agent).

type WebConfig struct {
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`  // pbkdf2 hash, never plaintext
	APIToken string `json:"api_token"` // read-only token for /api/nodes
	TLSCert  string `json:"tls_cert"`
	TLSKey   string `json:"tls_key"`
}

type ServerConfig struct {
	Enabled     bool   `json:"enabled"`
	IngestToken string `json:"ingest_token"`
	// ChainOrder is the saved ring member order (node names, one per
	// line) for the traffic chain; written when a chain session is
	// started from the /chain page.
	ChainOrder string `json:"chain_order"`
}

type ClientConfig struct {
	Enabled           bool    `json:"enabled"`
	ServerURL         string  `json:"server_url"`
	Token             string  `json:"token"`
	NodeName          string  `json:"node_name"`
	QuotaG            float64 `json:"quota_g"`
	NextReset         string  `json:"next_reset"` // "YYYY-MM-DD HH:MM" local; "" = no auto reset
	Expiry            string  `json:"expiry"`     // "YYYY-MM-DD HH:MM" local; "" = none
	InitialUsedG      float64 `json:"initial_used_g"`
	TrafficMode       string  `json:"traffic_mode"`
	Interface         string  `json:"interface"` // "auto", one interface name, or a comma-separated list to sum (e.g. "eth0,eth1")
	SampleIntervalSec int     `json:"sample_interval_sec"`
	ReportIntervalSec int     `json:"report_interval_sec"`

	// Traffic chain (see chain.go): this node can take part in a
	// ring that passes a generated stream from node to node.
	ChainEnabled    bool   `json:"chain_enabled"`
	ChainListenPort int    `json:"chain_listen_port"` // port the previous hop dials into
	ChainPublicAddr string `json:"chain_public_addr"` // host[:port] the previous hop should dial; "" = do not advertise
}

type AppConfig struct {
	Version   int          `json:"version"`
	Web       WebConfig    `json:"web"`
	Server    ServerConfig `json:"server"`
	Client    ClientConfig `json:"client"`
	StateFile string       `json:"state_file"`
}

func (c *AppConfig) applyDefaults() {
	if c.Version == 0 {
		c.Version = 1
	}
	if c.Web.Port <= 0 || c.Web.Port > 65535 {
		c.Web.Port = 48096
	}
	if c.Web.Username == "" {
		c.Web.Username = "admin"
	}
	if c.Client.SampleIntervalSec <= 0 {
		c.Client.SampleIntervalSec = 15
	}
	if c.Client.ReportIntervalSec <= 0 {
		c.Client.ReportIntervalSec = 15
	}
	if c.Client.ChainEnabled && c.Client.ChainListenPort == 0 {
		c.Client.ChainListenPort = 48097
	}
	if c.Client.TrafficMode == "" {
		c.Client.TrafficMode = "both"
	}
	if c.Client.Interface == "" {
		c.Client.Interface = "auto"
	}
	// Normalize an explicit interface list (" eth0 , eth1 ") to its
	// canonical comma-joined form. An invalid value is left as-is;
	// loadAppConfig / the WebUI reject it with a clear error.
	if names, auto, err := parseInterfaceSetting(c.Client.Interface); err == nil && !auto {
		c.Client.Interface = strings.Join(names, ",")
	}
	// Normalize the two datetimes to the canonical minute-precision
	// format; an unparseable non-empty value is dropped.
	if c.Client.NextReset != "" {
		if t, ok := parseDateTime(c.Client.NextReset); ok {
			c.Client.NextReset = t.Format(dtLayout)
		} else {
			c.Client.NextReset = ""
		}
	}
	if c.Client.Expiry != "" {
		if t, ok := parseDateTime(c.Client.Expiry); ok {
			c.Client.Expiry = t.Format(dtLayout)
		} else {
			c.Client.Expiry = ""
		}
	}
	if c.StateFile == "" {
		c.StateFile = "/var/lib/vpsmon/state.json"
	}
}

func loadAppConfig(path string) (*AppConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c AppConfig
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	c.applyDefaults()
	if err := validateInterfaceSetting(c.Client.Interface); err != nil {
		return nil, fmt.Errorf("parse %s: client.%w", path, err)
	}
	return &c, nil
}

func (c *AppConfig) save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
