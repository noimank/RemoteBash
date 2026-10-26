package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"remotebash/internal/manager"
	"remotebash/internal/models"
	"remotebash/internal/ssh"
)

// MCPBridge holds the MCP server and its tool registrations.
type MCPBridge struct {
	server       *server.MCPServer
	mgr          *manager.ConnectionManager
	dashboardURL string
}

// NewMCPBridge creates and configures the MCP server with all tools.
func NewMCPBridge(mgr *manager.ConnectionManager, dashboardURL string) *MCPBridge {
	b := &MCPBridge{
		mgr:          mgr,
		dashboardURL: dashboardURL,
	}
	b.server = server.NewMCPServer("RemoteBash", "2.0.0")
	b.registerTools()
	return b
}

// HTTPHandler returns an http.Handler for the given transport.
// transport: "http" (default) → streamable HTTP (2025 MCP spec).
// transport: "sse" → Server-Sent Events (legacy transport, two-endpoint).
func (b *MCPBridge) HTTPHandler(transport string) http.Handler {
	switch transport {
	case "sse":
		// SSE uses two endpoints:
		//   GET  /mcp           → SSE event stream (server→client)
		//   POST /mcp/messages  → JSON-RPC messages (client→server)
		// The handler does internal routing based on request path.
		sseSrv := server.NewSSEServer(b.server,
			server.WithSSEEndpoint("/mcp"),
			server.WithMessageEndpoint("/mcp/messages"),
			server.WithBaseURL(b.dashboardURL),
		)
		return sseSrv
	default:
		// Streamable HTTP uses a single /mcp endpoint for all methods.
		return server.NewStreamableHTTPServer(b.server)
	}
}

