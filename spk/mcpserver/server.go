package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	serverName     = "synology-mcpserver"
	serverVersion  = "0.2.0"
	defaultPkgDir  = "/var/packages"
	defaultMaxLogs = 200
)

var supportedVersions = []string{
	"2026-07-28",
	"2025-11-25",
	"2025-06-18",
	"2025-03-26",
	"2024-11-05",
}

type config struct {
	PackagesDir      string
	PackageLogsDir   string
	DockerComposeBin string
	SynopkgBin       string
	SynosystemctlBin string
	JournalctlBin    string
	MaxJournalLen    int
	DownloadLimit    time.Duration
	AllowUninstall   bool
}

func defaultConfig() config {
	return config{
		PackagesDir:      envOrDefault("MCP_SYNO_PACKAGES_DIR", defaultPkgDir),
		PackageLogsDir:   envOrDefault("MCP_SYNO_PACKAGE_LOGS_DIR", "/var/log/packages"),
		DockerComposeBin: envOrDefault("MCP_SYNO_DOCKER_COMPOSE_BIN", "/var/packages/ContainerManager/target/usr/bin/docker-compose"),
		SynopkgBin:       envOrDefault("MCP_SYNO_SYNOPKG_BIN", "synopkg"),
		SynosystemctlBin: envOrDefault("MCP_SYNO_SYNOSYSTEMCTL_BIN", "synosystemctl"),
		JournalctlBin:    envOrDefault("MCP_SYNO_JOURNALCTL_BIN", "journalctl"),
		MaxJournalLen:    envIntOrDefault("MCP_SYNO_JOURNAL_LINES", defaultMaxLogs),
		DownloadLimit:    envDurationOrDefault("MCP_SYNO_DOWNLOAD_TIMEOUT", 2*time.Minute),
		AllowUninstall:   envBoolOrDefault("MCP_SYNO_ALLOW_UNINSTALL", true),
	}
}

type server struct {
	cfg     config
	metrics *metricsCollector
	mu      sync.Mutex
	enc     *json.Encoder
	out     io.Writer
}

func newServer(cfg config) *server {
	return &server{cfg: cfg, metrics: newMetricsCollector()}
}

func (s *server) Run(ctx context.Context, in io.Reader, out io.Writer, errOut io.Writer) error {
	s.out = out
	s.enc = json.NewEncoder(out)
	s.enc.SetEscapeHTML(false)

	dec := json.NewDecoder(bufio.NewReader(in))
	dec.UseNumber()

	for {
		var req rpcRequest
		if err := dec.Decode(&req); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}

		if req.Method == "" {
			continue
		}

		if len(req.ID) == 0 {
			continue
		}

		resp := s.handle(ctx, req)
		s.mu.Lock()
		err := s.enc.Encode(resp)
		s.mu.Unlock()
		if err != nil {
			return err
		}
	}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type implementation struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

type discoverResult struct {
	ResultType        string         `json:"resultType"`
	SupportedVersions []string       `json:"supportedVersions"`
	Capabilities      serverCaps     `json:"capabilities"`
	ServerInfo        implementation `json:"serverInfo"`
	Instructions      string         `json:"instructions,omitempty"`
}

type initializeResult struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    serverCaps     `json:"capabilities"`
	ServerInfo      implementation `json:"serverInfo"`
	Instructions    string         `json:"instructions,omitempty"`
}

type serverCaps struct {
	Tools *toolCaps `json:"tools,omitempty"`
}

type toolCaps struct {
	ListChanged bool `json:"listChanged,omitempty"`
}

type listToolsResult struct {
	Tools []tool `json:"tools"`
}

type tool struct {
	Name         string           `json:"name"`
	Title        string           `json:"title,omitempty"`
	Description  string           `json:"description,omitempty"`
	InputSchema  map[string]any   `json:"inputSchema"`
	OutputSchema map[string]any   `json:"outputSchema,omitempty"`
	Annotations  *toolAnnotations `json:"annotations,omitempty"`
}

type toolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    bool   `json:"readOnlyHint,omitempty"`
	DestructiveHint bool   `json:"destructiveHint,omitempty"`
	IdempotentHint  bool   `json:"idempotentHint,omitempty"`
	OpenWorldHint   bool   `json:"openWorldHint,omitempty"`
}

type callToolResult struct {
	Content           []content `json:"content"`
	StructuredContent any       `json:"structuredContent,omitempty"`
	IsError           bool      `json:"isError,omitempty"`
}

type content struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type packageInfo struct {
	Name         string            `json:"name"`
	DisplayName  string            `json:"displayName,omitempty"`
	Version      string            `json:"version,omitempty"`
	Description  string            `json:"description,omitempty"`
	InstallPath  string            `json:"installPath,omitempty"`
	CanUninstall bool              `json:"canUninstall"`
	Info         map[string]string `json:"info"`
}

type packageListResult struct {
	Packages []packageInfo `json:"packages"`
}

type dataStoreResource struct {
	Path      string `json:"path"`
	Exists    bool   `json:"exists"`
	Type      string `json:"type,omitempty"`
	Mode      string `json:"mode,omitempty"`
	SizeBytes int64  `json:"sizeBytes,omitempty"`
	Error     string `json:"error,omitempty"`
}

type dataStoreFilesystem struct {
	TotalBytes     uint64 `json:"totalBytes"`
	FreeBytes      uint64 `json:"freeBytes"`
	AvailableBytes uint64 `json:"availableBytes"`
}

type dataStoreResult struct {
	Package         string               `json:"package"`
	Root            string               `json:"root"`
	Healthy         bool                 `json:"healthy"`
	Resources       []dataStoreResource  `json:"resources"`
	Filesystem      *dataStoreFilesystem `json:"filesystem,omitempty"`
	FilesystemError string               `json:"filesystemError,omitempty"`
}

type dataStoreRepairResult struct {
	Package    string          `json:"package"`
	Created    []string        `json:"created"`
	Inspection dataStoreResult `json:"inspection"`
}

type journalSearchResult struct {
	Entries []map[string]any `json:"entries"`
	Count   int              `json:"count"`
}

type serviceHealthResult struct {
	Name         string        `json:"name"`
	Healthy      bool          `json:"healthy"`
	ActiveStatus string        `json:"activeStatus,omitempty"`
	Command      commandResult `json:"command"`
}

type servicePidResult struct {
	Service          string        `json:"service"`
	Healthy          bool          `json:"healthy"`
	ActiveStatus     string        `json:"activeStatus,omitempty"`
	Pid              int           `json:"pid,omitempty"`
	PreviousPid      int           `json:"previousPid,omitempty"`
	PreviousPidAlive bool          `json:"previousPidAlive,omitempty"`
	Command          commandResult `json:"command"`
}

type serviceRestartResult struct {
	Service       string        `json:"service"`
	Action        string        `json:"action"`
	ActiveStatus  string        `json:"activeStatus,omitempty"`
	StatusCommand commandResult `json:"statusCommand"`
	Command       commandResult `json:"command"`
}

type portHealthResult struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	Address string `json:"address"`
	Healthy bool   `json:"healthy"`
	Error   string `json:"error,omitempty"`
}

