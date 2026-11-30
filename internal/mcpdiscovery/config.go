/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package mcpdiscovery pulls tool catalogs from MCP 2026-07-28 (stateless)
// servers and renders the catalog and Praxis chain for the mcp_poc filter
// (praxis-proxy/ai#2127).
package mcpdiscovery

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"sigs.k8s.io/yaml"
)

const (
	defaultListenAddress = "0.0.0.0:8080"
	defaultPath          = "/mcp"
	schemeHTTP           = "http"
	schemeHTTPS          = "https"
)

// namePattern restricts server names, which become Praxis cluster names.
var namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Config is the discovery service input.
type Config struct {
	// Listener is the public Praxis listener that serves the aggregated endpoint.
	Listener ListenerConfig `json:"listener"`
	// Policy is the PPE policy filter placed between the mcp_poc stages.
	Policy PolicyConfig `json:"policy"`
	// AllowPrivateEndpoints lets Praxis proxy to private or loopback upstreams.
	// Needed for local development.
	AllowPrivateEndpoints bool `json:"allowPrivateEndpoints,omitempty"`
	// Servers are the upstream MCP servers to discover.
	Servers []ServerConfig `json:"servers"`
}

// PolicyConfig points at a hand-written PPE policy; discovery never writes it.
// mcp_poc requires the capabilities this filter produces, so it is mandatory.
type PolicyConfig struct {
	// ConfigPath is the policy file as Praxis sees it.
	ConfigPath string `json:"configPath"`
	// AllowPrivateIdp lets PPE reach an IdP on a private address. Local only.
	AllowPrivateIdp bool `json:"allowPrivateIdp,omitempty"`
}

// ListenerConfig describes the public endpoint.
type ListenerConfig struct {
	// Address is the host:port Praxis listens on.
	Address string `json:"address,omitempty"`
	// Path is the public MCP path.
	Path string `json:"path,omitempty"`
}

// ServerConfig describes one upstream MCP server.
type ServerConfig struct {
	// Name is unique and becomes the Praxis cluster name.
	Name string `json:"name"`
	// URL is the upstream MCP endpoint, e.g. https://weather.internal/mcp.
	URL string `json:"url"`
	// Prefix is prepended to every tool name this server exposes.
	Prefix string `json:"prefix"`

	parsed *url.URL
}

// LoadConfig reads and validates a config file.
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return ParseConfig(raw)
}

// ParseConfig parses and validates config bytes, applying defaults.
func ParseConfig(raw []byte) (*Config, error) {
	var cfg Config
	if err := yaml.UnmarshalStrict(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if cfg.Listener.Address == "" {
		cfg.Listener.Address = defaultListenAddress
	}
	if cfg.Listener.Path == "" {
		cfg.Listener.Path = defaultPath
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) validate() error {
	var errs []error
	if _, _, err := net.SplitHostPort(c.Listener.Address); err != nil {
		errs = append(errs, fmt.Errorf("listener.address: %w", err))
	}
	if !strings.HasPrefix(c.Listener.Path, "/") {
		errs = append(errs, errors.New("listener.path: must start with /"))
	}
	if c.Policy.ConfigPath == "" {
		errs = append(errs, errors.New("policy.configPath: required, mcp_poc denies every request without PPE"))
	}
	if c.Servers == nil {
		errs = append(errs, errors.New("servers: required; use [] to remove all servers"))
	}
	names := map[string]struct{}{}
	prefixes := map[string]string{}
	for i := range c.Servers {
		s := &c.Servers[i]
		field := fmt.Sprintf("servers[%d]", i)
		if !namePattern.MatchString(s.Name) {
			errs = append(errs, fmt.Errorf("%s.name %q: must be a DNS label", field, s.Name))
		}
		if _, dup := names[s.Name]; dup {
			errs = append(errs, fmt.Errorf("%s.name %q: duplicate", field, s.Name))
		}
		names[s.Name] = struct{}{}
		if !routeToken.MatchString(s.Prefix) {
			errs = append(errs, fmt.Errorf("%s.prefix %q: must be 1-255 chars of [A-Za-z0-9_-]", field, s.Prefix))
		}
		if other, dup := prefixes[s.Prefix]; dup {
			errs = append(errs, fmt.Errorf("%s.prefix %q: already used by %q", field, s.Prefix, other))
		}
		prefixes[s.Prefix] = s.Name
		parsed, err := url.Parse(s.URL)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("%s.url: invalid URL", field))
		case parsed.Scheme != schemeHTTP && parsed.Scheme != schemeHTTPS:
			errs = append(errs, fmt.Errorf("%s.url: scheme must be http or https", field))
		case parsed.Hostname() == "":
			errs = append(errs, fmt.Errorf("%s.url: host is required", field))
		case parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "":
			errs = append(errs, fmt.Errorf("%s.url: userinfo, query and fragment are not supported", field))
		default:
			s.parsed = parsed
		}
	}
	return errors.Join(errs...)
}

// endpoint returns host:port for the Praxis cluster.
func (s *ServerConfig) endpoint() string {
	port := s.parsed.Port()
	if port == "" {
		port = "80"
		if s.parsed.Scheme == schemeHTTPS {
			port = "443"
		}
	}
	return net.JoinHostPort(s.parsed.Hostname(), port)
}

// path returns the upstream MCP path.
func (s *ServerConfig) path() string {
	if s.parsed.Path == "" {
		return "/"
	}
	return s.parsed.Path
}
