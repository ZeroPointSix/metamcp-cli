package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/ZeroPointSix/metamcp-cli/internal/config"
	"github.com/ZeroPointSix/metamcp-cli/internal/ipc"
	"github.com/ZeroPointSix/metamcp-cli/internal/mcpconn"
	"github.com/ZeroPointSix/metamcp-cli/internal/ops"
	"github.com/ZeroPointSix/metamcp-cli/internal/output"
	"github.com/ZeroPointSix/metamcp-cli/internal/script"
	"github.com/ZeroPointSix/metamcp-cli/internal/spawn"
)

type query struct {
	Category     string   `json:"category"`
	Names        []string `json:"names"`
	Limit        int      `json:"limit"`
	Words        []string `json:"words"`
	Declarations bool     `json:"-"`
}

type invocation struct {
	name string
	args map[string]json.RawMessage
}

func (a *app) callCommand() *cobra.Command {
	var code string
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "call <tool> [args.json|-]",
		Short: "Call one advertised MCP tool with a JSON object (default {})",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, argv []string) error {
			if timeout <= 0 {
				return output.New(output.CodeUsage, "--timeout must be positive")
			}
			cfg, err := a.resolve()
			if err != nil {
				return a.setResult(output.Fail(err))
			}
			args := map[string]json.RawMessage{}
			if cmd.Flags().Changed("code") {
				if len(argv) != 1 {
					return output.New(output.CodeUsage, "--code and an argument file are mutually exclusive")
				}
				args["code"], _ = json.Marshal(code)
			} else if len(argv) == 2 {
				data, err := script.ReadJSON(argv[1], a.stdin)
				if err != nil {
					return a.setResult(output.Fail(err))
				}
				if json.Unmarshal(data, &args) != nil || args == nil {
					return output.New(output.CodeUsage, "expected a JSON object")
				}
			}
			return a.setResult(a.remote(cmd.Context(), cfg, "call", invocation{argv[0], args}, timeout))
		}}
	cmd.Flags().DurationVar(&timeout, "timeout", verifyTimeout, "client deadline for discovery and tool call")
	cmd.Flags().StringVar(&code, "code", "", "portal compatibility: non-secret Code Mode function; prefer JSON on stdin")
	return cmd
}

func (a *app) importCommand() *cobra.Command {
	var portal bool
	cmd := &cobra.Command{
		Use: "import", Args: cobra.NoArgs,
		Short: "Verify and save MCLI_URL and credentials from the environment (0600)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			f := config.FromEnv()
			if err := config.ValidateURL(f.URL); err != nil {
				return a.setResult(output.Fail(err))
			}
			if err := f.ValidateAuth(); err != nil {
				return a.setResult(output.Fail(err))
			}
			if !f.HasAuth() {
				return output.New(output.CodeConfig, "no authentication variables set")
			}
			cfg := &config.Resolved{URL: f.URL, APIKey: f.APIKey, Bearer: f.Bearer, ClientID: f.ClientID, ClientSecret: f.ClientSecret}
			res := a.remote(cmd.Context(), cfg, "verify", portal, verifyTimeout)
			if !res.OK {
				return a.setResult(res)
			}
			path, err := config.Save(f)
			if err != nil {
				return a.setResult(output.Fail(err))
			}
			return a.setResult(output.SuccessValue(map[string]any{"path": path, "verified": true}))
		}}
	cmd.Flags().BoolVar(&portal, "portal", false, "require both portal Code Mode tools before replacing the file")
	return cmd
}

type toolSet []*mcp.Tool

// Accept the historical mcp2cli spelling for portal aliases only. Never
// normalize arbitrary MCP names or guess an alternative after a failed call.
func (ts toolSet) lookup(name string) string {
	for _, t := range ts {
		if t.Name == name {
			return name
		}
	}
	if strings.HasPrefix(name, "portal-") || strings.HasPrefix(name, "portal_") {
		alt := strings.ReplaceAll(name, "-", "_")
		if alt == name {
			alt = strings.ReplaceAll(name, "_", "-")
		}
		for _, t := range ts {
			if t.Name == alt {
				return alt
			}
		}
	}
	return ""
}

type remoteSession interface {
	ListTools(ctx context.Context, fresh bool) (toolSet, error)
	Call(ctx context.Context, name string, args any) *output.Result
	Search(ctx context.Context, args ops.SearchArgs) *output.Result
	Execute(ctx context.Context, args ops.ExecuteArgs) *output.Result
	Status() mcpconn.Status
	Cached() bool
}