type runtimeHealthResult struct {
	Host     string                `json:"host"`
	Healthy  bool                  `json:"healthy"`
	Services []serviceHealthResult `json:"services"`
	Ports    []portHealthResult    `json:"ports"`
	HTTP     []httpHealthResult    `json:"http,omitempty"`
}

type httpProbe struct {
	Port int    `json:"port"`
	Path string `json:"path"`
}

type httpHealthResult struct {
	URL     string `json:"url"`
	Healthy bool   `json:"healthy"`
	Status  int    `json:"status,omitempty"`
	Body    string `json:"body,omitempty"`
	Error   string `json:"error,omitempty"`
}

type commandResult struct {
	Command  string   `json:"command"`
	Args     []string `json:"args"`
	ExitCode int      `json:"exitCode"`
	Stdout   string   `json:"stdout,omitempty"`
	Stderr   string   `json:"stderr,omitempty"`
}

type packageCommandResult struct {
	Action           string        `json:"action"`
	Package          string        `json:"package,omitempty"`
	Source           string        `json:"source,omitempty"`
	TempFile         string        `json:"tempFile,omitempty"`
	ChecksumSHA256   string        `json:"checksumSha256,omitempty"`
	ChecksumVerified bool          `json:"checksumVerified,omitempty"`
	Command          commandResult `json:"command"`
	ParsedJSON       any           `json:"parsedJson,omitempty"`
}

type spkUploadResult struct {
	Action         string `json:"action"`
	Source         string `json:"source"`
	TempFile       string `json:"tempFile"`
	ChecksumSHA256 string `json:"checksumSha256"`
	SizeBytes      int64  `json:"sizeBytes"`
}

func (s *server) handle(ctx context.Context, req rpcRequest) (resp rpcResponse) {
	defer func() {
		if s.metrics != nil {
			s.metrics.observeRPC(req.Method, resp.Error == nil)
		}
	}()

	switch req.Method {
	case "server/discover":
		resp = rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: discoverResult{
			ResultType:        "complete",
			SupportedVersions: supportedVersions,
			Capabilities:      s.capabilities(),
			ServerInfo:        implementation{Name: serverName, Version: serverVersion},
			Instructions:      serverInstructions(),
		}}
	case "initialize":
		resp = s.handleInitialize(req)
	case "notifications/initialized":
		resp = rpcResponse{}
	case "tools/list":
		resp = rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: listToolsResult{Tools: s.tools()}}
	case "tools/call":
		resp = s.handleToolCall(ctx, req)
	case "ping":
		resp = rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	default:
		resp = rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32601, Message: "method not found"}}
	}
	return resp
}

func (s *server) handleInitialize(req rpcRequest) rpcResponse {
	var params struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(req.Params, &params)

	version := negotiateVersion(params.ProtocolVersion)
	return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: initializeResult{
		ProtocolVersion: version,
		Capabilities:    s.capabilities(),
		ServerInfo:      implementation{Name: serverName, Version: serverVersion},
		Instructions:    serverInstructions(),
	}}
}

func (s *server) capabilities() serverCaps {
	return serverCaps{Tools: &toolCaps{}}
}

func serverInstructions() string {
	return fmt.Sprintf("Use list_packages and package_info to inspect installed SPKs. For an SPK install, measure the raw SPK before base64 encoding. If it is smaller than %d bytes, use upload_spk, then call install_spk with the upload result: pass tempFile as spk_path and checksumSha256 as spk_sha256. This limit is derived from the HTTP MCP request cap of %d bytes, including the compact JSON-RPC wrapper and base64 expansion. If the raw SPK is equal to or larger than %d bytes, tell the human or log that it exceeds upload_spk's limit; compute its SHA-256, use a filename containing that SHA (for example mcpserver-<sha256>.spk) for collision avoidance, POST the raw binary to /spk-upload, and then pass that upload result's tempFile as spk_path and checksumSha256 as spk_sha256 to install_spk. After install, use restart_service to activate the new version. install_spk verifies the supplied SHA-256 digest before install. check_runtime verifies Synology service state and TCP listeners. service_pid reports a service PID and can confirm a previous PID disappeared after restart. remove_package refuses packages whose INFO file disables uninstall.", maxUploadSPKBytes, maxMCPRequestBytes, maxUploadSPKBytes)
}

func negotiateVersion(requested string) string {
	for _, v := range supportedVersions {
		if v == requested {
			return v
		}
	}
	return supportedVersions[0]
}

