# mcpserver

Synology MCP server for package inspection and local package operations.

It runs in two modes:

- stdio MCP, for local process launch
- `serve`, a network MCP endpoint at `http://<host>:8787/mcp`

## General Use-Case

The typical flow is:
1. Upload the SPK to `/spk-upload`
2. Install the returned server-side temp file path
3. Restart the package or service to activate the new version

## Tools

- `list_packages`
- `package_info`
- `search_journal`
- `read_package_log` (package log by default; `source: "installer"` reads the shared DSM installer log; `source: "messages"` reads system worker errors)
- `inspect_package_path` (bounded directory listings and diagnostic file reads confined to a package area)
- `docker_inspect`
- `docker_compose` (configuration validation, logs, and image pulls for package projects; optional `file: "docker-compose.admin.yaml"` inspects DSM's generated configuration)
- `upload_spk` (upload an SPK and return the server-side temp filename and SHA-256 checksum)
- `install_spk` (normally called with the `upload_spk` result)
- `check_runtime` (service/TCP checks and optional `http: [{"port": 3000, "path": "/api/health"}]` GET probes)
- `service_pid`
- `restart_service`
- `remove_package`

## Configuration

- `MCP_SYNO_PACKAGES_DIR` defaults to `/var/packages`
- `MCP_SYNO_PACKAGE_LOGS_DIR` defaults to `/var/log/packages`; shared installer and system logs are read from its parent directory
- `MCP_SYNO_DOCKER_COMPOSE_BIN` defaults to `/var/packages/ContainerManager/target/usr/bin/docker-compose`
- `MCP_SYNO_SYNOPKG_BIN` defaults to `synopkg`
- `MCP_SYNO_SYNOSYSTEMCTL_BIN` defaults to `synosystemctl`
- `MCP_SYNO_JOURNALCTL_BIN` defaults to `journalctl`
- `MCP_SYNO_JOURNAL_LINES` defaults to `200`
- `MCP_SYNO_DOWNLOAD_TIMEOUT` defaults to `2m`
- `MCP_SYNO_ALLOW_UNINSTALL` defaults to `true`
- `MCP_SYNO_HTTP_BIND` defaults to `127.0.0.1:8787` in `serve` mode
- `MCP_SYNO_HTTP_PATH` defaults to `/mcp`
- `MCP_SYNO_HTTP_TOKEN` enables bearer auth when set

The expected MCP workflow is `upload_spk` followed by `install_spk`: pass the upload result's `tempFile` as `spk_path` and `checksumSha256` as `spk_sha256`. The upload tool is equivalent to POSTing the raw bytes to `/spk-upload`. Bypassing `upload_spk` with a local path, base64 payload, or URL should be checked with the human first. `install_spk` verifies `spk_sha256` before installation.
`service_pid` reports the current PID for a Synology service and can confirm that a previous PID has disappeared after an upgrade.
`restart_service` checks the current service state and restarts the service if it is active, or starts it if it is not.
`search_journal` filters entries in `mcpserver` itself, so `grep` works even when Synology's `journalctl` build lacks `--grep`.

## Actions

### Upload / Send

To send the SPK bytes directly to the server, `POST` or `PUT` the raw file body to:

```bash
curl --data-binary @mcpserver-denverton-7.1.spk http://<host>:8787/spk-upload
```

The response includes a server-side temp file path and a `sha256` checksum. Pass that temp file path to `install_spk` to install the uploaded package.

### Install

the `install_spk` is used to install an SPK at a location local to the MCPServer (and on the MCPServer's host, not necessarily the user/agent's) but this can be used to install a SPK that was just uploaded per "Upload / Send" instructions.

### Activate / Start

After install, use `restart_service` to activate the new package version. That restarts a running service in place or starts it if it is currently stopped.

## Codex

Codex can use the HTTP MCP server at the default URL:

`http://<host>:8787/mcp`

Add it to `~/.codex/config.toml`:

```toml
[mcp_servers.synology]
url = "http://<host>:8787/mcp"
```

Or register it from the Codex CLI:

```bash
codex mcp add synology --url http://<host>:8787/mcp
```

## Metrics

VictoriaMetrics can scrape the Prometheus endpoint at:

`http://<host>:8787/metrics`

It exports basic health and activity metrics such as `mcpserver_up`, `mcpserver_start_time_seconds`, `mcpserver_last_activity_seconds`, `mcpserver_http_requests_total`, `mcpserver_rpc_requests_total`, and `mcpserver_tool_calls_total`.
