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

package mcpdiscovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
)

// routeToken mirrors mcp_poc's rule for names it forwards as header values.
var routeToken = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)

// ListFunc lists the tools of one server. ListTools satisfies it.
type ListFunc func(ctx context.Context, hc *http.Client, url string) ([]Tool, error)

// ServerCatalog is the discovered tools of one server.
type ServerCatalog struct {
	Server *ServerConfig
	Tools  []Tool
}

// Catalog is the result of one discovery pass, in config order.
type Catalog struct {
	Servers []ServerCatalog
}

// ToolCount returns the number of exposed tools.
func (c *Catalog) ToolCount() int {
	n := 0
	for idx := range c.Servers {
		n += len(c.Servers[idx].Tools)
	}
	return n
}

// Discover lists every server's tools, retaining a failed server's previous tools
// only when its name and URL still match. Current prefixes and validation apply
// to retained tools too. Invalid tools and later duplicate exposed names are
// dropped because mcp_poc refuses the whole catalog if any entry is invalid.
// The returned error joins discovery failures, even when all tools were retained.
func Discover(ctx context.Context, cfg *Config, list ListFunc, hc *http.Client, logger *slog.Logger, previous *Catalog) (*Catalog, error) {
	catalog := &Catalog{}
	prior := map[string]*ServerCatalog{}
	if previous != nil {
		for i := range previous.Servers {
			entry := &previous.Servers[i]
			prior[entry.Server.Name] = entry
		}
	}
	var failures []error
	exposed := map[string]string{}
	for idx := range cfg.Servers {
		// Snapshot identity so later input edits cannot change the cache key.
		server := cfg.Servers[idx]
		s := &server
		tools, err := list(ctx, hc, s.URL)
		if err != nil {
			failures = append(failures, fmt.Errorf("server %q: %w", s.Name, err))
			old := prior[s.Name]
			retained := old != nil && old.Server.URL == s.URL
			logger.Error("server discovery failed", "server", s.Name, "retained", retained, "error", err)
			if !retained {
				continue
			}
			tools = old.Tools
		}
		entry := ServerCatalog{Server: s}
		for toolIdx := range tools {
			tool := tools[toolIdx]
			name := s.Prefix + tool.Name
			if err := validateTool(name, &tool); err != nil {
				logger.Warn("dropping invalid tool", "server", s.Name, "tool", name, "reason", err)
				continue
			}
			if owner, dup := exposed[name]; dup {
				logger.Warn("dropping tool with duplicate exposed name", "server", s.Name, "tool", name, "owner", owner)
				continue
			}
			exposed[name] = s.Name
			entry.Tools = append(entry.Tools, tool)
		}
		logger.Debug("server catalog ready", "server", s.Name, "tools", len(entry.Tools), "retained", err != nil)
		catalog.Servers = append(catalog.Servers, entry)
	}
	return catalog, errors.Join(failures...)
}

// validateTool mirrors mcp_poc's load-time checks (build_catalog_tool).
func validateTool(exposedName string, tool *Tool) error {
	if !routeToken.MatchString(tool.Name) || !routeToken.MatchString(exposedName) {
		return errors.New("name must be 1-255 chars of [A-Za-z0-9_-]")
	}
	var def struct {
		InputSchema json.RawMessage `json:"inputSchema"`
	}
	if err := json.Unmarshal(tool.Definition, &def); err != nil || !isObject(def.InputSchema) {
		return errors.New("inputSchema must be a JSON object")
	}
	return nil
}

func isObject(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var obj map[string]json.RawMessage
	return json.Unmarshal(raw, &obj) == nil && obj != nil
}
