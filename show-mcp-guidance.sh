#!/bin/sh
set -eu

endpoint=${1:-http://soko.fern:8787/mcp}

if command -v jq >/dev/null 2>&1; then
    echo "--- initialize instructions ---"
    curl -fsS \
        -H 'Content-Type: application/json' \
        -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}' \
        "$endpoint" | jq -r '.result.instructions'

    echo
    echo "--- upload_spk and install_spk descriptions ---"
    curl -fsS \
        -H 'Content-Type: application/json' \
        -d '{"jsonrpc":"2.0","id":2,"method":"tools/list"}' \
        "$endpoint" | jq -r '.result.tools[] | select(.name == "upload_spk" or .name == "install_spk") | "\(.name):\n\(.description)\n"'
else
    echo "jq is not installed; showing raw MCP responses."
    curl -fsS \
        -H 'Content-Type: application/json' \
        -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}' \
        "$endpoint"
    echo
    curl -fsS \
        -H 'Content-Type: application/json' \
        -d '{"jsonrpc":"2.0","id":2,"method":"tools/list"}' \
        "$endpoint"
fi
