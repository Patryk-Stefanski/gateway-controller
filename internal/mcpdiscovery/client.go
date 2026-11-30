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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ProtocolVersion is the only MCP protocol version this service speaks.
const ProtocolVersion = "2026-07-28"

// Tool is an upstream tool as returned by tools/list. The mcp_poc catalog
// takes the whole definition, so it is kept verbatim.
type Tool struct {
	Name       string
	Definition json.RawMessage
}

var listToolsBody = []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{` +
	`"io.modelcontextprotocol/protocolVersion":"` + ProtocolVersion + `",` +
	`"io.modelcontextprotocol/clientInfo":{"name":"praxis-mcp-discovery","version":"poc"},` +
	`"io.modelcontextprotocol/clientCapabilities":{}}}}`)

// ListTools sends one stateless tools/list request. Pagination is not handled.
func ListTools(ctx context.Context, hc *http.Client, url string) (tools []Tool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(listToolsBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", ProtocolVersion)
	req.Header.Set("Mcp-Method", "tools/list")

	// a registered endpoint must not redirect discovery to an unconfigured origin.
	client := *hc
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tools/list request: %w", err)
	}
	defer func() {
		if cerr := res.Body.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tools/list: unexpected status %d", res.StatusCode)
	}
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, fmt.Errorf("tools/list read: %w", err)
	}
	// streamable http may answer as SSE; the response is the first data line
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		raw = firstSSEData(raw)
	}

	var rpc struct {
		Result *struct {
			Tools []json.RawMessage `json:"tools"`
		} `json:"result"`
		Error *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &rpc); err != nil {
		return nil, fmt.Errorf("tools/list decode: %w", err)
	}
	if rpc.Error != nil {
		return nil, fmt.Errorf("tools/list rpc error %d", rpc.Error.Code)
	}
	if rpc.Result == nil {
		return nil, errors.New("tools/list: response has no result")
	}
	if rpc.Result.Tools == nil {
		return nil, errors.New("tools/list: result must contain a tools array")
	}
	tools = make([]Tool, 0, len(rpc.Result.Tools))
	for _, def := range rpc.Result.Tools {
		var named struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(def, &named); err != nil {
			named.Name = "" // malformed entry, dropped by validation
		}
		tools = append(tools, Tool{Name: named.Name, Definition: def})
	}
	return tools, nil
}

func firstSSEData(raw []byte) []byte {
	for line := range strings.SplitSeq(string(raw), "\n") {
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			return []byte(strings.TrimSpace(data))
		}
	}
	return nil
}
