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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const toolsResult = `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"a","inputSchema":{"type":"object"}},{"name":"b"}]}}`

func serve(t *testing.T, contentType, body string, gotHdr *http.Header) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if gotHdr != nil {
			*gotHdr = r.Header.Clone()
		}
		rw.Header().Set("Content-Type", contentType)
		if _, err := rw.Write([]byte(body)); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestListToolsJSON(t *testing.T) {
	var hdr http.Header
	srv := serve(t, "application/json", toolsResult, &hdr)
	tools, err := ListTools(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(tools); got != "a,b" {
		t.Fatalf("tools = %s", got)
	}
	if hdr.Get("MCP-Protocol-Version") != ProtocolVersion || hdr.Get("Mcp-Method") != "tools/list" {
		t.Fatalf("missing 2026 headers: %v", hdr)
	}
}

func TestListToolsSSE(t *testing.T) {
	srv := serve(t, "text/event-stream", "event: message\ndata: "+toolsResult+"\n\n", nil)
	tools, err := ListTools(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(tools); got != "a,b" {
		t.Fatalf("tools = %s", got)
	}
}

func TestListToolsErrors(t *testing.T) {
	rpcErr := `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"sensitive upstream response"}}`
	srv := serve(t, "application/json", rpcErr, nil)
	_, err := ListTools(context.Background(), srv.Client(), srv.URL)
	if err == nil || !strings.Contains(err.Error(), "rpc error -32601") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "sensitive upstream response") {
		t.Fatal("RPC error leaked the upstream response")
	}

	failing := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(failing.Close)
	_, err = ListTools(context.Background(), failing.Client(), failing.URL)
	if err == nil || !strings.Contains(err.Error(), "unexpected status 401") {
		t.Fatalf("err = %v", err)
	}
}

func TestListToolsRejectsRedirects(t *testing.T) {
	var requests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		if _, err := rw.Write([]byte(toolsResult)); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	t.Cleanup(target.Close)
	source := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		http.Redirect(rw, req, target.URL+"?token=private-token", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(source.Close)
	_, err := ListTools(t.Context(), source.Client(), source.URL)
	if err == nil {
		t.Error("redirected discovery unexpectedly succeeded")
	} else if strings.Contains(err.Error(), "private-token") {
		t.Error("redirect target leaked into the error")
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("unconfigured endpoint received %d requests", got)
	}
}

func TestListToolsRequiresToolsArray(t *testing.T) {
	for _, result := range []string{`{}`, `{"tools":null}`} {
		t.Run(result, func(t *testing.T) {
			srv := serve(t, "application/json", `{"jsonrpc":"2.0","id":1,"result":`+result+`}`, nil)
			if _, err := ListTools(t.Context(), srv.Client(), srv.URL); err == nil {
				t.Fatal("malformed result accepted as an empty catalog")
			}
		})
	}
	srv := serve(t, "application/json", `{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`, nil)
	tools, err := ListTools(t.Context(), srv.Client(), srv.URL)
	if err != nil || len(tools) != 0 {
		t.Fatalf("valid empty catalog: tools=%v error=%v", tools, err)
	}
}

func names(tools []Tool) string {
	out := make([]string, len(tools))
	for idx := range tools {
		out[idx] = tools[idx].Name
	}
	return strings.Join(out, ",")
}