type directSession struct {
	conn *mcpconn.Conn
}

func (s *directSession) ListTools(ctx context.Context, _ bool) (toolSet, error) {
	return s.conn.ListTools(ctx)
}

func (s *directSession) Call(ctx context.Context, name string, args any) *output.Result {
	return ops.Call(ctx, s.conn, name, args)
}

func (s *directSession) Search(ctx context.Context, args ops.SearchArgs) *output.Result {
	return ops.Search(ctx, s.conn, args)
}

func (s *directSession) Execute(ctx context.Context, args ops.ExecuteArgs) *output.Result {
	return ops.Execute(ctx, s.conn, args)
}

func (s *directSession) Status() mcpconn.Status { return s.conn.Status() }
func (s *directSession) Cached() bool           { return false }

type daemonSession struct {
	endpoint string
}

func remainingTimeoutMS(ctx context.Context) int {
	dl, ok := ctx.Deadline()
	if !ok {
		return 0
	}
	d := time.Until(dl)
	if d <= 0 {
		return 1
	}
	return max(int(d/time.Millisecond), 1)
}

func ipcErrResult(err error) *output.Result {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return output.Fail(output.New(output.CodeTimeout, "timed out waiting for the daemon"))
	case errors.Is(err, context.Canceled):
		return output.Fail(output.New(output.CodeCancelled, "cancelled"))
	default:
		return output.Fail(output.Newf(output.CodeDaemon, "%v", err))
	}
}

func (s *daemonSession) ListTools(ctx context.Context, fresh bool) (toolSet, error) {
	res, err := daemonCallIPC(ctx, s.endpoint, ops.OpListTools, ops.ListToolsArgs{Fresh: fresh}, remainingTimeoutMS(ctx))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, output.New(output.CodeTimeout, "timed out waiting for the daemon")
		}
		if errors.Is(err, context.Canceled) {
			return nil, output.New(output.CodeCancelled, "cancelled")
		}
		return nil, err
	}
	if !res.OK {
		if res.Error != nil {
			return nil, res.Error
		}
		return nil, output.New(output.CodeDaemon, "failed to list tools via daemon")
	}
	var tools []*mcp.Tool
	if err := json.Unmarshal(res.Data, &tools); err != nil {
		return nil, output.Newf(output.CodeProtocol, "bad tools list from daemon: %v", err)
	}
	return toolSet(tools), nil
}

func (s *daemonSession) Call(ctx context.Context, name string, args any) *output.Result {
	rawArgs := map[string]json.RawMessage{}
	switch v := args.(type) {
	case map[string]json.RawMessage:
		rawArgs = v
	case map[string]string:
		for k, val := range v {
			rawArgs[k], _ = json.Marshal(val)
		}
	case nil:
	default:
		if data, err := json.Marshal(v); err == nil {
			_ = json.Unmarshal(data, &rawArgs)
		}
	}
	res, err := daemonCallIPC(ctx, s.endpoint, ops.OpCall, ops.CallArgs{Name: name, Args: rawArgs}, remainingTimeoutMS(ctx))
	if err != nil {
		return ipcErrResult(err)
	}
	return res
}

func (s *daemonSession) Search(ctx context.Context, args ops.SearchArgs) *output.Result {
	res, err := daemonCallIPC(ctx, s.endpoint, ops.OpSearch, args, remainingTimeoutMS(ctx))
	if err != nil {
		return ipcErrResult(err)
	}
	return res
}

func (s *daemonSession) Execute(ctx context.Context, args ops.ExecuteArgs) *output.Result {
	res, err := daemonCallIPC(ctx, s.endpoint, ops.OpExecute, args, args.TimeoutMS)
	if err != nil {
		return ipcErrResult(err)
	}
	return res
}

func (s *daemonSession) Status() mcpconn.Status { return mcpconn.Status{} }
func (s *daemonSession) Cached() bool           { return true }