func (s *server) tools() []tool {
	return []tool{
		{
			Name:        "check_runtime",
			Title:       "Check runtime health",
			Description: "Verify Synology service state, TCP listeners, and HTTP GET endpoints. HTTP probes return up to 4 KiB of response body and do not follow redirects.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host":       map[string]any{"type": "string", "description": "Host to probe for port checks, defaults to 127.0.0.1"},
					"timeout_ms": map[string]any{"type": "integer", "minimum": 1, "description": "TCP probe timeout in milliseconds"},
					"services": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Synology service unit names to inspect with synosystemctl get-active-status",
					},
					"ports": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "integer", "minimum": 1},
						"description": "TCP ports to probe on the host",
					},
					"http": map[string]any{"type": "array", "items": map[string]any{
						"type": "object", "required": []string{"port", "path"},
						"properties": map[string]any{
							"port": map[string]any{"type": "integer", "minimum": 1, "maximum": 65535},
							"path": map[string]any{"type": "string", "description": "Absolute HTTP path on the probe host"},
						},
					}},
				},
			},
			OutputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host":     map[string]any{"type": "string"},
					"healthy":  map[string]any{"type": "boolean"},
					"services": map[string]any{"type": "array"},
					"ports":    map[string]any{"type": "array"},
					"http":     map[string]any{"type": "array"},
				},
			},
			Annotations: &toolAnnotations{ReadOnlyHint: true},
		},
		{
			Name:        "docker_compose",
			Title:       "Inspect or pull a package Compose project",
			Description: "Validate a package's Compose configuration, read its container logs, or pull its images. Does not start or stop containers.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"package": map[string]any{"type": "string"},
					"project": map[string]any{"type": "string"},
					"action":  map[string]any{"type": "string", "enum": []string{"config", "logs", "pull"}},
					"file":    map[string]any{"type": "string", "enum": []string{"compose.yaml", "docker-compose.admin.yaml"}, "default": "compose.yaml"},
				},
				"required": []string{"package", "project", "action"},
			},
			Annotations: &toolAnnotations{OpenWorldHint: true},
		},
		{
			Name:        "docker_inspect",
			Title:       "Inspect Docker object",
			Description: "Inspect a named Docker volume, image, or container without changing it. Container output excludes environment variables.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"kind": map[string]any{"type": "string", "enum": []string{"volume", "image", "container"}},
					"name": map[string]any{"type": "string"},
				},
				"required": []string{"kind", "name"},
			},
			Annotations: &toolAnnotations{ReadOnlyHint: true},
		},
		{
			Name:        "http_healthcheck",
			Title:       "HTTP health check",
			Description: "Perform an HTTP GET from the Synology host and return status and response details.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url":        map[string]any{"type": "string"},
					"timeout_ms": map[string]any{"type": "integer", "minimum": 1},
				},
				"required": []string{"url"},
			},
			OutputSchema: map[string]any{"type": "object"},
			Annotations:  &toolAnnotations{ReadOnlyHint: true, OpenWorldHint: true},
		},
		{
			Name:        "inspect_package_path",
			Description: "List a package directory or read the last 64 KiB of a package diagnostic file. Paths are confined to the selected package area.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"package": map[string]any{"type": "string"},
					"area":    map[string]any{"type": "string", "enum": []string{"target", "etc", "var", "conf", "scripts"}},
					"path":    map[string]any{"type": "string", "default": "."},
				},
				"required": []string{"package", "area"},
			},
			Annotations: &toolAnnotations{ReadOnlyHint: true},
		},
		{
			Name:        "inspect_data_store",
			Title:       "Inspect package data store",
			Description: "Inspect package-owned data-store paths under /var/packages/<package>/shares, including existence, type, mode, size, and filesystem capacity. Missing requested paths are returned as structured unhealthy resources.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"package": map[string]any{"type": "string"},
					"paths": map[string]any{
						"type": "array", "maxItems": 100,
						"items":       map[string]any{"type": "string"},
						"description": "Relative paths beneath the package shares directory; defaults to the data-store root",
					},
				},
				"required": []string{"package"},
			},
			OutputSchema: map[string]any{"type": "object"},
			Annotations:  &toolAnnotations{ReadOnlyHint: true},
		},
		{
			Name:        "ensure_data_store",
			Title:       "Ensure package data store",
			Description: "Create requested package-owned data-store directories under /var/packages/<package>/shares, then inspect them. Only relative directory paths are accepted.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"package": map[string]any{"type": "string"},
					"paths":   map[string]any{"type": "array", "maxItems": 100, "items": map[string]any{"type": "string"}},
				},
				"required": []string{"package", "paths"},
			},
			OutputSchema: map[string]any{"type": "object"},
			Annotations:  &toolAnnotations{DestructiveHint: true},
		},
		{
			Name:        "upload_spk",
			Title:       "Upload SPK",
			Description: fmt.Sprintf("Upload an SPK smaller than %d raw bytes to the Synology host and return the server-side temporary filename and SHA-256 checksum. The limit is derived from the %d-byte HTTP MCP request cap after JSON and base64 overhead. For larger SPKs, tell the human or log that upload_spk cannot be used; compute the SHA-256, use a filename containing that SHA, POST the raw binary to /spk-upload, and use the returned tempFile and checksumSha256 with install_spk.", maxUploadSPKBytes, maxMCPRequestBytes),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"spk_base64": map[string]any{"type": "string", "description": "The complete SPK file, base64-encoded for MCP transport"},
				},
				"required": []string{"spk_base64"},
			},
			OutputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":         map[string]any{"type": "string", "const": "upload_spk"},
					"source":         map[string]any{"type": "string", "const": "stream"},
					"tempFile":       map[string]any{"type": "string", "description": "Pass this exact value as install_spk.spk_path"},
					"checksumSha256": map[string]any{"type": "string", "description": "Pass this exact value as install_spk.spk_sha256"},
					"sizeBytes":      map[string]any{"type": "integer"},
				},
			},
			Annotations: &toolAnnotations{OpenWorldHint: true},
		},
		{
			Name:        "install_spk",
			Title:       "Install SPK",
			Description: fmt.Sprintf("Install an SPK using the tempFile and checksumSha256 returned by an upload. If the raw SPK is smaller than %d bytes, use upload_spk first. If it is equal to or larger than %d bytes, tell the human or log that it exceeds upload_spk's limit, compute the SHA-256, use a filename containing that SHA, POST the raw binary to /spk-upload, and then use that upload result. Pass tempFile as spk_path and checksumSha256 as spk_sha256. Do not bypass this upload workflow with a local path, base64 payload, or URL without human confirmation. The supplied SHA-256 digest is verified before install. The response is a JSON execution record.", maxUploadSPKBytes, maxUploadSPKBytes),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"spk_path":   map[string]any{"type": "string"},
					"spk_base64": map[string]any{"type": "string"},
					"spk_url":    map[string]any{"type": "string"},
					"spk_sha256": map[string]any{"type": "string", "description": "Optional SHA-256 digest of the SPK, with or without a sha256: prefix"},
				},
			},
			OutputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":           map[string]any{"type": "string"},
					"command":          map[string]any{"type": "object"},
					"checksumSha256":   map[string]any{"type": "string"},
					"checksumVerified": map[string]any{"type": "boolean"},
				},
			},
			Annotations: &toolAnnotations{DestructiveHint: true, OpenWorldHint: true},
		},
		{
			Name:        "list_packages",
			Title:       "List installed packages",
			Description: "List installed packages discovered from the Synology package directory and parsed INFO metadata.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"prefix": map[string]any{"type": "string", "description": "Optional package name prefix filter"},
				},
			},
			OutputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"packages": map[string]any{
						"type":  "array",
						"items": map[string]any{"type": "object"},
					},
				},
			},
			Annotations: &toolAnnotations{ReadOnlyHint: true},
		},
		{
			Name:        "package_info",
			Title:       "Read package info",
			Description: "Read and return the INFO metadata for one installed package.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"package": map[string]any{"type": "string"},
				},
				"required": []string{"package"},
			},
			OutputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"package": map[string]any{"type": "object"},
				},
				"required": []string{"package"},
			},
			Annotations: &toolAnnotations{ReadOnlyHint: true},
		},
		{
			Name:        "read_package_log",
			Title:       "Read package log",
			Description: "Read the last lines of a DSM package log, or shared installer/system messages for worker errors. Shared sources include entries for all packages.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"package": map[string]any{"type": "string"},
					"lines":   map[string]any{"type": "integer", "minimum": 1, "maximum": 2000},
					"source":  map[string]any{"type": "string", "enum": []string{"package", "installer", "messages"}, "default": "package"},
				},
				"required": []string{"package"},
			},
			Annotations: &toolAnnotations{ReadOnlyHint: true},
		},
		{
			Name:        "remove_package",
			Title:       "Remove package",
			Description: "Remove a non-system package unless its INFO metadata disables uninstall.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"package": map[string]any{"type": "string"},
				},
				"required": []string{"package"},
			},
			OutputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":  map[string]any{"type": "string"},
					"command": map[string]any{"type": "object"},
				},
			},
			Annotations: &toolAnnotations{DestructiveHint: true},
		},
		{
			Name:        "restart_service",
			Title:       "Restart service",
			Description: "Check whether a Synology service is active, then restart it if running or start it if stopped.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"service": map[string]any{"type": "string", "description": "Synology service unit name"},
				},
				"required": []string{"service"},
			},
			OutputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"service":       map[string]any{"type": "string"},
					"action":        map[string]any{"type": "string"},
					"activeStatus":  map[string]any{"type": "string"},
					"statusCommand": map[string]any{"type": "object"},
					"command":       map[string]any{"type": "object"},
				},
				"required": []string{"service", "action", "statusCommand", "command"},
			},
			Annotations: &toolAnnotations{DestructiveHint: true},
		},
		{
			Name:        "package_lifecycle",
			Title:       "Control package lifecycle",
			Description: "Start, stop, restart, or read status for one installed Synology package through its package lifecycle script.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"package": map[string]any{"type": "string"},
					"action":  map[string]any{"type": "string", "enum": []string{"start", "stop", "restart", "status"}},
				},
				"required": []string{"package", "action"},
			},
			OutputSchema: map[string]any{"type": "object"},
			Annotations:  &toolAnnotations{DestructiveHint: true},
		},
		{
			Name:        "search_journal",
			Title:       "Search journal logs",
			Description: "Query journalctl output and return structured JSON entries.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"unit":  map[string]any{"type": "string"},
					"grep":  map[string]any{"type": "string"},
					"since": map[string]any{"type": "string"},
					"lines": map[string]any{"type": "integer", "minimum": 1},
				},
			},
			OutputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"entries": map[string]any{"type": "array"},
					"count":   map[string]any{"type": "integer"},
				},
			},
			Annotations: &toolAnnotations{ReadOnlyHint: true},
		},
		{
			Name:        "service_pid",
			Title:       "Read service PID",
			Description: "Read the PID for a Synology service and optionally confirm that a previous PID is gone after restart.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"service": map[string]any{"type": "string", "description": "Synology service unit name"},
					"previous_pid": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"description": "Optional PID that should no longer be running after an update",
					},
				},
				"required": []string{"service"},
			},
			OutputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"service":          map[string]any{"type": "string"},
					"healthy":          map[string]any{"type": "boolean"},
					"activeStatus":     map[string]any{"type": "string"},
					"pid":              map[string]any{"type": "integer"},
					"previousPid":      map[string]any{"type": "integer"},
					"previousPidAlive": map[string]any{"type": "boolean"},
					"command":          map[string]any{"type": "object"},
				},
				"required": []string{"service", "healthy", "command"},
			},
			Annotations: &toolAnnotations{ReadOnlyHint: true},
		},
	}
}

