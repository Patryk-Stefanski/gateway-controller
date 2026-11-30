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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func renderTestConfig(t *testing.T) *Config {
	t.Helper()
	cfg, err := ParseConfig([]byte(`
listener:
  address: 127.0.0.1:8080
policy:
  configPath: /policy/policy.yaml
  allowPrivateIdp: true
allowPrivateEndpoints: true
servers:
- name: weather
  url: https://weather.example:8443/v1/mcp
  prefix: weather_
- name: calendar
  url: http://127.0.0.1:3002/mcp
  prefix: calendar_
`))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func renderTestCatalog(cfg *Config) *Catalog {
	return &Catalog{Servers: []ServerCatalog{
		{Server: &cfg.Servers[0], Tools: []Tool{tool("get_weather", `{"type":"object","required":["city"]}`)}},
		{Server: &cfg.Servers[1]},
	}}
}

func TestRenderCatalog(t *testing.T) {
	cfg := renderTestConfig(t)
	out, err := Render(cfg, renderTestCatalog(cfg), "/rendered")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.CatalogName, catalogPrefix) || !strings.HasSuffix(out.CatalogName, catalogSuffix) {
		t.Fatalf("catalog name = %s", out.CatalogName)
	}

	var doc struct {
		ProtocolVersion string `json:"protocol_version"`
		Servers         []struct {
			Name, Cluster, Path string
			ToolPrefix          string           `json:"tool_prefix"`
			Tools               []map[string]any `json:"tools"`
		} `json:"servers"`
	}
	if err := json.Unmarshal(out.Catalog, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.ProtocolVersion != ProtocolVersion || len(doc.Servers) != 2 {
		t.Fatalf("catalog = %+v", doc)
	}
	weather := doc.Servers[0]
	if weather.Cluster != "weather" || weather.Path != "/v1/mcp" || weather.ToolPrefix != "weather_" {
		t.Fatalf("weather = %+v", weather)
	}
	// the upstream definition is passed through unprefixed; mcp_poc adds the prefix
	if weather.Tools[0]["name"] != "get_weather" || weather.Tools[0]["inputSchema"] == nil {
		t.Fatalf("weather tool = %v", weather.Tools[0])
	}
	if doc.Servers[1].Tools == nil {
		t.Fatal("a server without tools should render an empty list, not null")
	}

	// identical input gives the identical name; different tools give a new one
	again, err := Render(cfg, renderTestCatalog(cfg), "/rendered")
	if err != nil || again.CatalogName != out.CatalogName {
		t.Fatalf("catalog name not stable: %s vs %s (%v)", again.CatalogName, out.CatalogName, err)
	}
	changed := renderTestCatalog(cfg)
	changed.Servers[1].Tools = []Tool{tool("list", objectSchema)}
	next, err := Render(cfg, changed, "/rendered")
	if err != nil || next.CatalogName == out.CatalogName {
		t.Fatalf("new tools should give a new catalog name (%v)", err)
	}
}

func TestRenderChain(t *testing.T) {
	cfg := renderTestConfig(t)
	out, err := Render(cfg, renderTestCatalog(cfg), "/rendered")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(out.Praxis), fileHeader) {
		t.Fatal("missing generated header")
	}

	var got struct {
		Listeners []struct {
			Address string `yaml:"address"`
		} `yaml:"listeners"`
		FilterChains []struct {
			Filters []map[string]any `yaml:"filters"`
		} `yaml:"filter_chains"`
		InsecureOptions map[string]any `yaml:"insecure_options"`
	}
	if err := yaml.Unmarshal(out.Praxis, &got); err != nil {
		t.Fatal(err)
	}
	if got.Listeners[0].Address != "127.0.0.1:8080" {
		t.Fatalf("listener = %+v", got.Listeners[0])
	}
	if len(got.InsecureOptions) != 1 || got.InsecureOptions["allow_private_endpoints"] != true {
		t.Fatalf("insecure_options = %v, want only allow_private_endpoints", got.InsecureOptions)
	}

	filters := got.FilterChains[0].Filters
	order := make([]string, len(filters))
	for i, f := range filters {
		order[i], _ = f["filter"].(string)
		if stage, ok := f["stage"].(string); ok {
			order[i] += "/" + stage
		}
	}
	if want := "mcp_poc/classify,policy,mcp_poc/respond,router,load_balancer"; strings.Join(order, ",") != want {
		t.Fatalf("chain = %v, want %s", order, want)
	}

	catalogPath := "/rendered/" + out.CatalogName
	if filters[0]["catalog_path"] != catalogPath || filters[2]["catalog_path"] != catalogPath {
		t.Fatalf("catalog_path = %v, %v", filters[0]["catalog_path"], filters[2]["catalog_path"])
	}
	policy := filters[1]
	if policy["config_path"] != "/policy/policy.yaml" || policy["allow_private_idp"] != true ||
		policy["require_protocol_metadata"] != true {
		t.Fatalf("policy = %v", policy)
	}

	route := filters[3]["routes"].([]any)[0].(map[string]any)
	if route["cluster"] != "weather" || route["headers"].(map[string]any)[targetHeader] != "weather" {
		t.Fatalf("route = %v", route)
	}

	clusters := filters[4]["clusters"].([]any)
	wc := clusters[0].(map[string]any)
	if wc["endpoints"].([]any)[0] != "weather.example:8443" ||
		wc["tls"].(map[string]any)["sni"] != "weather.example" ||
		wc["http"].(map[string]any)["authority"] != "weather.example:8443" {
		t.Fatalf("weather cluster = %v", wc)
	}
	if trusted := wc["trusted_private_endpoints"].([]any); len(trusted) != 1 || trusted[0] != "weather.example" {
		t.Fatalf("weather trusted_private_endpoints = %v", wc["trusted_private_endpoints"])
	}
	cc := clusters[1].(map[string]any)
	if _, ok := cc["tls"]; ok {
		t.Fatal("plain http cluster should not have tls")
	}
	if _, ok := cc["trusted_private_endpoints"]; ok {
		t.Fatal("ip literal endpoint is covered by allow_private_endpoints and should not be listed")
	}
}

