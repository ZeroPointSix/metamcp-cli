package e2e

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ZeroPointSix/metamcp-cli/test/fakeserver"
)

// A separate HTTP peer exercises the built binary and official SDK. It does
// not use the project's MetaMCP fixture or evaluate client-supplied scripts.
func TestRemote(t *testing.T) {
	for _, mode := range []string{"portal", "hyphen", "ordinary"} {
		t.Run(mode, func(t *testing.T) {
			var requests, closed, calls atomic.Int32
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
						Arguments map[string]string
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
				case "tools/call":
					calls.Add(1)
					a := req.Params.Arguments
					code := a["code"]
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
					case advertised("portal_codemode_execute"):
						if code == "async () => 42" && len(a) == 1 {
							break
						}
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
			if requests.Load() == 0 || closed.Load() != requests.Load() {
				t.Fatal("expected one DELETE per initialized session")
			}
		})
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
			if e.srv.Created.Load() != 5 || e.srv.Deleted.Load() != 5 || e.srv.Executes.Load() != 4 {
				t.Fatal("unexpected connection or script count")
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
