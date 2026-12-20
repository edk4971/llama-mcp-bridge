# Refactor plan – llama-mcp-bridge → official go-sdk

Goal: keep external CLI / env contract identical, produce a single static binary that can be launched as a subprocess by llama.cpp / localai. Replace hand-rolled transport code with `github.com/modelcontextprotocol/go-sdk/mcp` v1.8.0.

## Current interface to preserve
```
mcp-bridge <url> [log]                 # modern form
mcp-bridge <prefix> <url> [log]        # legacy form (prefix ignored, accepted for compatibility)
MCP_TRANSPORT=sse|streamable|http   # default sse
MCP_BEARER_TOKEN=...
```
Binary reads JSON-RPC from stdin, writes to stdout, logs to stderr.

## Architecture
* Local side: SDK `mcp.Server` on `mcp.StdioTransport`. This is the stdio interface llama.cpp sees.
* Remote side: SDK `mcp.Client` connected to remote server via transport chosen by env.
* Proxy layer: local server does not implement real tools; it forwards:
  - `tools/list` → remote `session.ListTools`, prefix names `prefix_<name>`
  - `tools/call` → strip prefix, forward `session.CallTool`
  - `initialize` / `server/discover` / notifications passed through
  SDK handles session ID, MCP-Protocol-Version, Last-Event-ID, modern per-request headers.

## Steps

### 1. Bootstrap & args parsing
* Parse `os.Args[1]` prefix, `os.Args[2]` url.
* Read `MCP_TRANSPORT`, default `sse`. Read `MCP_BEARER_TOKEN`.
* Build remote transport:
  - sse → `mcp.SSETransport{URL, Headers}`
  - streamable/http → `mcp.StreamableHTTPTransport{URL, Headers}`
  Inject Authorization header if token present.

### 2. Remote client connection
* `client := mcp.NewClient(&mcp.Implementation{Name:"mcp-bridge",Version:"1.0"}, nil)`
* `session, err := client.Connect(ctx, transport, nil)`
* Keep session for lifetime; SDK manages Mcp-Session-Id, protocol version negotiation, resumability.

### 3. Local server & proxy
* `localServer := mcp.NewServer(&mcp.Implementation{Name:"mcp-bridge-proxy",Version:"1.0"}, nil)`
* Implement dynamic tool proxy:
  - On `ListTools` from local client, call `session.ListTools`, rename tools with prefix, cache mapping.
  - On `CallTool`, strip prefix and call `session.CallTool`.
* Run `localServer.Run(ctx, &mcp.StdioTransport{})`

### 4. Name-spacing
Preserve existing prefix behavior. Prefix applied on list response, stripped on call.

### 5. Session teardown
Close `session.Close()` on shutdown; SDK performs DELETE for session-era servers. No manual DELETE needed.

## SDK advantages vs current code
* Correct modern header sentinel `=?base64?{b64}?=`
* Proper era detection, per-request `_meta` propagation
* Last-Event-ID resumability for Streamable HTTP
* Mandatory MCP-Protocol-Version on first request
* Server/discover handling, Mcp-Method/Name/Param-* mirroring
* Session creation/teardown handled by SDK

## Deliverables
* Rewrite `main.go` using go-sdk imports
* Keep binary name `mcp-bridge`, static build with `-ldflags="-w -s"`
* Update README to note SDK v1.8.0, transport support
* Validation: unit test with local server, integration with real SSE/Streamable endpoints, ensure stdout clean, stderr logs only

> **Status: migration complete.** The code now uses go-sdk v1.9.1 for the remote client. The remaining work is in "Code issues to fix (main.go)" below.

## Validation checklist
- [x] Binary accepts same args/env — verified 2026-12-20 (all targets)
- [x] tools/list returns prefix_<name> — verified across all 5 targets in mcp.json
- [x] tools/call forwards correctly — verified streamable (wikipedia, minecraft-mcp, lyrion x2, homeassistant x2)
- [~] Works with SSE and Streamable HTTP — streamable fully verified; SSE verified for initialize + tools/list (crawl4ai, with bearer token) but not tools/call (intentionally excluded)
- [~] Bearer token passed through — verified at initialize/tools/list over SSE (crawl4ai, token accepted by server); not verified on tools/call
- [x] Stderr only, stdout is pure JSON-RPC — verified in every test (stdout contained only JSON-RPC responses)

## Code issues to fix (main.go)