func TestWriteOutputReplacesCatalog(t *testing.T) {
	dir := t.TempDir()
	praxis := filepath.Join(dir, "praxis.yaml")
	write := func(name string) bool {
		t.Helper()
		changed, err := WriteOutput(praxis, &Output{CatalogName: name, Catalog: []byte(name), Praxis: []byte("ref: " + name)})
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}

	if !write("catalog-aaa.json") || write("catalog-aaa.json") {
		t.Fatal("first write should change praxis.yaml, an identical one should not")
	}
	if !write("catalog-bbb.json") {
		t.Fatal("a new catalog should change praxis.yaml")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := make([]string, 0, len(entries))
	for _, e := range entries {
		files = append(files, e.Name())
	}
	if strings.Join(files, ",") != "catalog-bbb.json,praxis.yaml" {
		t.Fatalf("files = %v, want the stale catalog removed", files)
	}
}

func TestWriteIfChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "praxis.yaml")
	for attempt, want := range []bool{true, false} {
		changed, err := WriteIfChanged(path, []byte("a: 1\n"))
		if err != nil {
			t.Fatal(err)
		}
		if changed != want {
			t.Fatalf("write %d changed = %v, want %v", attempt, changed, want)
		}
	}
	changed, err := WriteIfChanged(path, []byte("a: 2\n"))
	if err != nil || !changed {
		t.Fatalf("changed content should be written: changed=%v err=%v", changed, err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("temp files left behind: %d entries", len(entries))
	}
}

func TestRenderEmptyCatalog(t *testing.T) {
	cfg, err := ParseConfig([]byte("policy:\n  configPath: p.yaml\nservers: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := Render(cfg, &Catalog{}, "/rendered")
	if err != nil {
		t.Fatal(err)
	}
	var doc catalogDoc
	if err := json.Unmarshal(out.Catalog, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Servers == nil || len(doc.Servers) != 0 {
		t.Fatalf("empty catalog = %s", out.Catalog)
	}
	var chain struct {
		FilterChains []struct {
			Filters []struct {
				Filter   string          `yaml:"filter"`
				Routes   []routerRoute   `yaml:"routes"`
				Clusters []praxisCluster `yaml:"clusters"`
			} `yaml:"filters"`
		} `yaml:"filter_chains"`
	}
	if err := yaml.Unmarshal(out.Praxis, &chain); err != nil {
		t.Fatal(err)
	}
	filters := chain.FilterChains[0].Filters
	if filters[3].Filter != "router" || filters[3].Routes == nil || len(filters[3].Routes) != 0 ||
		filters[4].Filter != "load_balancer" || filters[4].Clusters == nil || len(filters[4].Clusters) != 0 {
		t.Fatalf("empty configuration still routes to upstreams: %s", out.Praxis)
	}
}
