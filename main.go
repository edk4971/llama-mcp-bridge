package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// EnableStderr controls whether logStderr writes to os.Stderr.
// Set to false to silence stderr logging.
var EnableStderr = true

func logStderr(msg string) {
	if EnableStderr {
		fmt.Fprintln(os.Stderr, msg)
	}
}

type authRoundTripper struct {
	base  http.RoundTripper
	token string
}

func (a *authRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if a.token != "" && req.Header.Get("Authorization") == "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	if a.base == nil {
		return http.DefaultTransport.RoundTrip(req)
	}
	return a.base.RoundTrip(req)
}

// Timeouts for remote calls. A hung remote must not block the stdin loop
// forever.
const (
	listCallTimeout = 30 * time.Second
	callCallTimeout = 2 * time.Minute
)

// toolMapping holds the mapping built when tools/list is served. The bridge
// no longer prefixes tool names (llama.cpp namespaces tools by server
// config), so listed and remote names are identical; the map exists so
// tools/call can resolve names that carry client-side namespacing on top
// of the listed name (e.g. llama.cpp prefixes with the server name).
type toolMapping struct {
	mu       sync.RWMutex
	byListed map[string]string // listed name -> remote name (identity today)
}

func (m *toolMapping) rebuild(remoteNames []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.byListed = make(map[string]string, len(remoteNames))
	for _, rname := range remoteNames {
		m.byListed[rname] = rname
	}
}

// resolve returns the remote tool name for a call name. Resolution tries,
// in order: an exact match, then the longest known listed-name suffix (which
// strips any client-side prefix on top of the listed name). Unknown names
// are returned unchanged — the remote server rejects them with a useful
// error, which we forward to the local client.
func (m *toolMapping) resolve(name string) (remote string, known bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if remote, ok := m.byListed[name]; ok {
		return remote, true
	}
	best := ""
	for listed := range m.byListed {
		if strings.HasSuffix(name, listed) && len(listed) > len(best) {
			best = listed
		}
	}
	if best != "" {
		return m.byListed[best], true
	}
	return name, false
}

// jsonrpcErrorCode extracts a structured error from an arbitrary error
// returned by the remote session. If it is one of the SDK's JSON-RPC
// errors, the code and message are forwarded verbatim (and `data` is
// dropped, since the local codec has no structured content slot we can
// safely reproduce).
func jsonrpcErrorCode(err error, fallbackCode int64) (int64, string) {
	var rpcErr *jsonrpc.Error
	if errors.As(err, &rpcErr) {
		return rpcErr.Code, rpcErr.Message
	}
	return fallbackCode, err.Error()
}