func (s *server) handleToolCall(ctx context.Context, req rpcRequest) rpcResponse {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: "invalid params", Data: err.Error()}}
	}

	record := func(tool string, result any, err error) rpcResponse {
		if s.metrics != nil {
			s.metrics.observeTool(tool, err == nil)
		}
		return s.toolResponse(req.ID, result, err)
	}

	switch params.Name {
	case "upload_spk":
		res, err := s.uploadSPK(params.Arguments)
		return record("upload_spk", res, err)
	case "docker_compose":
		res, err := s.dockerCompose(ctx, params.Arguments)
		return record("docker_compose", res, err)
	case "inspect_package_path":
		res, err := s.inspectPackagePath(params.Arguments)
		return record("inspect_package_path", res, err)
	case "inspect_data_store":
		res, err := s.inspectDataStore(params.Arguments)
		return record("inspect_data_store", res, err)
	case "ensure_data_store":
		res, err := s.ensureDataStore(params.Arguments)
		return record("ensure_data_store", res, err)
	case "docker_inspect":
		res, err := s.dockerInspect(ctx, params.Arguments)
		return record("docker_inspect", res, err)
	case "read_package_log":
		res, err := s.readPackageLog(ctx, params.Arguments)
		return record("read_package_log", res, err)
	case "list_packages":
		res, err := s.listPackages(params.Arguments)
		return record("list_packages", res, err)
	case "package_info":
		res, err := s.packageInfo(params.Arguments)
		return record("package_info", res, err)
	case "search_journal":
		res, err := s.searchJournal(ctx, params.Arguments)
		return record("search_journal", res, err)
	case "install_spk":
		res, err := s.installSPK(ctx, params.Arguments)
		return record("install_spk", res, err)
	case "check_runtime":
		res, err := s.checkRuntime(ctx, params.Arguments)
		return record("check_runtime", res, err)
	case "http_healthcheck":
		res, err := s.httpHealthcheck(ctx, params.Arguments)
		return record("http_healthcheck", res, err)
	case "service_pid":
		res, err := s.servicePID(ctx, params.Arguments)
		return record("service_pid", res, err)
	case "restart_service":
		res, err := s.restartService(ctx, params.Arguments)
		return record("restart_service", res, err)
	case "package_lifecycle":
		res, err := s.packageLifecycle(ctx, params.Arguments)
		return record("package_lifecycle", res, err)
	case "remove_package":
		res, err := s.removePackage(ctx, params.Arguments)
		return record("remove_package", res, err)
	default:
		if s.metrics != nil {
			s.metrics.observeTool(params.Name, false)
		}
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32601, Message: "unknown tool"}}
	}
}

func (s *server) uploadSPK(args json.RawMessage) (spkUploadResult, error) {
	var input struct {
		SPKBase64 string `json:"spk_base64"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return spkUploadResult{}, err
	}
	if input.SPKBase64 == "" {
		return spkUploadResult{}, errors.New("spk_base64 is required")
	}
	data, err := base64.StdEncoding.DecodeString(input.SPKBase64)
	if err != nil {
		return spkUploadResult{}, fmt.Errorf("decode spk_base64: %w", err)
	}
		path, checksum, size, err := writeUploadedSPK(bytes.NewReader(data), "upload.spk")
	if err != nil {
		return spkUploadResult{}, err
	}
	return spkUploadResult{
		Action:         "upload_spk",
		Source:         "stream",
		TempFile:       path,
		ChecksumSHA256: checksum,
		SizeBytes:      size,
	}, nil
}

func (s *server) ensureDataStore(args json.RawMessage) (dataStoreRepairResult, error) {
	var input struct {
		Package string   `json:"package"`
		Paths   []string `json:"paths"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return dataStoreRepairResult{}, err
	}
	if input.Package == "" || input.Package == "." || input.Package == ".." || strings.ContainsAny(input.Package, "/\\\x00") {
		return dataStoreRepairResult{}, errors.New("package must be a package name")
	}
	if len(input.Paths) == 0 || len(input.Paths) > 100 {
		return dataStoreRepairResult{}, errors.New("paths must contain between 1 and 100 entries")
	}
	rootPath := filepath.Join(s.cfg.PackagesDir, input.Package, "shares")
	created := make([]string, 0, len(input.Paths))
	for _, path := range input.Paths {
		clean := filepath.Clean(path)
		if path == "" || filepath.IsAbs(path) || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(path, "\x00") {
			return dataStoreRepairResult{}, errors.New("paths must stay inside the package shares directory")
		}
		if err := os.MkdirAll(filepath.Join(rootPath, clean), 0o755); err != nil {
			return dataStoreRepairResult{}, err
		}
		if pkgUser, lookupErr := user.Lookup("sc-" + input.Package); lookupErr == nil {
			uid, uidErr := strconv.Atoi(pkgUser.Uid)
			gid := -1
			if pkgGroup, groupErr := user.LookupGroup(input.Package); groupErr == nil {
				gid, _ = strconv.Atoi(pkgGroup.Gid)
			}
			if uidErr == nil {
				if err := os.Chown(filepath.Join(rootPath, clean), uid, gid); err != nil {
					return dataStoreRepairResult{}, err
				}
			}
		}
		created = append(created, clean)
	}
	inspectionArgs, err := json.Marshal(map[string]any{"package": input.Package, "paths": input.Paths})
	if err != nil {
		return dataStoreRepairResult{}, err
	}
	inspection, err := s.inspectDataStore(inspectionArgs)
	if err != nil {
		return dataStoreRepairResult{}, err
	}
	return dataStoreRepairResult{Package: input.Package, Created: created, Inspection: inspection}, nil
}