func (a *app) remote(parent context.Context, cfg *config.Resolved, op string, args any, timeout time.Duration) (result *output.Result) {
	defer func() { redactDiagnostics(cfg, result) }()
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	// Keep verify/doctor and explicit --no-daemon calls direct.
	if op != "verify" && op != "doctor" && !a.daemonDisabled() {
		creds := spawn.CredentialsFor(cfg)
		t, locErr := spawn.Locate(spawn.IDFor(creds))
		if locErr == nil {
			if err := spawn.Ensure(ctx, t, creds); err == nil {
				res, fallback := a.remoteWithSession(ctx, cfg, op, args, &daemonSession{endpoint: t.Endpoint})
				if !fallback {
					return res
				}
				fmt.Fprintf(a.stderr, "mcli: daemon unavailable, running in-process\n")
			} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return output.Fail(output.New(output.CodeTimeout, "timed out waiting for the daemon"))
			} else if errors.Is(ctx.Err(), context.Canceled) {
				return output.Fail(output.New(output.CodeCancelled, "cancelled"))
			} else if errors.Is(err, ipc.ErrUnavailable) {
				fmt.Fprintf(a.stderr, "mcli: daemon unavailable, running in-process: %v\n", err)
			} else {
				return ipcErrResult(err)
			}
		} else {
			fmt.Fprintf(a.stderr, "mcli: daemon unavailable, running in-process: %v\n", locErr)
		}
	}

	conn := mcpconn.New(mcpconn.Options{
		URL: cfg.URL, APIKey: cfg.APIKey, Bearer: cfg.Bearer,
		ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret,
	})
	defer conn.Close()
	res, _ := a.remoteWithSession(ctx, cfg, op, args, &directSession{conn: conn})
	return res
}

func (a *app) remoteWithSession(ctx context.Context, cfg *config.Resolved, op string, args any, sess remoteSession) (*output.Result, bool) {
	var ts toolSet
	ts, err := sess.ListTools(ctx, false)
	if err != nil {
		if sess.Cached() && errors.Is(err, ipc.ErrUnavailable) {
			return nil, true
		}
		return output.Fail(err), false
	}
	resolveTools := func(ts toolSet) (search, execute string, portal, meta bool) {
		search, execute = ts.lookup("portal-codemode-search"), ts.lookup("portal-codemode-execute")
		portal = search != "" && execute != ""
		meta = ts.lookup(mcpconn.ToolSearch) != "" && ts.lookup(mcpconn.ToolExecute) != ""
		return
	}
	search, execute, portal, meta := resolveTools(ts)
	switch op {
	case "verify":
		if args.(bool) && !portal {
			return output.Fail(output.New(output.CodeFacade, "missing portal Code Mode tools")), false
		}
		return output.SuccessValue(true), false
	case "doctor":
		st := sess.Status()
		kind := "mcp"
		if portal {
			kind = "portal"
		} else if meta {
			kind = "metamcp"
		}
		names := make([]string, 0, len(ts))
		for _, t := range ts {
			names = append(names, t.Name)
		}
		return output.SuccessValue(map[string]any{
			"backend": kind, "endpoint": cfg.URL, "server": st.ServerName, "version": st.ServerVersion,
			"protocol_version": st.ProtocolVersion, "tools": names,
		}), false
	case "call":
		req := args.(invocation)
		name := ts.lookup(req.name)
		if name == "" && sess.Cached() {
			// Refresh cached tools/list once so newly advertised tools are discovered immediately.
			if refreshed, rerr := sess.ListTools(ctx, true); rerr == nil {
				ts = refreshed
				name = ts.lookup(req.name)
			}
		}
		if name == "" {
			return output.Fail(output.New(output.CodeToolNotFound, "tool not advertised by tools/list")), false
		}
		return sess.Call(ctx, name, req.args), false
	case ops.OpExecute:
		exec := args.(ops.ExecuteArgs)
		if portal {
			code := portalExecute + exec.Code + "\n}"
			return sess.Call(ctx, execute, map[string]string{"code": code}), false
		}
		if meta {
			return sess.Execute(ctx, exec), false
		}
		return output.Fail(output.New(output.CodeFacade, "no Code Mode; use mcli call <tool> -")), false
	}
	var q query
	if op == ops.OpSearch {
		s := args.(ops.SearchArgs)
		if meta && !portal {
			return sess.Search(ctx, s), false
		}
		if s.Mode == "semantic" || s.Cursor != "" {
			return output.Fail(output.New(output.CodeUsage, "semantic mode and cursors require MetaMCP")), false
		}
		q = query{Category: s.Category, Words: strings.Fields(strings.ToLower(s.Query)), Limit: s.Limit}
		if q.Limit == 0 {
			q.Limit = 5
		}
	} else {
		q = args.(query)
		if op == "schema" && !portal && !ts.hasAll(q.Names) && sess.Cached() {
			if refreshed, rerr := sess.ListTools(ctx, true); rerr == nil {
				ts = refreshed
				search, execute, portal, meta = resolveTools(ts)
			}
		}
		if meta && !portal && (op == "tools" || !ts.hasAll(q.Names)) {
			return a.metaCatalog(op, q, func(exec ops.ExecuteArgs) *output.Result {
				return sess.Execute(ctx, exec)
			}), false
		}
	}
	if q.Declarations {
		return output.Fail(output.New(output.CodeUsage, "use schema for MCP input schemas")), false
	}
	// tools and schema describe the actual HTTP surface. Search drills into
	// the portal's child catalog; schema can also describe those children.
	return ts.catalog(ctx, sess, op, q, search, portal), false
}

