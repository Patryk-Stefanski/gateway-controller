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
	"encoding/json"
	"errors"
	"fmt"
)

// Restore reconstructs a previous catalog using the saved source configuration
// that was rendered with it. Tool definitions remain raw JSON, including unknown
// fields. Malformed or inconsistent state is rejected rather than partially used.
func Restore(cfg *Config, rawCatalog []byte) (*Catalog, error) {
	if cfg == nil {
		return nil, errors.New("restore catalog: source configuration is required")
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("restore catalog source configuration: %w", err)
	}
	var doc catalogDoc
	if err := json.Unmarshal(rawCatalog, &doc); err != nil {
		return nil, fmt.Errorf("restore catalog: %w", err)
	}
	if doc.ProtocolVersion != ProtocolVersion {
		return nil, errors.New("restore catalog: unsupported protocol version")
	}
	if doc.Servers == nil {
		return nil, errors.New("restore catalog: servers must be an array")
	}
	sources := make(map[string]*ServerConfig, len(cfg.Servers))
	for i := range cfg.Servers {
		sources[cfg.Servers[i].Name] = &cfg.Servers[i]
	}
	restored := make(map[string]ServerCatalog, len(doc.Servers))
	exposed := map[string]struct{}{}
	for _, saved := range doc.Servers {
		source, ok := sources[saved.Name]
		if !ok {
			return nil, errors.New("restore catalog: server is absent from source configuration")
		}
		if _, duplicate := restored[saved.Name]; duplicate {
			return nil, fmt.Errorf("restore catalog: duplicate server %q", saved.Name)
		}
		if saved.Cluster != source.Name || saved.Path != source.path() || saved.ToolPrefix != source.Prefix {
			return nil, fmt.Errorf("restore catalog: server %q does not match source configuration", saved.Name)
		}
		if saved.Tools == nil {
			return nil, fmt.Errorf("restore catalog: server %q tools must be an array", saved.Name)
		}
		server := *source
		entry := ServerCatalog{Server: &server, Tools: make([]Tool, 0, len(saved.Tools))}
		for _, raw := range saved.Tools {
			var named struct {
				Name string `json:"name"`
			}
			if err := json.Unmarshal(raw, &named); err != nil {
				return nil, fmt.Errorf("restore catalog: server %q tool: %w", saved.Name, err)
			}
			tool := Tool{Name: named.Name, Definition: raw}
			name := server.Prefix + tool.Name
			if err := validateTool(name, &tool); err != nil {
				return nil, fmt.Errorf("restore catalog: server %q tool: %w", saved.Name, err)
			}
			if _, duplicate := exposed[name]; duplicate {
				return nil, fmt.Errorf("restore catalog: duplicate exposed tool in server %q", saved.Name)
			}
			exposed[name] = struct{}{}
			entry.Tools = append(entry.Tools, tool)
		}
		restored[saved.Name] = entry
	}
	catalog := &Catalog{Servers: make([]ServerCatalog, 0, len(restored))}
	for i := range cfg.Servers {
		if entry, ok := restored[cfg.Servers[i].Name]; ok {
			catalog.Servers = append(catalog.Servers, entry)
		}
	}
	return catalog, nil
}