func (s *server) packageLifecycle(ctx context.Context, args json.RawMessage) (commandResult, error) {
	var input struct {
		Package string `json:"package"`
		Action  string `json:"action"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return commandResult{}, err
	}
	if input.Package == "" || input.Package == "." || input.Package == ".." || strings.ContainsAny(input.Package, "/\\\x00") {
		return commandResult{}, errors.New("package must be a package name")
	}
	switch input.Action {
	case "start", "stop", "restart", "status":
	default:
		return commandResult{}, errors.New("action must be start, stop, restart, or status")
	}
	return runCommand(ctx, s.cfg.SynopkgBin, input.Action, input.Package), nil
}

func (s *server) toolResponse(id json.RawMessage, result any, err error) rpcResponse {
	if err != nil {
		payload, _ := json.Marshal(map[string]any{"error": err.Error()})
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Result: callToolResult{
				Content:           []content{{Type: "text", Text: string(payload)}},
				StructuredContent: map[string]any{"error": err.Error()},
				IsError:           true,
			},
		}
	}
	payload, _ := json.Marshal(result)
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: callToolResult{
			Content:           []content{{Type: "text", Text: string(payload)}},
			StructuredContent: result,
		},
	}
}

func (s *server) listPackages(args json.RawMessage) (packageListResult, error) {
	var input struct {
		Prefix string `json:"prefix"`
	}
	_ = json.Unmarshal(args, &input)

	entries, err := os.ReadDir(s.cfg.PackagesDir)
	if err != nil {
		return packageListResult{}, err
	}

	var packages []packageInfo
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		infoPath := filepath.Join(s.cfg.PackagesDir, entry.Name(), "INFO")
		raw, err := os.ReadFile(infoPath)
		if err != nil {
			continue
		}
		pkg := parsePackageInfo(entry.Name(), raw)
		if input.Prefix != "" && !strings.HasPrefix(strings.ToLower(pkg.Name), strings.ToLower(input.Prefix)) {
			continue
		}
		packages = append(packages, pkg)
	}

	sort.Slice(packages, func(i, j int) bool { return packages[i].Name < packages[j].Name })
	return packageListResult{Packages: packages}, nil
}

func (s *server) packageInfo(args json.RawMessage) (map[string]any, error) {
	var input struct {
		Package string `json:"package"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return nil, err
	}
	if input.Package == "" {
		return nil, errors.New("package is required")
	}
	pkg, err := s.readPackageInfo(input.Package)
	if err != nil {
		return nil, err
	}
	return map[string]any{"package": pkg}, nil
}

