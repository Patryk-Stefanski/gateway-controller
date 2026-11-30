#!/usr/bin/env bash
# Minimal MCP 2026-07-28 stateless client for the POC.
# usage: [TOKEN=<jwt>] mcp.sh <method> [tool-name] [arguments-json]
#   mcp.sh tools/list
#   mcp.sh tools/call alpha_hello_world '{"name":"Ada"}'
# TOKEN, when set, is sent as a bearer token for the policy filter.
set -euo pipefail

method=$1
name=${2:-}
args=${3:-"{}"}
gateway=${GW:-http://127.0.0.1:8080/mcp}

meta='"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28",'
meta+='"io.modelcontextprotocol/clientInfo":{"name":"mcp.sh","version":"0"},'
meta+='"io.modelcontextprotocol/clientCapabilities":{}}'

headers=(
  -H 'Content-Type: application/json'
  -H 'Accept: application/json, text/event-stream'
  -H 'MCP-Protocol-Version: 2026-07-28'
  -H "Mcp-Method: ${method}"
)
if [[ -n "${TOKEN:-}" ]]; then
  headers+=(-H "Authorization: Bearer ${TOKEN}")
fi
if [[ -n "${name}" ]]; then
  params="{\"name\":\"${name}\",\"arguments\":${args},${meta}}"
  headers+=(-H "Mcp-Name: ${name}")
else
  params="{${meta}}"
fi

curl -sS -X POST "${gateway}" "${headers[@]}" \
  -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"${method}\",\"params\":${params}}"
echo