func (b *MCPBridge) registerTools() {
	// ── remote_shell ──────────────────────────────────────────
	toolRB := mcp.NewTool("remote_shell",
		mcp.WithDescription(fmt.Sprintf(
			"Run a shell command on a remote host via a persistent PTY bash — "+
				"cwd, environment, functions and history persist across calls. "+
				"Non-interactive only: commands that wait for input (rm -i, vim, "+
				"password prompts) hang until the %v limit, then get ^C. "+
				"One command per host: a concurrent call fails immediately — wait, or "+
				"send ^C via interrupt_remote_command. Never call the same host twice "+
				"in one parallel block (arrival order is not guaranteed). "+
				"Work longer than the limit: nohup CMD > LOG 2>&1 & then poll. "+
				"For file transfer use data_transfer.",
			ssh.DefaultExecTimeout,
		)),
		mcp.WithString("client_name",
			mcp.Required(),
			mcp.Description("Host name from list_remote_clients."),
		),
		mcp.WithString("command", mcp.Required()),
	)

	b.server.AddTool(toolRB, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, ok := req.Params.Arguments.(map[string]any)
		if !ok {
			return mcpError("invalid arguments: expected object"), nil
		}
		clientName, err := getString(args, "client_name", true)
		if err != nil {
			return mcpError(fmt.Sprintf("Invalid parameter: %v. Use list_remote_clients to get available host names.", err)), nil
		}
		command, err := getString(args, "command", true)
		if err != nil {
			return mcpError(fmt.Sprintf("Invalid parameter: %v", err)), nil
		}

		sess, err := b.mgr.Get(clientName)
		if err != nil {
			slog.Warn("MCP client not found", "client", clientName)
			return mcpError(fmt.Sprintf("Client '%s' not found: %v", clientName, err)), nil
		}

		result, err := sess.Exec(command, ssh.DefaultExecTimeout)
		if err != nil {
			return mcpError(fmt.Sprintf("SSH command failed: %v", err)), nil
		}

		output := models.MCPRemoteBashOutput{
			Output:   result.Output,
			ExitCode: result.ExitCode,
			Cwd:      result.Cwd,
		}
		return mcpResult(output)
	})

	// ── interrupt_remote_command ──────────────────────────────
	toolInt := mcp.NewTool("interrupt_remote_command",
		mcp.WithDescription(fmt.Sprintf(
			"Send ^C to the command running on a host. Use when remote_shell reports "+
				"it busy or a command looks stuck. If the command exits within %v the "+
				"session survives and the original remote_shell call returns the partial "+
				"output and exit code; otherwise the shell is reset.",
			ssh.InterruptGrace,
		)),
		mcp.WithString("client_name",
			mcp.Required(),
			mcp.Description("Host name from list_remote_clients."),
		),
	)

	b.server.AddTool(toolInt, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, ok := req.Params.Arguments.(map[string]any)
		if !ok {
			return mcpError("invalid arguments: expected object"), nil
		}
		clientName, err := getString(args, "client_name", true)
		if err != nil {
			return mcpError(fmt.Sprintf("Invalid parameter: %v. Use list_remote_clients to get available host names.", err)), nil
		}

		sess, err := b.mgr.Get(clientName)
		if err != nil {
			slog.Warn("MCP client not found", "client", clientName)
			return mcpError(fmt.Sprintf("Client '%s' not found: %v", clientName, err)), nil
		}

		msg, err := sess.Interrupt()
		if err != nil {
			return mcpError(fmt.Sprintf("Interrupt failed: %v", err)), nil
		}
		return mcpResult(map[string]string{"status": "interrupted", "detail": msg})
	})

	// ── list_remote_clients ───────────────────────────────────
	toolList := mcp.NewTool("list_remote_clients",
		mcp.WithDescription(
			"List enabled remote hosts: " +
				"[{client_name, host, port, user, cwd, safe_rm, shell_type}]."),
	)

	b.server.AddTool(toolList, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		clients := b.mgr.ListEnabled()

		if len(clients) == 0 {
			where := ""
			if b.dashboardURL != "" {
				where = fmt.Sprintf(" at %s", b.dashboardURL)
			}
			return mcpError(fmt.Sprintf(
				"No remote hosts configured yet. Open the RemoteBash dashboard%s "+
					"to add your SSH hosts, then run list_remote_clients again.", where)), nil
		}

		info := make([]models.RemoteClientInfo, 0, len(clients))
		for _, c := range clients {
			info = append(info, models.RemoteClientInfo{
				ClientName: c.Name,
				Host:       c.Host,
				Port:       c.Port,
				User:       c.User,
				Cwd:        c.Cwd,
				SafeRm:     c.SafeRm,
				ShellType:  c.ShellType,
			})
		}
		return mcpResult(info)
	})

	// ── data_transfer ─────────────────────────────────────────
	toolDT := mcp.NewTool("data_transfer",
		mcp.WithDescription(
			"Upload or download a file between this server and a remote host via SFTP."),
		mcp.WithString("client_name",
			mcp.Required(),
			mcp.Description("Host name from list_remote_clients."),
		),
		mcp.WithString("src",
			mcp.Required(),
			mcp.Description("Source path (server side for uploads, remote side for downloads)."),
		),
		mcp.WithString("dst",
			mcp.Required(),
			mcp.Description("Destination path (remote side for uploads, server side for downloads)."),
		),
		mcp.WithString("direction",
			mcp.Description("'local2remote' (upload) or 'remote2local' (download). Default local2remote."),
		),
	)

	b.server.AddTool(toolDT, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, ok := req.Params.Arguments.(map[string]any)
		if !ok {
			return mcpError("invalid arguments: expected object"), nil
		}
		clientName, err := getString(args, "client_name", true)
		if err != nil {
			return mcpError(fmt.Sprintf("Invalid parameter: %v. Use list_remote_clients to get available host names.", err)), nil
		}
		src, err := getString(args, "src", true)
		if err != nil {
			return mcpError(fmt.Sprintf("Invalid parameter: %v", err)), nil
		}
		dst, err := getString(args, "dst", true)
		if err != nil {
			return mcpError(fmt.Sprintf("Invalid parameter: %v", err)), nil
		}
		direction, err := getString(args, "direction", false, "local2remote")
		if err != nil {
			return mcpError(fmt.Sprintf("Invalid parameter: %v. Expected 'remote2local' or 'local2remote'.", err)), nil
		}

		if direction != "remote2local" && direction != "local2remote" {
			return mcpError(fmt.Sprintf("Invalid direction '%s'. Expected 'remote2local' or 'local2remote'.", direction)), nil
		}

		sess, err := b.mgr.Get(clientName)
		if err != nil {
			slog.Warn("MCP client not found", "client", clientName)
			return mcpError(fmt.Sprintf("Client '%s' not found: %v", clientName, err)), nil
		}

		directionLabel := "upload"
		if direction == "remote2local" {
			directionLabel = "download"
		}
		cmdSummary := fmt.Sprintf("[SFTP %s] %s → %s", directionLabel, src, dst)

		t0 := time.Now()
		result, err := sess.Transfer(ctx, src, dst, direction)
		if err != nil {
			elapsed := int(time.Since(t0).Milliseconds())
			b.mgr.LogAudit(clientName, cmdSummary,
				fmt.Sprintf("error: %v", err), -1, direction, elapsed, false)
			return mcpError(fmt.Sprintf("SFTP transfer failed: %v", err)), nil
		}

		b.mgr.LogAudit(clientName, cmdSummary,
			fmt.Sprintf("success: true\nsrc: %s\ndst: %s\nsize_bytes: %d\nduration_ms: %d\nbytes_per_sec: %d",
				result.Src, result.Dst, result.SizeBytes, result.DurationMs, result.BytesPerSec),
			0, direction, result.DurationMs, true)

		output := models.MCPDataTransferOutput{
			Success:     result.Success,
			Direction:   result.Direction,
			Src:         result.Src,
			Dst:         result.Dst,
			SizeBytes:   result.SizeBytes,
			DurationMs:  result.DurationMs,
			BytesPerSec: result.BytesPerSec,
		}
		return mcpResult(output)
	})
}

// ── Helpers ───────────────────────────────────────────────────────────

func getString(args map[string]any, key string, required bool, defaults ...string) (string, error) {
	if args == nil {
		if len(defaults) > 0 {
			return defaults[0], nil
		}
		if required {
			return "", fmt.Errorf("missing required parameter '%s'", key)
		}
		return "", nil
	}
	v, ok := args[key]
	if !ok {
		if len(defaults) > 0 {
			return defaults[0], nil
		}
		if required {
			return "", fmt.Errorf("missing required parameter '%s'", key)
		}
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("parameter '%s' must be a string, got %T", key, v)
	}
	if required && s == "" {
		return "", fmt.Errorf("parameter '%s' must not be empty", key)
	}
	return s, nil
}

func mcpResult(v any) (*mcp.CallToolResult, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("marshal result: %w", err)
	}
	text := string(data)
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			mcp.TextContent{Type: "text", Text: text},
		},
	}, nil
}

func mcpError(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{
			mcp.TextContent{Type: "text", Text: msg},
		},
	}
}