func (s *server) dockerCompose(ctx context.Context, args json.RawMessage) (commandResult, error) {
	var input struct {
		Package string `json:"package"`
		Project string `json:"project"`
		Action  string `json:"action"`
		File    string `json:"file"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return commandResult{}, err
	}
	for _, name := range []string{input.Package, input.Project} {
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
			return commandResult{}, errors.New("package and project must be names, not paths")
		}
	}
	if input.File == "" {
		input.File = "compose.yaml"
	}
	if input.File != "compose.yaml" && input.File != "docker-compose.admin.yaml" {
		return commandResult{}, errors.New("file must be compose.yaml or docker-compose.admin.yaml")
	}
	path := filepath.Join(s.cfg.PackagesDir, input.Package, "target", input.Project, input.File)
	cmdArgs := []string{"--file", path}
	switch input.Action {
	case "config":
		cmdArgs = append(cmdArgs, "config", "--quiet")
	case "logs":
		cmdArgs = append(cmdArgs, "logs", "--no-color", "--tail", "100")
	case "pull":
		cmdArgs = append(cmdArgs, "pull")
	default:
		return commandResult{}, errors.New("action must be config, logs, or pull")
	}
	return runCommand(ctx, s.cfg.DockerComposeBin, cmdArgs...), nil
}

func (s *server) dockerInspect(ctx context.Context, args json.RawMessage) (commandResult, error) {
	var input struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return commandResult{}, err
	}
	formats := map[string]string{
		"volume":    "{{json .}}",
		"image":     `{"id":{{json .Id}},"architecture":{{json .Architecture}},"os":{{json .Os}},"digests":{{json .RepoDigests}}}`,
		"container": `{"state":{{json .State}},"user":{{json .Config.User}},"mounts":{{json .Mounts}}}`,
	}
	format, ok := formats[input.Kind]
	if !ok || input.Name == "" || strings.HasPrefix(input.Name, "-") {
		return commandResult{}, errors.New("kind must be volume, image, or container and name must be a non-option object name")
	}
	return runCommand(ctx, "docker", input.Kind, "inspect", "--format", format, "--", input.Name), nil
}

func (s *server) inspectPackagePath(args json.RawMessage) (map[string]any, error) {
	var input struct {
		Package string `json:"package"`
		Area    string `json:"area"`
		Path    string `json:"path"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return nil, err
	}
	if input.Package == "" || input.Package == "." || input.Package == ".." || strings.ContainsAny(input.Package, "/\\\x00") {
		return nil, errors.New("package must be a package name")
	}
	switch input.Area {
	case "target", "etc", "var", "conf", "scripts":
	default:
		return nil, errors.New("invalid package area")
	}
	if input.Path == "" {
		input.Path = "."
	}
	if filepath.IsAbs(input.Path) || input.Path == ".." || strings.HasPrefix(filepath.Clean(input.Path), "../") {
		return nil, errors.New("path must stay inside the package area")
	}
	// DSM's top-level package areas are symlinks to the volume. Open that area
	// once, then keep all further resolution confined to it, including symlinks.
	root, err := os.OpenRoot(filepath.Join(s.cfg.PackagesDir, input.Package, input.Area))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	// A diagnostic path may be a FIFO. Opening nonblocking lets Stat reject
	// special files without waiting for a writer before the type check.
	f, err := root.OpenFile(input.Path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		entries, err := f.ReadDir(201)
		if err != nil && err != io.EOF {
			return nil, err
		}
		truncated := len(entries) > 200
		if truncated {
			entries = entries[:200]
		}
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		sort.Strings(names)
		return map[string]any{"entries": names, "truncated": truncated}, nil
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	const limit = 64 * 1024
	if info.Size() > limit {
		if _, err := f.Seek(-limit, io.SeekEnd); err != nil {
			return nil, err
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, err
	}
	return map[string]any{"text": string(data), "truncated": info.Size() > limit}, nil
}

func (s *server) inspectDataStore(args json.RawMessage) (dataStoreResult, error) {
	var input struct {
		Package string   `json:"package"`
		Paths   []string `json:"paths"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return dataStoreResult{}, err
	}
	if input.Package == "" || input.Package == "." || input.Package == ".." || strings.ContainsAny(input.Package, "/\\\x00") {
		return dataStoreResult{}, errors.New("package must be a package name")
	}
	if len(input.Paths) == 0 {
		input.Paths = []string{"."}
	}
	if len(input.Paths) > 100 {
		return dataStoreResult{}, errors.New("paths must contain at most 100 entries")
	}

	rootPath := filepath.Join(s.cfg.PackagesDir, input.Package, "shares")
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return dataStoreResult{Package: input.Package, Root: rootPath, Healthy: false, Resources: []dataStoreResource{{Path: ".", Error: err.Error()}}}, nil
	}
	defer root.Close()

	result := dataStoreResult{Package: input.Package, Root: rootPath, Healthy: true}
	for _, path := range input.Paths {
		resource := dataStoreResource{Path: path}
		if path == "" {
			resource.Error = "path must not be empty"
		} else if filepath.IsAbs(path) || filepath.Clean(path) == ".." || strings.HasPrefix(filepath.Clean(path), "../") || strings.Contains(path, "\x00") {
			resource.Error = "path must stay inside the package shares directory"
		} else {
			f, openErr := root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if openErr != nil {
				resource.Error = openErr.Error()
			} else {
				info, statErr := f.Stat()
				_ = f.Close()
				if statErr != nil {
					resource.Error = statErr.Error()
				} else {
					resource.Exists = true
					resource.Mode = info.Mode().String()
					resource.SizeBytes = info.Size()
					switch {
					case info.IsDir():
						resource.Type = "directory"
					case info.Mode().IsRegular():
						resource.Type = "file"
					default:
						resource.Type = info.Mode().String()
					}
				}
			}
		}
		if resource.Error != "" || !resource.Exists {
			result.Healthy = false
		}
		result.Resources = append(result.Resources, resource)
	}

	var stat syscall.Statfs_t
	if err := syscall.Statfs(rootPath, &stat); err != nil {
		result.FilesystemError = err.Error()
		result.Healthy = false
	} else {
		blockSize := uint64(stat.Bsize)
		result.Filesystem = &dataStoreFilesystem{
			TotalBytes:     uint64(stat.Blocks) * blockSize,
			FreeBytes:      uint64(stat.Bfree) * blockSize,
			AvailableBytes: uint64(stat.Bavail) * blockSize,
		}
	}
	return result, nil
}

func (s *server) readPackageLog(ctx context.Context, args json.RawMessage) (commandResult, error) {
	var input struct {
		Package string `json:"package"`
		Lines   int    `json:"lines"`
		Source  string `json:"source"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return commandResult{}, err
	}
	if input.Package == "" || input.Package == "." || input.Package == ".." || strings.ContainsAny(input.Package, "/\\\x00") {
		return commandResult{}, errors.New("package must be a package name, not a path")
	}
	if input.Lines == 0 {
		input.Lines = defaultMaxLogs
	}
	if input.Lines < 1 || input.Lines > 2000 {
		return commandResult{}, errors.New("lines must be between 1 and 2000")
	}
	path := filepath.Join(s.cfg.PackageLogsDir, input.Package+".log")
	switch input.Source {
	case "", "package":
	case "installer":
		path = filepath.Join(s.cfg.PackageLogsDir, "..", "synopkg.log")
	case "messages":
		path = filepath.Join(s.cfg.PackageLogsDir, "..", "messages")
	default:
		return commandResult{}, errors.New("source must be package, installer, or messages")
	}
	return runCommand(ctx, "tail", "-n", strconv.Itoa(input.Lines), path), nil
}

func (s *server) searchJournal(ctx context.Context, args json.RawMessage) (journalSearchResult, error) {
	var input struct {
		Unit  string `json:"unit"`
		Grep  string `json:"grep"`
		Since string `json:"since"`
		Lines int    `json:"lines"`
	}
	_ = json.Unmarshal(args, &input)
	if input.Lines <= 0 {
		input.Lines = s.cfg.MaxJournalLen
	}

	cmdArgs := []string{"--no-pager", "-o", "json", "-n", strconv.Itoa(input.Lines)}
	if input.Unit != "" {
		cmdArgs = append(cmdArgs, "-u", input.Unit)
	}
	if input.Since != "" {
		cmdArgs = append(cmdArgs, "--since", input.Since)
	}

	res := runCommand(ctx, s.cfg.JournalctlBin, cmdArgs...)
	if res.ExitCode != 0 {
		return journalSearchResult{}, fmt.Errorf("journalctl failed: %s", strings.TrimSpace(res.Stderr))
	}

	var entries []map[string]any
	scanner := bufio.NewScanner(strings.NewReader(res.Stdout))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			entries = append(entries, map[string]any{"raw": line})
			continue
		}
		entries = append(entries, obj)
	}
	if err := scanner.Err(); err != nil {
		return journalSearchResult{}, err
	}

	if input.Grep != "" {
		entries = filterJournalEntries(entries, input.Grep)
	}

	return journalSearchResult{Entries: entries, Count: len(entries)}, nil
}