func (ts toolSet) catalog(ctx context.Context, sess remoteSession, op string, q query, search string, portal bool) *output.Result {
	childCategory := op == "tools" && q.Category != "" && q.Category != "portal"
	childSchema := op == "schema" && !ts.hasAll(q.Names)
	if portal && (op == ops.OpSearch || childCategory || childSchema) {
		data, err := json.Marshal(q)
		if err != nil {
			return output.Fail(err)
		}
		code := "async () => { const q = " + string(data) + ";\n" + portalSearch + "\n}"
		res := sess.Call(ctx, search, map[string]string{"code": code})
		if res.OK && op == "schema" {
			var out struct{ Tools []listedTool }
			if json.Unmarshal(res.Data, &out) != nil {
				return output.Fail(output.New(output.CodeProtocol, "invalid portal catalog response"))
			}
			for _, n := range q.Names {
				if !slices.ContainsFunc(out.Tools, func(t listedTool) bool { return t.Name == n }) {
					return output.Fail(output.Newf(output.CodeToolNotFound, "no child tool %q; request facade schemas separately", n))
				}
			}
		}
		return res
	}
	if childSchema {
		return output.Fail(output.New(output.CodeToolNotFound, "unknown tool; run mcli tools"))
	}
	items := make([]*mcp.Tool, 0)
	for _, t := range ts {
		if len(q.Names) > 0 && !slices.ContainsFunc(q.Names, func(n string) bool { return ts.lookup(n) == t.Name }) {
			continue
		}
		if q.Category != "" && !strings.HasPrefix(t.Name, q.Category+"_") && !strings.HasPrefix(t.Name, q.Category+"-") {
			continue
		}
		text := strings.ToLower(t.Name + " " + t.Description)
		if slices.ContainsFunc(q.Words, func(word string) bool { return !strings.Contains(text, word) }) {
			continue
		}
		items = append(items, t)
		if q.Limit > 0 && len(items) >= q.Limit {
			break
		}
	}
	return output.SuccessValue(map[string]any{"count": len(items), "tools": items})
}

func (ts toolSet) hasAll(names []string) bool {
	for _, n := range names {
		if ts.lookup(n) == "" {
			return false
		}
	}
	return true
}

// Only translate the unambiguous server/tool separator. Preserve native
// codemode access for aliases, different gateway catalogs and raw names.
const portalExecute = `/* @codemode unwrap-mcp-results */ async () => {
const tools = new Proxy({
  call: (name, args = {}) => codemode[name.replace("__", "_")](args)
}, {
  get(target, server) {
    if (typeof server !== "string" || server === "then" || server === "toJSON") return undefined;
    if (server in target) return Reflect.get(target, server);
    return new Proxy({}, {
      get(obj, method) {
        if (typeof method !== "string" || method === "then" || method === "toJSON") return undefined;
        if (method in obj) return Reflect.get(obj, method);
        return (args = {}) => codemode[server + "_" + method](args);
      }
    });
  }
});
`

// Query values are always JSON literals. Limit results before they cross
// the portal boundary; the complete child catalog can be several MB.
const portalSearch = `
const tools = (await codemode.tools()).filter(t => {
  if (q.names) return q.names.includes(t.name);
  if (q.category && !t.name.startsWith(q.category + "_") && !t.name.startsWith(q.category + "-")) return false;
  const text = (t.name + " " + (t.description || "")).toLowerCase();
  return (q.words || []).every(word => text.includes(word));
}).slice(0, q.limit || undefined);
return { count: tools.length, tools: q.names ? tools : tools.map(t => ({name:t.name, description:t.description})) };`
