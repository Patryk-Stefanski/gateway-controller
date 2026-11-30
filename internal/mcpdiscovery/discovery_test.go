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
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// fakeList returns canned tools per server URL.
func fakeList(tools map[string][]Tool, errs map[string]error) ListFunc {
	return func(_ context.Context, _ *http.Client, url string) ([]Tool, error) {
		if err := errs[url]; err != nil {
			return nil, err
		}
		return tools[url], nil
	}
}

func testConfig(t *testing.T) *Config {
	t.Helper()
	cfg, err := ParseConfig([]byte(`
policy:
  configPath: policy.yaml
servers:
- name: weather
  url: http://weather.local/mcp
  prefix: w_
- name: calendar
  url: http://calendar.local/mcp
  prefix: c_
`))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func discover(cfg *Config, list ListFunc, previous *Catalog) (*Catalog, error) {
	return Discover(context.Background(), cfg, list, http.DefaultClient, slog.New(slog.NewTextHandler(io.Discard, nil)), previous)
}

// tool builds a tools/list entry with the given name and optional inputSchema.
func tool(name, schema string) Tool {
	def := `{"name":` + strconv.Quote(name)
	if schema != "" {
		def += `,"inputSchema":` + schema
	}
	return Tool{Name: name, Definition: json.RawMessage(def + "}")}
}

const objectSchema = `{"type":"object"}`

func TestDiscoverDropsInvalidTools(t *testing.T) {
	catalog, err := discover(testConfig(t), fakeList(map[string][]Tool{
		"http://weather.local/mcp": {
			tool("ok", `{"type":"object","properties":{"city":{"type":"string"}}}`),
			tool("no_schema", ""),
			tool("null_schema", "null"),
			tool("array_schema", `[1]`),
			tool("dotted.name", objectSchema),
			tool("bad name", objectSchema),
		},
	}, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(catalog.Servers[0].Tools); got != "ok" {
		t.Fatalf("weather tools = %s", got)
	}
}

func TestDiscoverDropsDuplicateExposedNames(t *testing.T) {
	cfg := testConfig(t)
	cfg.Servers[1].Prefix = "w_"
	catalog, err := discover(cfg, fakeList(map[string][]Tool{
		"http://weather.local/mcp":  {tool("get", objectSchema)},
		"http://calendar.local/mcp": {tool("get", objectSchema), tool("list", objectSchema)},
	}, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(catalog.Servers[1].Tools); got != "list" {
		t.Fatalf("calendar tools = %s, want the duplicate dropped", got)
	}
}

func TestDiscoverLeavesOutFailedServer(t *testing.T) {
	failure := errors.New("connection refused")
	catalog, err := discover(testConfig(t), fakeList(
		map[string][]Tool{"http://weather.local/mcp": {tool("get", objectSchema)}},
		map[string]error{"http://calendar.local/mcp": failure},
	), nil)
	if !errors.Is(err, failure) {
		t.Fatalf("error = %v, want discovery failure", err)
	}
	if len(catalog.Servers) != 1 || catalog.Servers[0].Server.Name != "weather" {
		t.Fatalf("servers = %d", len(catalog.Servers))
	}
}

func TestDiscoverRetainsPartialFailureAndRecovers(t *testing.T) {
	cfg := testConfig(t)
	weatherURL, calendarURL := cfg.Servers[0].URL, cfg.Servers[1].URL
	initial, err := discover(cfg, fakeList(map[string][]Tool{
		weatherURL:  {tool("old_weather", objectSchema)},
		calendarURL: {tool("old_calendar", objectSchema)},
	}, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("offline")
	partial, err := discover(cfg, fakeList(map[string][]Tool{
		weatherURL: {tool("new_weather", objectSchema)},
	}, map[string]error{calendarURL: failure}), initial)
	if !errors.Is(err, failure) {
		t.Fatalf("error = %v, want discovery failure", err)
	}
	if len(partial.Servers) != 2 || names(partial.Servers[0].Tools) != "new_weather" ||
		names(partial.Servers[1].Tools) != "old_calendar" {
		t.Fatalf("partial catalog = %+v", partial.Servers)
	}
	recovered, err := discover(cfg, fakeList(map[string][]Tool{
		weatherURL:  {tool("new_weather", objectSchema)},
		calendarURL: {tool("recovered_calendar", objectSchema)},
	}, nil), partial)
	if err != nil {
		t.Fatal(err)
	}
	if len(recovered.Servers) != 2 || names(recovered.Servers[1].Tools) != "recovered_calendar" {
		t.Fatalf("recovered catalog = %+v", recovered.Servers)
	}
	if names(initial.Servers[0].Tools) != "old_weather" || names(partial.Servers[1].Tools) != "old_calendar" {
		t.Fatal("a later pass mutated an earlier catalog")
	}
}

func TestDiscoverRetainsOnlyMatchingIdentity(t *testing.T) {
	for _, change := range []string{"url", "name"} {
		t.Run(change, func(t *testing.T) {
			cfg := testConfig(t)
			previous, err := discover(cfg, fakeList(map[string][]Tool{
				cfg.Servers[0].URL: {tool("get", objectSchema)},
			}, nil), nil)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Servers = cfg.Servers[:1]
			if change == "url" {
				cfg.Servers[0].URL = "http://replacement.local/mcp"
			} else {
				cfg.Servers[0].Name = "replacement"
			}
			failure := errors.New("offline")
			next, err := discover(cfg, fakeList(nil, map[string]error{cfg.Servers[0].URL: failure}), previous)
			if !errors.Is(err, failure) || len(next.Servers) != 0 {
				t.Fatalf("replacement inherited old tools: catalog=%+v error=%v", next, err)
			}
		})
	}
}

func TestDiscoverRevalidatesRetainedTools(t *testing.T) {
	cfg := testConfig(t)
	weatherURL, calendarURL := cfg.Servers[0].URL, cfg.Servers[1].URL
	previous, err := discover(cfg, fakeList(map[string][]Tool{
		weatherURL:  {tool("x_get", objectSchema)},
		calendarURL: {tool("get", objectSchema), tool("list", objectSchema)},
	}, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Distinct prefixes can still produce the same exposed name.
	cfg.Servers[1].Prefix = "w_x_"
	failure := errors.New("offline")
	errs := map[string]error{weatherURL: failure, calendarURL: failure}
	next, err := discover(cfg, fakeList(nil, errs), previous)
	if !errors.Is(err, failure) || len(next.Servers) != 2 {
		t.Fatalf("catalog = %+v, error = %v", next, err)
	}
	if names(next.Servers[0].Tools) != "x_get" || names(next.Servers[1].Tools) != "list" ||
		next.Servers[1].Server.Prefix != "w_x_" {
		t.Fatalf("retained tools did not use first-wins current prefixes: %+v", next.Servers)
	}
	cfg.Servers[1].Prefix = strings.Repeat("c", 255)
	next, err = discover(cfg, fakeList(nil, errs), previous)
	if !errors.Is(err, failure) || len(next.Servers) != 2 || len(next.Servers[1].Tools) != 0 {
		t.Fatalf("overlong retained names were exposed: catalog=%+v error=%v", next, err)
	}
}

func TestDiscoverRemovesAbsentServers(t *testing.T) {
	cfg := testConfig(t)
	previous, err := discover(cfg, fakeList(map[string][]Tool{
		cfg.Servers[0].URL: {tool("get", objectSchema)},
		cfg.Servers[1].URL: {tool("list", objectSchema)},
	}, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Servers = cfg.Servers[1:]
	failure := errors.New("offline")
	next, err := discover(cfg, fakeList(nil, map[string]error{cfg.Servers[0].URL: failure}), previous)
	if !errors.Is(err, failure) || len(next.Servers) != 1 || next.Servers[0].Server.Name != "calendar" {
		t.Fatalf("removed server retained: catalog=%+v error=%v", next, err)
	}
	cfg, err = ParseConfig([]byte("policy:\n  configPath: p.yaml\nservers: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	empty, err := discover(cfg, func(context.Context, *http.Client, string) ([]Tool, error) {
		t.Fatal("empty configuration must not query an upstream")
		return nil, nil
	}, next)
	if err != nil || len(empty.Servers) != 0 {
		t.Fatalf("empty configuration retained servers: catalog=%+v error=%v", empty, err)
	}
}

func TestDiscoverJoinsFailures(t *testing.T) {
	cfg := testConfig(t)
	first, second := errors.New("first"), errors.New("second")
	catalog, err := discover(cfg, fakeList(nil, map[string]error{
		cfg.Servers[0].URL: first,
		cfg.Servers[1].URL: second,
	}), nil)
	if !errors.Is(err, first) || !errors.Is(err, second) || len(catalog.Servers) != 0 {
		t.Fatalf("catalog=%+v error=%v, want both failures and no servers", catalog, err)
	}
}

func TestParseConfigValidation(t *testing.T) {
	const ok = "policy:\n  configPath: p.yaml\n"
	cases := map[string]string{
		"missing servers": ok,
		"null servers":    ok + "servers: null\n",
		"no policy":       "servers:\n- name: a\n  url: http://a/mcp\n  prefix: a_\n",
		"bad name":        ok + "servers:\n- name: Bad_Name\n  url: http://a/mcp\n  prefix: a_\n",
		"no prefix":       ok + "servers:\n- name: a\n  url: http://a/mcp\n",
		"dotted prefix":   ok + "servers:\n- name: a\n  url: http://a/mcp\n  prefix: a.\n",
		"duplicate name":  ok + "servers:\n- name: a\n  url: http://a/mcp\n  prefix: x_\n- name: a\n  url: http://b/mcp\n  prefix: y_\n",
		"same prefix":     ok + "servers:\n- name: a\n  url: http://a/mcp\n  prefix: x_\n- name: b\n  url: http://b/mcp\n  prefix: x_\n",
		"bad scheme":      ok + "servers:\n- name: a\n  url: ftp://a/mcp\n  prefix: a_\n",
		"unknown field":   ok + "servers:\n- name: a\n  url: http://a/mcp\n  prefix: a_\n  token: x\n",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseConfig([]byte(raw)); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestParseConfigRejectsSensitiveURLsWithoutEchoing(t *testing.T) {
	for _, url := range []string{
		"https://user:secret@example.com/mcp",
		"https://example.com/mcp?token=secret",
		"https://example.com/mcp#secret",
		"https://user:secret@example.com/%zz",
	} {
		t.Run(url, func(t *testing.T) {
			raw := "policy:\n  configPath: p.yaml\nservers:\n- name: a\n  prefix: a_\n  url: " + url + "\n"
			_, err := ParseConfig([]byte(raw))
			if err == nil {
				t.Fatal("sensitive URL accepted")
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("config error leaked a secret: %v", err)
			}
		})
	}
}

func TestParseConfigDefaults(t *testing.T) {
	cfg, err := ParseConfig([]byte("policy:\n  configPath: p.yaml\nservers:\n- name: a\n  url: https://a.example/mcp\n  prefix: a_\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listener.Address != defaultListenAddress || cfg.Listener.Path != defaultPath {
		t.Fatalf("listener = %+v", cfg.Listener)
	}
	if got := cfg.Servers[0].endpoint(); got != "a.example:443" {
		t.Fatalf("endpoint = %s", got)
	}
}