func filterJournalEntries(entries []map[string]any, needle string) []map[string]any {
	if needle == "" {
		return entries
	}

	filtered := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		if journalEntryMatches(entry, needle) {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

func journalEntryMatches(value any, needle string) bool {
	switch v := value.(type) {
	case string:
		return strings.Contains(v, needle)
	case map[string]any:
		for _, nested := range v {
			if journalEntryMatches(nested, needle) {
				return true
			}
		}
	case []any:
		for _, nested := range v {
			if journalEntryMatches(nested, needle) {
				return true
			}
		}
	}
	return false
}

func (s *server) removePackage(ctx context.Context, args json.RawMessage) (packageCommandResult, error) {
	var input struct {
		Package string `json:"package"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return packageCommandResult{}, err
	}
	if input.Package == "" {
		return packageCommandResult{}, errors.New("package is required")
	}
	if !s.cfg.AllowUninstall {
		return packageCommandResult{}, errors.New("uninstall is disabled by configuration")
	}
	pkg, err := s.readPackageInfo(input.Package)
	if err != nil {
		return packageCommandResult{}, err
	}
	if !pkg.CanUninstall {
		return packageCommandResult{}, fmt.Errorf("package %q is marked non-uninstallable in INFO", pkg.Name)
	}

	cmdRes := runCommand(ctx, s.cfg.SynopkgBin, "uninstall", pkg.Name)
	return packageCommandResult{
		Action:  "remove_package",
		Package: pkg.Name,
		Command: cmdRes,
	}, nil
}

func (s *server) installSPK(ctx context.Context, args json.RawMessage) (packageCommandResult, error) {
	var input struct {
		SPKPath   string `json:"spk_path"`
		SPKBase64 string `json:"spk_base64"`
		SPKURL    string `json:"spk_url"`
		SPKSHA256 string `json:"spk_sha256"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return packageCommandResult{}, err
	}

	var path string
	var cleanup func()
	var source string

	switch {
	case input.SPKPath != "":
		path = input.SPKPath
		source = "path"
	case input.SPKBase64 != "":
		data, err := base64.StdEncoding.DecodeString(input.SPKBase64)
		if err != nil {
			return packageCommandResult{}, err
		}
		f, err := os.CreateTemp("", "mcp-spk-*.spk")
		if err != nil {
			return packageCommandResult{}, err
		}
		if _, err := f.Write(data); err != nil {
			f.Close()
			os.Remove(f.Name())
			return packageCommandResult{}, err
		}
		if err := f.Close(); err != nil {
			os.Remove(f.Name())
			return packageCommandResult{}, err
		}
		path = f.Name()
		source = "base64"
		cleanup = func() { _ = os.Remove(path) }
	case input.SPKURL != "":
		downloaded, err := downloadSPK(ctx, input.SPKURL, s.cfg.DownloadLimit)
		if err != nil {
			return packageCommandResult{}, err
		}
		path = downloaded
		source = "url"
		cleanup = func() { _ = os.Remove(path) }
	default:
		return packageCommandResult{}, errors.New("one of spk_path, spk_base64, or spk_url is required")
	}
	if cleanup != nil {
		defer cleanup()
	}

	if !strings.HasSuffix(strings.ToLower(path), ".spk") {
		return packageCommandResult{}, fmt.Errorf("refusing to install non-SPK file %q", path)
	}
	checksum, err := fileSHA256(path)
	if err != nil {
		return packageCommandResult{}, err
	}
	expected := normalizeSHA256(input.SPKSHA256)
	if expected != "" && !strings.EqualFold(expected, checksum) {
		return packageCommandResult{}, fmt.Errorf("checksum mismatch for %q: got %s want %s", path, checksum, expected)
	}
	cmdRes := runCommand(ctx, s.cfg.SynopkgBin, "install", path)
	return packageCommandResult{
		Action:           "install_spk",
		Source:           source,
		TempFile:         pathIfTemp(source, path),
		ChecksumSHA256:   checksum,
		ChecksumVerified: expected != "",
		Command:          cmdRes,
	}, nil
}

func normalizeSHA256(raw string) string {
	value := strings.TrimSpace(strings.ToLower(raw))
	value = strings.TrimPrefix(value, "sha256:")
	return value
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("cannot read SPK %q; upload the bytes to /spk-upload and install the returned temp file path: %w", path, err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type httpHealthcheckResult struct {
	URL        string `json:"url"`
	StatusCode int    `json:"statusCode"`
	Healthy    bool   `json:"healthy"`
	Body       string `json:"body,omitempty"`
	Error      string `json:"error,omitempty"`
}

func (s *server) httpHealthcheck(ctx context.Context, args json.RawMessage) (httpHealthcheckResult, error) {
	var input struct {
		URL       string `json:"url"`
		TimeoutMS int    `json:"timeout_ms"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return httpHealthcheckResult{}, err
	}
	if input.URL == "" {
		return httpHealthcheckResult{}, errors.New("url is required")
	}
	parsedURL, err := url.Parse(input.URL)
	if err != nil || parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return httpHealthcheckResult{}, errors.New("url must use http or https")
	}
	host, _, err := net.SplitHostPort(parsedURL.Host)
	if err != nil {
		host = parsedURL.Hostname()
	}
	ip := net.ParseIP(host)
	if ip == nil || !allowedHealthcheckIP(ip) {
		return httpHealthcheckResult{}, errors.New("healthcheck host must be 127.0.0.1 or an RFC-1918 IPv4 address")
	}
	timeout := 15 * time.Second
	if input.TimeoutMS > 0 {
		timeout = time.Duration(input.TimeoutMS) * time.Millisecond
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, input.URL, nil)
	if err != nil {
		return httpHealthcheckResult{URL: input.URL, Error: err.Error()}, nil
	}
	response, err := (&http.Client{Timeout: timeout}).Do(request)
	if err != nil {
		return httpHealthcheckResult{URL: input.URL, Error: err.Error()}, nil
	}
	defer response.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	result := httpHealthcheckResult{URL: input.URL, StatusCode: response.StatusCode, Healthy: response.StatusCode >= 200 && response.StatusCode < 300, Body: string(body)}
	if readErr != nil {
		result.Error = readErr.Error()
		result.Healthy = false
	}
	return result, nil
}

func allowedHealthcheckIP(ip net.IP) bool {
	ip = ip.To4()
	if ip == nil || ip.Equal(net.IPv4(127, 0, 0, 1)) {
		return ip != nil
	}
	return ip[0] == 10 || ip[0] == 192 && ip[1] == 168 || ip[0] == 172 && ip[1] >= 16 && ip[1] <= 31
}

func (s *server) checkRuntime(ctx context.Context, args json.RawMessage) (runtimeHealthResult, error) {
	var input struct {
		Host      string      `json:"host"`
		TimeoutMS int         `json:"timeout_ms"`
		Services  []string    `json:"services"`
		Ports     []int       `json:"ports"`
		HTTP      []httpProbe `json:"http"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return runtimeHealthResult{}, err
	}
	if len(input.Services) == 0 && len(input.Ports) == 0 && len(input.HTTP) == 0 {
		return runtimeHealthResult{}, errors.New("at least one service, port, or HTTP probe is required")
	}
	for _, probe := range input.HTTP {
		if probe.Port < 1 || probe.Port > 65535 || !strings.HasPrefix(probe.Path, "/") {
			return runtimeHealthResult{}, errors.New("HTTP probe requires a port between 1 and 65535 and an absolute path")
		}
	}

	host := input.Host
	if host == "" {
		host = "127.0.0.1"
	}

	timeout := time.Second
	if input.TimeoutMS > 0 {
		timeout = time.Duration(input.TimeoutMS) * time.Millisecond
	}

	result := runtimeHealthResult{Host: host}
	healthy := true

	for _, service := range input.Services {
		cmdRes := runCommand(ctx, s.cfg.SynosystemctlBin, "get-active-status", service)
		serviceRes := serviceHealthResult{
			Name:    service,
			Command: cmdRes,
		}
		if cmdRes.ExitCode == 0 {
			status := strings.TrimSpace(strings.ToLower(cmdRes.Stdout))
			serviceRes.ActiveStatus = status
			serviceRes.Healthy = status == "active"
		}
		if !serviceRes.Healthy {
			healthy = false
		}
		result.Services = append(result.Services, serviceRes)
	}

	for _, port := range input.Ports {
		address := net.JoinHostPort(host, strconv.Itoa(port))
		portRes := portHealthResult{
			Host:    host,
			Port:    port,
			Address: address,
		}
		dialer := net.Dialer{Timeout: timeout}
		conn, err := dialer.DialContext(ctx, "tcp", address)
		if err != nil {
			portRes.Error = err.Error()
			healthy = false
		} else {
			portRes.Healthy = true
			_ = conn.Close()
		}
		result.Ports = append(result.Ports, portRes)
	}

	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: timeout, Transport: transport, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	for _, probe := range input.HTTP {
		u := url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.Itoa(probe.Port)), Path: probe.Path}
		res := httpHealthResult{URL: u.String()}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, res.URL, nil)
		if err == nil {
			var response *http.Response
			response, err = client.Do(req)
			if err == nil {
				res.Status = response.StatusCode
				var body []byte
				body, err = io.ReadAll(io.LimitReader(response.Body, 4096))
				response.Body.Close()
				res.Body = string(body)
				res.Healthy = err == nil && res.Status >= 200 && res.Status < 400
			}
		}
		if err != nil {
			res.Error = err.Error()
		}
		healthy = healthy && res.Healthy
		result.HTTP = append(result.HTTP, res)
	}
	result.Healthy = healthy
	return result, nil
}

func (s *server) servicePID(ctx context.Context, args json.RawMessage) (servicePidResult, error) {
	var input struct {
		Service     string `json:"service"`
		PreviousPID int    `json:"previous_pid"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return servicePidResult{}, err
	}
	if input.Service == "" {
		return servicePidResult{}, errors.New("service is required")
	}

	result := servicePidResult{Service: input.Service}
	if input.PreviousPID > 0 {
		result.PreviousPid = input.PreviousPID
	}

	statusRes := runCommand(ctx, s.cfg.SynosystemctlBin, "get-active-status", input.Service)
	result.Command = statusRes
	if statusRes.ExitCode != 0 {
		return result, nil
	}

	result.ActiveStatus = strings.TrimSpace(strings.ToLower(statusRes.Stdout))
	if result.ActiveStatus != "active" {
		result.Healthy = false
		return result, nil
	}

	pid, _, _ := s.lookupServicePID(ctx, input.Service)
	if pid > 0 {
		result.Pid = pid
	}

	if input.PreviousPID > 0 {
		result.PreviousPidAlive = processAlive(input.PreviousPID)
		result.Healthy = result.Pid > 0 && result.Pid != input.PreviousPID && !result.PreviousPidAlive
		return result, nil
	}

	result.Healthy = result.Pid > 0
	return result, nil
}

func (s *server) restartService(ctx context.Context, args json.RawMessage) (serviceRestartResult, error) {
	var input struct {
		Service string `json:"service"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return serviceRestartResult{}, err
	}
	if input.Service == "" {
		return serviceRestartResult{}, errors.New("service is required")
	}

	statusRes := runCommand(ctx, s.cfg.SynosystemctlBin, "get-active-status", input.Service)
	result := serviceRestartResult{
		Service:       input.Service,
		StatusCommand: statusRes,
	}
	if statusRes.ExitCode == 0 {
		result.ActiveStatus = strings.TrimSpace(strings.ToLower(statusRes.Stdout))
	}

	action := "start"
	if result.ActiveStatus == "active" {
		action = "restart"
	}
	result.Action = action
	result.Command = runCommand(ctx, s.cfg.SynosystemctlBin, action, input.Service)
	return result, nil
}

func (s *server) lookupServicePID(ctx context.Context, service string) (int, commandResult, error) {
	attempts := [][]string{
		{"get-pid", service},
		{"status", service},
		{"show", "-p", "MainPID", service},
		{"show", "-p", "MainPID", "--value", service},
	}

	var last commandResult
	for _, args := range attempts {
		cmdRes := runCommand(ctx, s.cfg.SynosystemctlBin, args...)
		last = cmdRes
		if cmdRes.ExitCode != 0 {
			continue
		}
		if pid, ok := parsePIDFromOutput(strings.Join(args, " "), cmdRes.Stdout); ok {
			return pid, cmdRes, nil
		}
	}
	return 0, last, errors.New("unable to determine service pid")
}

func parsePIDFromOutput(command string, stdout string) (int, bool) {
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return 0, false
	}

	if strings.Contains(command, "status") {
		scanner := bufio.NewScanner(strings.NewReader(trimmed))
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			lower := strings.ToLower(line)
			if strings.Contains(lower, "pid") {
				if pid, ok := firstPositiveInt(line); ok {
					return pid, true
				}
			}
		}
		if err := scanner.Err(); err != nil {
			return 0, false
		}
		return 0, false
	}

	return firstPositiveInt(trimmed)
}

