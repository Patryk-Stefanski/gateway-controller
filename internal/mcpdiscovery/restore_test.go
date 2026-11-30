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
	"bytes"
	"encoding/json"
	"errors"
	"testing"
)

func TestRestoreRoundTrip(t *testing.T) {
	for _, count := range []int{2, 1, 0} {
		t.Run([]string{"empty", "partial", "complete"}[count], func(t *testing.T) {
			cfg := renderTestConfig(t)
			catalog := renderTestCatalog(cfg)
			catalog.Servers[0].Tools[0].Definition = json.RawMessage(`{"name":"get_weather","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true},"vendor":{"future":[1,"value"]}}`)
			catalog.Servers = catalog.Servers[:count]
			out, err := Render(cfg, catalog, "/rendered")
			if err != nil {
				t.Fatal(err)
			}
			// Reparse persisted source configuration, as a restarted controller does.
			snapshot, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := ParseConfig(snapshot)
			if err != nil {
				t.Fatal(err)
			}
			restored, err := Restore(saved, out.Catalog)
			if err != nil {
				t.Fatal(err)
			}
			again, err := Render(saved, restored, "/rendered")
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(out.Catalog, again.Catalog) || !bytes.Equal(out.Praxis, again.Praxis) {
				t.Fatalf("restore changed rendered output:\n%s\n%s", again.Catalog, again.Praxis)
			}
		})
	}
}

func TestRestoreRetainsOnlyOriginalURL(t *testing.T) {
	cfg := renderTestConfig(t)
	out, err := Render(cfg, renderTestCatalog(cfg), "/rendered")
	if err != nil {
		t.Fatal(err)
	}
	previous, err := Restore(cfg, out.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Servers[0].URL = "https://replacement.example/mcp"
	failure := errors.New("offline")
	next, err := discover(cfg, fakeList(nil, map[string]error{
		cfg.Servers[0].URL: failure,
		cfg.Servers[1].URL: failure,
	}), previous)
	if !errors.Is(err, failure) || len(next.Servers) != 1 || next.Servers[0].Server.Name != "calendar" {
		t.Fatalf("restored catalog reused tools for a replaced URL: catalog=%+v error=%v", next, err)
	}
}

func TestRestoreRejectsMalformedCatalog(t *testing.T) {
	cfg := renderTestConfig(t)
	out, err := Render(cfg, renderTestCatalog(cfg), "/rendered")
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"", "{", "null", "{}", "[]", string(out.Catalog) + "{}"} {
		t.Run(raw, func(t *testing.T) {
			if catalog, err := Restore(cfg, []byte(raw)); err == nil || catalog != nil {
				t.Fatalf("malformed catalog accepted: catalog=%+v error=%v", catalog, err)
			}
		})
	}
	cases := map[string]func(*catalogDoc){
		"protocol":         func(doc *catalogDoc) { doc.ProtocolVersion = "2025-03-26" },
		"missing servers":  func(doc *catalogDoc) { doc.Servers = nil },
		"unknown server":   func(doc *catalogDoc) { doc.Servers[0].Name = "unknown" },
		"duplicate server": func(doc *catalogDoc) { doc.Servers = append(doc.Servers, doc.Servers[0]) },
		"cluster mismatch": func(doc *catalogDoc) { doc.Servers[0].Cluster = "calendar" },
		"path mismatch":    func(doc *catalogDoc) { doc.Servers[0].Path = "/other" },
		"prefix mismatch":  func(doc *catalogDoc) { doc.Servers[0].ToolPrefix = "other_" },
		"missing tools":    func(doc *catalogDoc) { doc.Servers[0].Tools = nil },
		"duplicate tool":   func(doc *catalogDoc) { doc.Servers[0].Tools = append(doc.Servers[0].Tools, doc.Servers[0].Tools[0]) },
		"missing schema":   func(doc *catalogDoc) { doc.Servers[0].Tools[0] = json.RawMessage(`{"name":"get"}`) },
		"null schema": func(doc *catalogDoc) {
			doc.Servers[0].Tools[0] = json.RawMessage(`{"name":"get","inputSchema": null }`)
		},
		"array schema": func(doc *catalogDoc) { doc.Servers[0].Tools[0] = json.RawMessage(`{"name":"get","inputSchema":[]}`) },
		"invalid name": func(doc *catalogDoc) {
			doc.Servers[0].Tools[0] = json.RawMessage(`{"name":"get.weather","inputSchema":{}}`)
		},
		"invalid name type": func(doc *catalogDoc) { doc.Servers[0].Tools[0] = json.RawMessage(`{"name":1,"inputSchema":{}}`) },
		"null tool":         func(doc *catalogDoc) { doc.Servers[0].Tools[0] = json.RawMessage(`null`) },
		"array tool":        func(doc *catalogDoc) { doc.Servers[0].Tools[0] = json.RawMessage(`[]`) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			var doc catalogDoc
			if err := json.Unmarshal(out.Catalog, &doc); err != nil {
				t.Fatal(err)
			}
			mutate(&doc)
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if catalog, err := Restore(cfg, raw); err == nil || catalog != nil {
				t.Fatalf("malformed catalog accepted: catalog=%+v error=%v", catalog, err)
			}
		})
	}
}

func TestRestoreRejectsCrossServerCollision(t *testing.T) {
	cfg := renderTestConfig(t)
	cfg.Servers[1].Prefix = "weather_get_"
	catalog := renderTestCatalog(cfg)
	catalog.Servers[1].Tools = []Tool{tool("weather", objectSchema)}
	out, err := Render(cfg, catalog, "/rendered")
	if err != nil {
		t.Fatal(err)
	}
	if restored, err := Restore(cfg, out.Catalog); err == nil || restored != nil {
		t.Fatalf("duplicate exposed name accepted: catalog=%+v error=%v", restored, err)
	}
}

func TestRestoreRejectsInvalidSource(t *testing.T) {
	cfg := renderTestConfig(t)
	out, err := Render(cfg, renderTestCatalog(cfg), "/rendered")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Servers[0].URL = "https://user:secret@example.com/mcp"
	if catalog, err := Restore(cfg, out.Catalog); err == nil || catalog != nil {
		t.Fatalf("invalid source accepted: catalog=%+v error=%v", catalog, err)
	}
	if catalog, err := Restore(nil, out.Catalog); err == nil || catalog != nil {
		t.Fatalf("missing source accepted: catalog=%+v error=%v", catalog, err)
	}
}
