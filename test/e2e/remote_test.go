package e2e

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ZeroPointSix/metamcp-cli/test/fakeserver"
)

// A separate HTTP peer exercises the built binary and official SDK. It does
// not use the project's MetaMCP fixture or evaluate client-supplied scripts.
func TestRemote(t *testing.T) {
	for _, mode := range []string{"portal", "hyphen", "ordinary"} {
		t.Run(mode, func(t *testing.T) {
			var requests, closed, calls, lists atomic.Int32
			portal := mode != "ordinary"
			advertised := func(n string) string {
				if mode == "hyphen" {
					return strings.ReplaceAll(n, "_", "-")
				}
				return n
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h := r.Header
				if h.Get("Authorization") != "Bearer test-bearer" || h.Get("X-API-Key") != "" || (portal && (h.Get("CF-Access-Client-Id") != "test-id" || h.Get("CF-Access-Client-Secret") != "test-secret")) || (!portal && h.Get("CF-Access-Client-Id") != "") {
					t.Error("wrong authentication headers")
					w.WriteHeader(401)
					return
				}
				if r.Method == "DELETE" {
					closed.Add(1)
					w.WriteHeader(204)
					return
				}
				var req struct {
					ID     any
					Method string
					Params struct {
						Name      string
						Cursor    string
						Arguments json.RawMessage
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				if req.Method != "initialize" && h.Get("Mcp-Session-Id") != "sid" {
					t.Error("lost MCP session")
				}
				var result any
				switch req.Method {
				case "initialize":
					requests.Add(1)
					w.Header().Set("Mcp-Session-Id", "sid")
					result = json.RawMessage(`{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"sample","version":"1"}}`)
				case "notifications/initialized":
					w.WriteHeader(202)
					return
				case "tools/list":
					if req.Params.Cursor == "" {
						lists.Add(1)
					}
					names := []string{"example.read"}
					resp := map[string]any{}
					if portal {
						if req.Params.Cursor == "" {
							names = []string{"portal_codemode_search"}
							resp["nextCursor"] = "more"
						} else {
							names = []string{"portal_codemode_execute", "portal_list_servers"}
						}
					}
					var defs []any
					for _, n := range names {
						defs = append(defs, map[string]any{"name": advertised(n), "inputSchema": map[string]string{"type": "object"}})
					}
					resp["tools"] = defs
					result = resp
				case "notifications/cancelled":
					w.WriteHeader(http.StatusAccepted)
					return
				case "tools/call":
					calls.Add(1)
					rawArgs := bytes.TrimSpace(req.Params.Arguments)
					if len(rawArgs) == 0 || rawArgs[0] != '{' {
						t.Errorf("tools/call %s: expected JSON object arguments, got %q", req.Params.Name, string(rawArgs))
					}
					var a map[string]string
					if err := json.Unmarshal(rawArgs, &a); err != nil {
						t.Errorf("tools/call %s: invalid arguments %q: %v", req.Params.Name, string(rawArgs), err)
					}
					code := a["code"]
					if strings.Contains(code, "slowFixture") {
						select {
						case <-r.Context().Done():
							return
						case <-time.After(6 * time.Second):
							t.Error("client did not cancel the call")
							return
						}
					}
					if strings.Contains(code, "cpuFixture") {
						result = json.RawMessage(`{"isError":true,"content":[{"type":"text","text":"Worker exceeded CPU time limit"}]}`)
						break
					}
					if strings.Contains(code, "largeFixture") {
						if !strings.Contains(code, strings.Repeat("x", 1<<20)) {
							t.Error("1 MiB payload cut short")
						}
						if strings.HasPrefix(code, "/* @codemode") {
							result = json.RawMessage(`{"content":[{"type":"text","text":"{\"mcli\":1,\"value\":1048576}"}]}`)
						} else {
							result = json.RawMessage(`{"content":[{"type":"text","text":"1048576"}]}`)
						}
						break
					}
					if strings.Contains(code, "failFixture") || a["arg"] == "failFixture" {
						msg := strings.Join([]string{"ReferenceError: Unknown tool: github__get_me", h.Get("Authorization"), h.Get("CF-Access-Client-Id"), h.Get("CF-Access-Client-Secret")}, " ")
						result = map[string]any{"isError": true, "content": []any{map[string]string{"type": "text", "text": msg}}}
						break
					}
					result = json.RawMessage(`{"content":[{"type":"text","text":"{\"value\":42}"}]}`)
					switch req.Params.Name {
					case advertised("portal_codemode_search"):
						if len(a) != 1 || !strings.Contains(code, "codemode.tools()") {
							t.Error("unexpected search program")
						}
						if strings.Contains(code, `"category":"github"`) || strings.Contains(code, `"names":["github_get_me"]`) {
							result = json.RawMessage(`{"content":[],"structuredContent":{"count":1,"tools":[{"name":"github_get_me","inputSchema":{"type":"object"}}]}}`)
							break
						}
						if !strings.Contains(code, `a\"b`) {
							t.Error("unescaped query or unexpected child filter")
						}
						result = json.RawMessage(`{"content":[],"structuredContent":{"count":0,"total":0,"tools":[]}}`)
					case advertised("portal_codemode_execute"):
						if code == "async () => 42" && len(a) == 1 {
							break
						}
						if !strings.Contains(code, "mcli:1") {
							t.Error("missing typed portal response")
						}
						result = json.RawMessage(`{"content":[{"type":"text","text":"{\"mcli\":1,\"value\":42}"}]}`)
						if len(a) != 1 || !strings.HasPrefix(code, "/* @codemode unwrap-mcp-results */ async () => {") || !(strings.Contains(code, "codemode.example_read") || strings.Contains(code, "tools.github.get_me")) {
							t.Error("unexpected execute program")
						}
					case advertised("portal_list_servers"):
						if len(a) != 0 {
							t.Error("unexpected parameters")
						}
					case "example.read":
						if a["arg"] != "hello" {
							t.Error("missing input")
						}
					default:
						t.Error("wrong tool name")
					}
				default:
					t.Errorf("unexpected method %q", req.Method)
					w.WriteHeader(400)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			}))
			defer srv.Close()
			e := newEnv(t, "MCLI_API_KEY=", "MCLI_URL="+srv.URL+"/mcp", "MCLI_BEARER_TOKEN=test-bearer")
			if portal {
				e.vars = append(e.vars, "MCLI_CF_CLIENT_ID=test-id", "MCLI_CF_CLIENT_SECRET=test-secret")
				e.mustOK("", "config", "import", "--portal")
				e.vars = append(e.vars, "MCLI_CF_CLIENT_ID=", "MCLI_CF_CLIENT_SECRET=", "MCLI_BEARER_TOKEN=", "MCLI_URL=", "MCLI_API_KEY=stale")
				before := requests.Load()
				if errCode(e.run("", "tools")) != "E_CONFIG" || requests.Load() != before {
					t.Fatal("ambient API key must not be mixed with saved portal configuration")
				}
				e.vars = append(e.vars, "MCLI_API_KEY=")
				e.mustOK("", "search", `a"b`)
				e.mustOK("return await codemode.example_read({});", "execute", "-")
				e.mustOK("", "call", "portal-list-servers")
				if calls.Load() != 3 {
					t.Fatal("expected three distinct calls")
				}
				facades := e.mustOK("", "tools", "--category", "portal").json["data"].(map[string]any)
				if facades["count"] != float64(3) || calls.Load() != 3 {
					t.Fatal("facade category must use the local list")
				}
				if !strings.Contains(e.mustOK("", "tools", "--category", "github").stdout, "github_get_me") {
					t.Fatal("child category missing")
				}
				if !strings.Contains(e.mustOK("", "schema", "", " github_get_me ", "github_get_me").stdout, "inputSchema") {
					t.Fatal("child schema missing")
				}
				e.mustOK("", "call", "portal-codemode-execute", "--code", "async () => 42")
				e.mustOK("return await tools.github.get_me({});", "execute", "-")
				if calls.Load() != 7 {
					t.Fatal("wrong number of portal calls")
				}
				// Daemon should have reused one session and cached tools/list across all 8 commands above.
				if got := requests.Load(); got != 2 {
					t.Fatalf("portal initialize count = %d, want 2 (1 import + 1 shared daemon)", got)
				}
				if got := lists.Load(); got != 2 {
					t.Fatalf("portal tools/list count = %d, want 2 (1 import + 1 cached daemon)", got)
				}
				if st := e.mustOK("", "daemon", "status").json["data"].(map[string]any); st["running"] != true {
					t.Fatalf("expected portal daemon running, got %v", st)
				}
				if mode == "portal" {
					if r := e.mustOK("", "search", "--category", "github", "--note", "intent"); !strings.Contains(r.stdout, "github_get_me") || !strings.Contains(r.stdout, "W_NOTE_IGNORED") {
						t.Fatalf("category-only search: %s", r.stdout)
					}
					before := calls.Load()
					large := `const largeFixture="` + strings.Repeat("x", 1<<20) + `"; return largeFixture.length;`
					if e.mustOK(large, "execute", "-").json["data"] != float64(1<<20) {
						t.Fatal("wrong large script response")
					}
					args, _ := json.Marshal(map[string]string{"code": "async () => {" + large + "}"})
					e.mustOK(string(args), "call", "portal-codemode-execute", "-")
					if calls.Load() != before+2 || requests.Load() != 2 {
						t.Fatal("large calls did not reuse the daemon")
					}
					if r := e.run(`return "`+strings.Repeat("<", 2<<20)+`"`, "execute", "-"); errCode(r) != "E_USAGE" || !strings.Contains(r.stdout, "8 MiB") || calls.Load() != before+2 {
						t.Fatalf("IPC size guard: %s", r.stdout)
					}
					if r := e.run(`return cpuFixture()`, "execute", "-", "--timeout", "100s", "--note", "intent"); r.exit != 4 || errCode(r) != "E_TIMEOUT" || !strings.Contains(r.stdout, "W_NOTE_IGNORED") || !strings.Contains(r.stdout, "W_PORTAL_TIMEOUT") {
						t.Fatalf("portal CPU limit: %s", r.stdout)
					}
					start := time.Now()
					r := e.run(`return slowFixture()`, "execute", "-", "--timeout", "2s")
					elapsed := time.Since(start)
					t.Logf("daemon deadline: %v, exit %d", elapsed, r.exit)
					if r.exit != 4 || errCode(r) != "E_TIMEOUT" || elapsed < 1800*time.Millisecond || elapsed > 4*time.Second || calls.Load() != before+4 {
						t.Fatalf("deadline or replay: %v %s", elapsed, r.stdout)
					}
				}
			} else {
				e.mustOK("", "schema", "", " example.read ", "example.read")
				if errCode(e.run("", "schema", "  ")) != "E_USAGE" {
					t.Fatal("blank name accepted")
				}
				if !strings.Contains(e.mustOK("", "search", "read").stdout, "example.read") {
					t.Fatal("missing result")
				}
				if !strings.Contains(e.mustOK(`{"arg":"hello"}`, "call", "example.read", "-", "--timeout", "10s").stdout, "42") {
					t.Fatal("missing tool result")
				}
				if errCode(e.run("return 42;", "execute", "-")) != "E_FACADE" || calls.Load() != 1 {
					t.Fatal("must not emulate Code Mode locally")
				}
				if errCode(e.run("[]", "call", "example.read", "-")) != "E_USAGE" {
					t.Fatal("invalid arguments accepted")
				}
				if got := requests.Load(); got != 1 {
					t.Fatalf("ordinary initialize count = %d, want 1 (shared daemon)", got)
				}
			}
			before := calls.Load()
			var failure result
			if portal {
				failure = e.run("return failFixture();", "execute", "-")
			} else {
				failure = e.run(`{"arg":"failFixture"}`, "call", "example.read", "-")
			}
			if errCode(failure) != "E_FACADE" || !strings.Contains(failure.stdout, "ReferenceError") || calls.Load() != before+1 {
				t.Fatal("lost error detail or performed an extra call")
			}
			for _, s := range []string{"test-bearer", "test-id", "test-secret"} {
				if strings.Contains(failure.stdout+failure.stderr, s) {
					t.Error("credential echoed in error")
				}
			}
			for _, args := range [][]string{{"tools"}, {"doctor"}, {"config", "show"}} {
				r := e.mustOK("", args...)
				for _, v := range []string{"test-id", "test-secret", "test-bearer"} {
					if strings.Contains(r.stdout+r.stderr, v) {
						t.Fatal("auth material in output")
					}
				}
			}
			e.mustOK("", "daemon", "stop")
			if requests.Load() == 0 || closed.Load() != requests.Load() {
				t.Fatalf("expected one DELETE per initialized session: init=%d closed=%d", requests.Load(), closed.Load())
			}
			// Explicit --no-daemon keeps per-invocation initialize/DELETE behavior.
			initBefore := requests.Load()
			closeBefore := closed.Load()
			e.mustOK("", "--no-daemon", "tools")
			if requests.Load() != initBefore+1 || closed.Load() != closeBefore+1 {
				t.Fatalf("--no-daemon should open and DELETE its own session: init %d->%d closed %d->%d", initBefore, requests.Load(), closeBefore, closed.Load())
			}
		})
	}
}

func TestPortalWrapperHelp(t *testing.T) {
	e := newEnv(t, "MCLI_PROGRAM_NAME=metamcp")
	for _, cmd := range [][]string{{"--help"}, {"execute", "--help"}, {"schema", "--help"}, {"search", "--help"}, {"tools", "--help"}} {
		out, err := e.command("", cmd...).Output()
		if err != nil || strings.Contains(string(out), "mcli ") || !strings.Contains(string(out), "metamcp ") || !strings.Contains(string(out), "CF portal") {
			t.Errorf("%v: %v %s", cmd, err, out)
		}
	}
}

func TestPortalDaemonRefreshesToolsOnMissAndIsolatesCredentials(t *testing.T) {
	var hasNewTool atomic.Bool
	var initCount, listCount, callCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			w.WriteHeader(204)
			return
		}
		var req struct {
			ID     any
			Method string
			Params struct {
				Name string
			}
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var result any
		switch req.Method {
		case "initialize":
			initCount.Add(1)
			w.Header().Set("Mcp-Session-Id", "sid-"+r.Header.Get("Authorization"))
			result = json.RawMessage(`{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"portal","version":"1"}}`)
		case "notifications/initialized":
			w.WriteHeader(202)
			return
		case "tools/list":
			listCount.Add(1)
			defs := []any{map[string]any{"name": "portal_list_servers", "inputSchema": map[string]string{"type": "object"}}}
			if hasNewTool.Load() {
				defs = append(defs, map[string]any{"name": "portal_extra", "inputSchema": map[string]string{"type": "object"}})
			}
			result = map[string]any{"tools": defs}
		case "tools/call":
			callCount.Add(1)
			result = json.RawMessage(`{"content":[{"type":"text","text":"{\"ok\":true}"}]}`)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer srv.Close()

	e1 := newEnv(t, "MCLI_API_KEY=", "MCLI_URL="+srv.URL+"/mcp", "MCLI_BEARER_TOKEN=tok-one")
	e1.mustOK("", "call", "portal_list_servers")
	e1.mustOK("", "call", "portal_list_servers")
	if initCount.Load() != 1 || listCount.Load() != 1 || callCount.Load() != 2 {
		t.Fatalf("expected cached session: init=%d list=%d call=%d", initCount.Load(), listCount.Load(), callCount.Load())
	}
	// Newly advertised tool should trigger one tools/list refresh instead of stale E_TOOL_NOT_FOUND.
	hasNewTool.Store(true)
	e1.mustOK("", "call", "portal_extra")
	if initCount.Load() != 1 || listCount.Load() != 2 || callCount.Load() != 3 {
		t.Fatalf("expected single refresh on miss: init=%d list=%d call=%d", initCount.Load(), listCount.Load(), callCount.Load())
	}
	// Different bearer credential must isolate to its own daemon session.
	e2 := newEnv(t, "MCLI_API_KEY=", "MCLI_URL="+srv.URL+"/mcp", "MCLI_BEARER_TOKEN=tok-two")
	e2.vars[1] = e1.vars[1] // share same MCLI_RUNTIME_DIR
	e2.mustOK("", "call", "portal_list_servers")
	if initCount.Load() != 2 {
		t.Fatalf("expected separate daemon per credential, init=%d", initCount.Load())
	}
}

func TestCallInputAndDeadline(t *testing.T) {
	e := newEnv(t)
	if r := e.run("", "call", "execute", "--timeout", "0"); errCode(r) != "E_USAGE" {
		t.Fatal("zero timeout accepted")
	}
	if r := e.run(strings.Repeat(" ", 256*1024+1), "call", "execute", "-"); errCode(r) != "E_USAGE" || !strings.Contains(r.stdout, "JSON arguments") || strings.Contains(r.stdout, "E_SCRIPT") {
		t.Fatal("incorrect JSON size error")
	}
	if e.srv.Created.Load() != 0 {
		t.Fatal("invalid arguments must not open sessions")
	}
	if r := e.run("", "call", "execute", "--timeout", "1ns"); errCode(r) != "E_TIMEOUT" {
		t.Fatalf("expected client deadline, got %s", errCode(r))
	}
}

func TestDirectMetaCatalog(t *testing.T) {
	for _, mode := range []string{"key", "bearer"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			// Mount the SDK fixture at a different path, authenticating before dispatch.
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode == "bearer" {
					if r.Header.Get("Authorization") != "Bearer "+"fixture" || r.Header.Get("X-API-Key") != "" {
						w.WriteHeader(401)
						return
					}
					r.Header.Set("X-API-Key", e.srv.APIKey)
				}
				r.URL.Path = fakeserver.Path
				e.srv.HTTP.Config.Handler.ServeHTTP(w, r)
			}))
			defer srv.Close()
			e.vars = append(e.vars, "MCLI_URL="+srv.URL+"/mcp")
			if mode == "bearer" {
				e.vars = append(e.vars, "MCLI_API_KEY=", "MCLI_BEARER_TOKEN=fixture")
			}
			if n := e.mustOK("", "tools").json["data"].(map[string]any)["count"]; n != float64(5) {
				t.Fatal("incomplete catalog")
			}
			if r := e.mustOK("", "tools", "--category", "github", "--declarations"); !strings.Contains(r.stdout, "github__get_me") || !strings.Contains(r.stdout, "declaration") {
				t.Fatal("missing child declarations")
			}
			got := e.mustOK("", "schema", "github.get_me", " github__get_me ", "").json["data"].(map[string]any)["tools"].([]any)
			if len(got) != 1 || got[0].(map[string]any)["inputSchema"] == nil {
				t.Fatal("missing or duplicate schema")
			}
			if r := e.run("", "schema", "VPS__run_script"); errCode(r) != "E_TOOL_NOT_FOUND" || !strings.Contains(r.stdout, "VPS__run-script") {
				t.Fatal("missing suggestion")
			}
			e.mustOK("", "schema", "execute")
			e.mustOK("", "daemon", "stop")
			if e.srv.Created.Load() != 1 || e.srv.Deleted.Load() != 1 || e.srv.Executes.Load() != 4 {
				t.Fatalf("daemon mode: created=%d deleted=%d executes=%d, want 1/1/4", e.srv.Created.Load(), e.srv.Deleted.Load(), e.srv.Executes.Load())
			}
			// Explicit --no-daemon keeps per-invocation connections.
			e.mustOK("", "--no-daemon", "tools")
			if e.srv.Created.Load() != 2 || e.srv.Deleted.Load() != 2 || e.srv.Executes.Load() != 5 {
				t.Fatalf("--no-daemon mode: created=%d deleted=%d executes=%d, want 2/2/5", e.srv.Created.Load(), e.srv.Deleted.Load(), e.srv.Executes.Load())
			}
		})
	}
}