Source: dependency/code review, 2026-12-20. Statuses checked against actual 2026-12-20 testing. Ordered P0 (correctness/silent failures — do first) → P1 (fidelity & security) → P2 (document & minor).

### P0 — silent wrongness or hangs — DONE 2026-12-20 (uncommitted)
- [x] `tools/list` / `tools/call` / JSON-parse failures cause silent `continue` — no JSON-RPC error response; the local client waits forever. Now responds `-32700` (parse) / `-32601` (unknown method) / `-32602` (bad params) / `-32603` (internal); notifications dropped silently, parse errors answered with `id: null`. Verified against wikipedia (streamable)
- [x] No timeouts on remote calls (`ListTools`/`CallTool`); bounded via `listCallTimeout` (30s) and `callCallTimeout` (2min)
- [x] Prefix-stripping ambiguity / double prefix: the bridge no longer prefixes tool names at all (user decision 2026-12-20 — llama.cpp already namespaces tools by server config `<serverName>_<name>`). Tools are listed with remote names unchanged; `tools/call` resolves incoming names through a cached map (exact match, then longest-known-suffix), which handles llama.cpp's `<serverName>_` display prefix. Verified live on both streamable targets (wikipedia + minecraft): modern form, legacy form, exact remote name, and `<serverName>_` display shape all return real results. Legacy `<prefix>` arg is accepted, ignored, and announced on stderr so existing mcp.json configs keep working.
- [x] `bufio.Scanner` 64KB line cap silently ends the stdin scan on a long frame — buffer raised to 10MB with `scanner.Err()` handled loudly. Verified with a 2MB line

### P1 — fidelity & security
- [x] `tools/list` fetches only the first page (no cursor/pagination); servers with more than one page silently truncate the tool list — now uses the SDK's paginating `session.Tools(ctx, nil)` iterator, which follows cursors across pages. Verified against the streamable targets (wikipedia + minecraft).
- [x] `tools/call` drops remote `structuredContent` and `_meta` — tools returning structured output lose that data for the local client — now forwards both (`result.structuredContent` and `result._meta`). Verified live on both targets (minecraft returns `structuredContent: {"result": "[]"}` and `_meta.io.modelcontextprotocol/serverInfo`).
- [x] `tools/list` drops `outputSchema` / `title` / `annotations` / `icons` / `_meta` — now marshals the remote `*mcp.Tool` structs verbatim, so every field the remote advertises survives the trip. Verified: tools/list returns `['description', 'inputSchema', 'name', 'outputSchema']` on both targets.
- [x] `tools/list` is served from the SDK's TTL cache — stale/cached list can be served across calls — documented in code. There is no public API to bypass the SDK's in-process cache (SEP-2549), and the cache only engages when the remote negotiates protocol ≥ 2026-07-28, which none of the known targets do (they negotiate 2024-11-05-era versions). The note is in the `tools/list` case so the limitation is visible.
- [x] No signal handling: SIGTERM/SIGINT orphans the remote session (deferred `session.Close()` never runs) — stdin is now scanned on a goroutine and the main loop selects on a signal channel; on SIGINT/SIGTERM the loop returns immediately and deferred `session.Close()` runs (tearing down the remote session). The handler is unregistered on the first signal so a second one force-quits. Verified live: SIGTERM and SIGINT each exit rc=0, and stdin EOF also exits rc=0.
- [x] Bearer token is forwarded to any scheme (`http:` included) with no warning — now warns on stderr when a token is set against a plain-`http://` endpoint (does not block; LAN plain-HTTP is a legitimate setup). Verified live (http triggers the warning, https stays quiet).
- [x] Log file is created 0644 (world-readable) while recording full JSON-RPC traffic — now 0600, and write errors are reported to stderr on each failure (write and close). Verified live: `/tmp/log_perms.log` comes out `-rw-------`.

### P2 — document & minor
- [x] `initialize` reply hardcodes `protocolVersion: 2024-11-05` — documented in the reply's code comment (llama.cpp compatibility; the bridge does not negotiate protocol versions on the local stdio side). Deliberately not derived from the client hello.
- [x] `MCP_TRANSPORT=http` duplicates `streamable` semantics — now has a comment explaining it's the same code path, kept for compatibility with older configs.
- [ ] No `--version` — skipped (not needed by the CLI contract; can be added later if requested)
- [x] Dead `if out, _ := json.Marshal(resp); true` conditional; marshal errors and stdout write errors ignored — already fixed in P0 (marshal and stdout write errors are logged to stderr).