func main() {
	// Positional args: `mcp-bridge <url> [log]` (modern form) or the
	// legacy `mcp-bridge <prefix> <url> [log]`. The bridge no longer
	// prefixes tool names — llama.cpp namespaces tools by server config —
	// so the legacy prefix is accepted for compatibility and ignored.
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "Usage: mcp-bridge <url> [log]")
		os.Exit(1)
	}
	prefix := ""
	urlStr := os.Args[1]
	logEnabled := false
	if strings.Contains(os.Args[1], "://") {
		// Modern form: <url> [log]
		if len(os.Args) > 3 {
			fmt.Fprintln(os.Stderr, "Usage: mcp-bridge <url> [log]")
			os.Exit(1)
		}
		logEnabled = len(os.Args) == 3 && os.Args[2] == "log"
	} else {
		// Legacy form: <prefix> <url> [log]
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "Usage: mcp-bridge <url> [log]")
			fmt.Fprintln(os.Stderr, "legacy form accepted: mcp-bridge <prefix> <url> [log] (prefix is ignored)")
			os.Exit(1)
		}
		if len(os.Args) > 4 {
			fmt.Fprintln(os.Stderr, "Usage: mcp-bridge <url> [log]")
			fmt.Fprintln(os.Stderr, "legacy form accepted: mcp-bridge <prefix> <url> [log] (prefix is ignored)")
			os.Exit(1)
		}
		prefix = os.Args[1]
		urlStr = os.Args[2]
		logEnabled = len(os.Args) == 4 && os.Args[3] == "log"
		fmt.Fprintf(os.Stderr, "[mcp-bridge] ignoring legacy prefix %q; tool names are no longer prefixed (llama.cpp namespaces tools by server config)\n", prefix)
	}

	var logFile *os.File
	var log func(string)
	if logEnabled {
		logPath := os.Getenv("LOGFILE")
		if logPath == "" {
			logPath = "/config/mcp-bridge.log"
		}
		// 0600: the log records full JSON-RPC traffic, so it must not be
		// world-readable.
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err == nil {
			logFile = f
		} else {
			fmt.Fprintf(os.Stderr, "[mcp-bridge] could not open log file %s: %v (logging disabled)\n", logPath, err)
			logEnabled = false
		}
	}
	if logEnabled {
		defer func() {
			if err := logFile.Close(); err != nil {
				logStderr(fmt.Sprintf("[mcp-bridge] log file close failed: %v", err))
			}
		}()
		log = func(s string) {
			if _, err := logFile.WriteString(s + "\n"); err != nil {
				logStderr(fmt.Sprintf("[mcp-bridge] log write failed: %v", err))
			}
		}
	} else {
		log = func(s string) {}
	}

	// Legacy invocation passes a prefix; it is no longer used but stays
	// meaningful as a name for the local server in the initialize reply.
	serverName := prefix
	if serverName == "" {
		serverName = "mcp-bridge"
	}
	transportType := strings.ToLower(os.Getenv("MCP_TRANSPORT"))
	if transportType == "" {
		transportType = "sse"
	}
	token := os.Getenv("MCP_BEARER_TOKEN")
	if token != "" && strings.HasPrefix(urlStr, "http://") {
		// The token would be sent unencrypted. Warn loudly but don't block:
		// plain-HTTP endpoints (e.g. a LAN MCP server) are a legitimate setup
		// the operator may accept.
		logStderr("[mcp-bridge] warning: MCP_BEARER_TOKEN is set and the endpoint uses plain http://; the token will be sent unencrypted")
	}

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "mcp-bridge", Version: "1.0"}, nil)

	// Build HTTP client with Bearer token if provided
	var httpClient *http.Client
	if token != "" {
		httpClient = &http.Client{Transport: &authRoundTripper{base: http.DefaultTransport, token: token}}
	}

	var transport mcp.Transport
	switch transportType {
	case "sse":
		transport = &mcp.SSEClientTransport{Endpoint: urlStr, HTTPClient: httpClient}
	// "http" is accepted as an alias for "streamable" — same code path,
	// kept for compatibility with older configs.
	case "streamable", "http":
		transport = &mcp.StreamableClientTransport{Endpoint: urlStr, DisableStandaloneSSE: true, HTTPClient: httpClient}
	default:
		logStderr(fmt.Sprintf("[mcp-bridge] unknown transport %s", transportType))
		os.Exit(1)
	}

	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		logStderr(fmt.Sprintf("[mcp-bridge] connect failed: %v", err))
		os.Exit(1)
	}
	defer session.Close()

	mapping := &toolMapping{}

	// respond emits a JSON-RPC response to stdout. stdout must carry pure
	// JSON-RPC, so all diagnostics go to stderr.
	respond := func(resp map[string]interface{}) {
		out, err := json.Marshal(resp)
		if err != nil {
			logStderr(fmt.Sprintf("[mcp-bridge] failed to marshal response: %v", err))
			return
		}
		s := string(out)
		log("OUT:" + s)
		if _, err := fmt.Println(s); err != nil {
			logStderr(fmt.Sprintf("[mcp-bridge] stdout write failed: %v", err))
		}
	}

	// respondError sends a JSON-RPC error response, if the request had an id
	// (notifications must not be answered per JSON-RPC).
	respondError := func(id interface{}, code int64, message string) {
		if id == nil {
			return
		}
		respond(map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      id,
			"error": map[string]interface{}{
				"code":    code,
				"message": message,
			},
		})
	}

	scanner := bufio.NewScanner(os.Stdin)
	// Buffer up to 10MB per line: JSON-RPC frames are much larger than the
	// 64KB default. A larger frame still errors loudly instead of silently
	// exiting.
	scanner.Buffer(make([]byte, 0, 1024*1024), 10*1024*1024)

	// Scan stdin on a separate goroutine so the main loop can return
	// immediately on SIGINT/SIGTERM. On a signal, main returns, the
	// deferred session.Close() runs (tearing down the remote session) and
	// the process exits 0. The handler is unregistered on the first signal,
	// so a second one force-quits.
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	type scanResult struct {
		line []byte
		eof  bool
		err  error
	}
	lineCh := make(chan scanResult, 1)
	go func() {
		for scanner.Scan() {
			lineCh <- scanResult{line: scanner.Bytes()}
		}
		lineCh <- scanResult{eof: true, err: scanner.Err()}
	}()

	for {
		var line []byte
		select {
		case <-sigCh:
			signal.Stop(sigCh)
			return
		case res := <-lineCh:
			if res.eof {
				if res.err != nil {
					logStderr(fmt.Sprintf("[mcp-bridge] stdin error: %v", res.err))
					os.Exit(1)
				}
				return
			}
			line = res.line
		}

		log("IN:" + string(line))

		if len(line) == 0 {
			continue
		}

		var req map[string]interface{}
		if err := json.Unmarshal(line, &req); err != nil {
			// Per JSON-RPC, an unparseable request is answered with a
			// Parse error and a null id.
			respond(map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      nil,
				"error": map[string]interface{}{
					"code":    jsonrpc.CodeParseError,
					"message": "parse error",
				},
			})
			continue
		}

		id := req["id"]
		method, _ := req["method"].(string)
		isNotification := id == nil || method == ""

		switch method {
		case "initialize":
			if isNotification {
				continue
			}
			resp := map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]interface{}{
					// Deliberate: always reply 2024-11-05, the version the local
					// client (llama.cpp) requests. The bridge does not negotiate
					// protocol versions on the local stdio side; the remote session
					// negotiates its own version independently.
					"protocolVersion": "2024-11-05",
					"capabilities": map[string]interface{}{
						"tools": map[string]interface{}{"listChanged": false},
					},
					"serverInfo": map[string]interface{}{
						"name":    serverName,
						"version": "1.0",
					},
				},
			}
			respond(resp)
		case "tools/list":
			if isNotification {
				continue
			}
			listCtx, cancel := context.WithTimeout(ctx, listCallTimeout)
			// Use the SDK's paginating iterator — session.ListTools(ctx, nil)
			// fetches only the first page, silently truncating the list on
			// servers with more than one page.
			//
			// Note: when the remote negotiates protocol >= 2026-07-28 the SDK
			// may serve list results from an in-process TTL cache (SEP-2549).
			// No public bypass exists, so a repeated tools/list may be served
			// from cache within the advertised TTL. Acceptable here — none of
			// the known targets negotiate that version.
			var tools []*mcp.Tool
			listErr := error(nil)
			for t, err := range session.Tools(listCtx, nil) {
				if err != nil {
					listErr = err
					break
				}
				if t != nil {
					tools = append(tools, t)
				}
			}
			cancel()
			if listErr != nil {
				code, msg := jsonrpcErrorCode(listErr, jsonrpc.CodeInternalError)
				respondError(id, code, fmt.Sprintf("tools/list failed: %s", msg))
				continue
			}
			remoteNames := make([]string, 0, len(tools))
			// Marshal the remote Tool structs verbatim so outputSchema,
			// title, annotations, icons and _meta survive the trip.
			toolsOut := make([]interface{}, 0, len(tools))
			for _, t := range tools {
				remoteNames = append(remoteNames, t.Name)
				toolsOut = append(toolsOut, t)
			}
			mapping.rebuild(remoteNames)

			resp := map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]interface{}{
					"tools": toolsOut,
				},
			}
			respond(resp)
		case "tools/call":
			if isNotification {
				continue
			}
			params, ok := req["params"].(map[string]interface{})
			if !ok {
				respondError(id, jsonrpc.CodeInvalidParams, "invalid params: expected object")
				continue
			}
			name, _ := params["name"].(string)
			if name == "" {
				respondError(id, jsonrpc.CodeInvalidParams, "invalid params: missing tool name")
				continue
			}
			// Unknown names are passed to the remote, which rejects them
			// with a useful error.
			remoteName, _ := mapping.resolve(name)
			callCtx, cancel := context.WithTimeout(ctx, callCallTimeout)
			res, err := session.CallTool(callCtx, &mcp.CallToolParams{
				Name:      remoteName,
				Arguments: params["arguments"],
			})
			cancel()
			if err != nil {
				code, msg := jsonrpcErrorCode(err, jsonrpc.CodeInternalError)
				respondError(id, code, msg)
				continue
			}
			result := map[string]interface{}{
				"content": res.Content,
				"isError": res.IsError,
			}
			// Forward the remote's structured output and metadata — tools
			// returning them would otherwise lose data for the local client.
			if res.StructuredContent != nil {
				result["structuredContent"] = res.StructuredContent
			}
			if len(res.Meta) > 0 {
				result["_meta"] = res.Meta
			}
			resp := map[string]interface{}{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  result,
			}
			respond(resp)
		default:
			// Notifications and empty methods are silently dropped, per
			// JSON-RPC. Unknown methods with an id get a -32601.
			if !isNotification {
				respondError(id, jsonrpc.CodeMethodNotFound, "method not found")
			}
		}
	}
}