func firstPositiveInt(raw string) (int, bool) {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r < '0' || r > '9'
	})
	for _, field := range fields {
		if field == "" {
			continue
		}
		value, err := strconv.Atoi(field)
		if err == nil && value > 0 {
			return value, true
		}
	}
	return 0, false
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

func pathIfTemp(source, path string) string {
	if source == "path" {
		return ""
	}
	return path
}

func writeUploadedSPK(r io.Reader, requestedName string) (string, string, int64, error) {
	const maxUploadedSPKSize = 256 << 20

	// DSM's package sorter can reject large SPKs staged under /tmp. The package
	// lifecycle sets MCP_SYNO_SPK_UPLOAD_DIR to Synology's install staging area;
	// tests and non-package runs retain the normal temporary directory.
	f, err := os.CreateTemp(envOrDefault("MCP_SYNO_SPK_UPLOAD_DIR", os.TempDir()), "mcp-spk-*.spk")
	if err != nil {
		return "", "", 0, err
	}

	h := sha256.New()
	limited := io.LimitReader(r, maxUploadedSPKSize+1)
	size, err := io.Copy(io.MultiWriter(f, h), limited)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", "", 0, err
	}
	if size > maxUploadedSPKSize {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", "", 0, fmt.Errorf("uploaded SPK exceeds %d bytes", maxUploadedSPKSize)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", "", 0, err
	}

	return f.Name(), hex.EncodeToString(h.Sum(nil)), size, nil
}

func downloadSPK(ctx context.Context, rawURL string, timeout time.Duration) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("unsupported URL scheme %q", parsed.Scheme)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("download failed: %s", resp.Status)
	}

	f, err := os.CreateTemp("", "mcp-spk-*.spk")
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := io.Copy(f, resp.Body); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func runCommand(ctx context.Context, bin string, args ...string) commandResult {
	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		exitCode = -1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		}
	}
	return commandResult{
		Command:  bin,
		Args:     append([]string(nil), args...),
		ExitCode: exitCode,
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
	}
}

func parsePackageInfo(dirName string, raw []byte) packageInfo {
	info := parseInfoFile(raw)
	name := firstNonEmpty(info["package"], info["package_name"], dirName)
	display := firstNonEmpty(info["displayname"], info["displayname_enu"], name)
	version := firstNonEmpty(info["package_version"], info["version"])
	desc := firstNonEmpty(info["description"], info["description_enu"])
	canUninstall := true
	if strings.EqualFold(info["ctl_uninstall"], "no") {
		canUninstall = false
	}
	return packageInfo{
		Name:         name,
		DisplayName:  display,
		Version:      version,
		Description:  desc,
		InstallPath:  info["install_dir"],
		CanUninstall: canUninstall,
		Info:         info,
	}
}

func (s *server) readPackageInfo(name string) (packageInfo, error) {
	infoPath := filepath.Join(s.cfg.PackagesDir, name, "INFO")
	raw, err := os.ReadFile(infoPath)
	if err != nil {
		return packageInfo{}, err
	}
	pkg := parsePackageInfo(name, raw)
	if pkg.Name == "" {
		pkg.Name = name
	}
	return pkg, nil
}

func parseInfoFile(raw []byte) map[string]string {
	out := map[string]string{}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if strings.HasPrefix(value, "\"") && strings.HasSuffix(value, "\"") {
			if unq, err := strconv.Unquote(value); err == nil {
				value = unq
			} else {
				value = strings.Trim(value, "\"")
			}
		} else if strings.HasPrefix(value, "'") && strings.HasSuffix(value, "'") {
			value = strings.Trim(value, "'")
		}
		out[key] = value
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envIntOrDefault(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

func envDurationOrDefault(key string, fallback time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}

func envBoolOrDefault(key string, fallback bool) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	if v == "" {
		return fallback
	}
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}
