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

## Operational note: DSM boot services

Incident record (2026-12-20): do not force `DBUS_SYSTEM_BUS_ADDRESS` or
`DBUS_SESSION_BUS_ADDRESS` when invoking `synosystemctl` from package lifecycle
scripts. Those overrides were present in the original VictoriaMetrics
implementation (`f0eea61`, 2026-10-04) and were incorrectly treated as a fix.
On DSM boot, the observed evidence was:

- `Failed to start pkg-victoriametrics-victoria-metrics.service: Access denied`
- `Failed to put env by pam_systemd` for `sc-victoriametrics`
- the package wrapper retried 60 times and ended with `start_failed`

The VictoriaMetrics process never reached `ExecStart`. The correction is to let
`synosystemctl` inherit DSM's native environment; the DBus overrides were removed
from the lifecycle scripts in the current worktree. Do not re-add them without
new DSM evidence that contradicts this incident record.

When diagnosing an autostart failure, inspect the package's `start-stop-status`
script, PID file, and package log. SynoCommunity's working DSM 7.1 packages
(Aria2, Transmission, Syncthing, rclone, and Mosquitto, inspected 2026-12-20)
use this ordinary package lifecycle and do not ship `conf/systemd` units.
mcpserver follows that same model; its package privilege configuration runs the
script as `sc-mcpserver` and the server writes `mcpserver.pid` and
`mcpserver.log` under `SYNOPKG_PKGVAR`.

## Incident record: MCP package installs and privilege regression

2026-12-20: MCP package installation through the upload endpoint worked
repeatedly while the running MCP daemon was launched by its systemd unit as
root. I replaced that unit with the ordinary package lifecycle, which caused
the daemon to run as `sc-mcpserver`. After that change, `synopkg install`
invoked through MCP failed with DSM's misleading code 263 (`failed to sort
spks`). This was not evidence that the upload endpoint suddenly stopped
working, and it was not a same-version-only problem: new VictoriaMetrics
installs failed too. The failed install attempts did not replace or stop the
running packages.

The VictoriaMetrics SPK also had a separate packaging defect: its
`conf/resource` referenced `conf/victoriametrics.sc` while the file was omitted
from the outer SPK. That was repaired and tested, but it did not by itself
solve the privileged `synopkg` invocation problem. The last verified
VictoriaMetrics artifact was `1.158.0-10`, SHA-256
`766280a5865d7e551f96ce36644d5b777700243b9a33c05badf233f8bdb2f81a`; DSM
rejected it before installation. VictoriaMetrics therefore remains at the
previous installed version until manual DSM installation or an explicitly
authorized, safe privilege design is provided.

Do not claim that the upload path is broken based on code 263, do not keep
retrying the same SPK, and do not restore a persistent root-running third-party
SPK as a workaround. For the current state, use DSM Package Center's Manual
Install and verify the checksum before proceeding.

### Why the MCP server must not be a persistent root SPK

The MCP server exposes network-controlled operations including package install,
uninstall, lifecycle control, filesystem inspection, Docker inspection, and
system journal access. Running the long-lived HTTP daemon as root would turn
any MCP authentication, authorization, parser, dependency, or command-execution
mistake into unrestricted NAS control. It would also make a network-facing
service unnecessarily responsible for privileged operations it does not need
merely to answer health and inspection requests.

The safe design is to keep the daemon package-scoped and unprivileged, and to
put any narrowly required privileged action behind an explicit DSM-controlled
boundary with constrained arguments, auditability, and independent lifecycle
permissions. Do not solve package installs, removals, or journal inspection by
making the entire MCP daemon root. Package installation and removal should be
performed through DSM's authorized package-management path; journal access
should use the minimum read capability needed for diagnostics.

An unprivileged MCP daemon cannot reliably execute `synopkg install`,
`synopkg uninstall`, or other privileged package operations. DSM may report a
misleading generic failure such as code 263 rather than a clear permission
error. Therefore the MCP tools must not promise independent package
installation/removal until a separate, narrowly scoped privileged helper is
designed and authorized. Manual DSM Package Center installation is the current
safe procedure.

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