func TestUnboundCredentialsNeverReachSavedEndpoint(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	for _, tc := range []struct {
		name string
		vars []string
	}{
		{"bearer", []string{"MCLI_BEARER_TOKEN=fixture-bearer"}},
		{"access", []string{"MCLI_CF_CLIENT_ID=fixture-id", "MCLI_CF_CLIENT_SECRET=fixture-secret"}},
		{"partial", []string{"MCLI_CF_CLIENT_SECRET=fixture-secret"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, "MCLI_URL=", "MCLI_API_KEY=")
			url := srv.URL + "/metamcp/default/mcp"
			e.mustOK("fixture-key\n", "config", "set", "--url", url, "--api-key-stdin", "--no-verify")
			e.vars = append(e.vars, tc.vars...)
			for _, args := range [][]string{{"tools"}, {"tools", "--url", url}} {
				r := e.run("", args...)
				if errCode(r) != "E_CONFIG" || !strings.Contains(r.stdout, "MCLI_URL") || strings.Contains(r.stdout+r.stderr, "fixture-") {
					t.Errorf("expected a safe configuration failure; got %s", errCode(r))
				}
			}
		})
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("unbound credentials caused %d HTTP requests", n)
	}
}

func TestRejectRedirectAndPartialAuth(t *testing.T) {
	var hit atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit.Store(true) }))
	defer other.Close()
	var status atomic.Int32
	status.Store(302)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/location-marker", int(status.Load()))
	}))
	defer srv.Close()
	e := newEnv(t, "MCLI_API_KEY=", "MCLI_URL="+srv.URL, "MCLI_CF_CLIENT_ID=test-id")
	if errCode(e.run("", "tools")) != "E_CONFIG" {
		t.Fatal("partial header pair accepted")
	}
	e.vars = append(e.vars, "MCLI_CF_CLIENT_SECRET=test-secret", "MCLI_BEARER_TOKEN=test-bearer")
	for _, code := range []int{302, 307} {
		status.Store(int32(code))
		r := e.run("", "tools")
		if errCode(r) != "E_AUTH" || r.exit != 3 || !strings.Contains(r.stdout, strconv.Itoa(code)+" redirect not followed") || strings.Contains(r.stdout+r.stderr, "location-marker") || hit.Load() {
			t.Errorf("redirect %d: got %s exit %d, followed=%v", code, errCode(r), r.exit, hit.Load())
		}
	}
}
