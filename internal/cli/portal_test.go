package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ZeroPointSix/metamcp-cli/internal/ops"
	"github.com/ZeroPointSix/metamcp-cli/internal/output"
	"github.com/ZeroPointSix/metamcp-cli/internal/script"
)

func TestPortalPrograms(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node required only for the generated JavaScript test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Run only this fixed test program, never input from an MCP server or user.
	program := `
const assert = require("node:assert/strict");
const calls = [];
const codemode = {
  github_get_me: (args) => calls.push(args),
  sandbox_use_command_run: () => 'found',
  tools: async () => [{name:'github_get_me'}, {name:'github-read'}, {name:'githubx_other'},
    {name:'sandbox_use_command_run',rawName:'sandbox-use_command_run'},
    {name:'git_create_pull_request_review',description:'create pull request'},
    {name:'git_merge',description:'create pull request'}, {name:'git_create_pull_request'},
    {name:'one_foo_bar'}, {name:'one_foo__bar'}, {name:'big_schema',description:'x'.repeat(25000)}]
};
const run = ` + portalExecute + `
  const child = tools.github;
  for (const item of [tools, child]) {
    assert.equal(await item, item);
    assert.equal(item.then, undefined);
    assert.equal(item[Symbol.iterator], undefined);
    assert.equal(String(item), '[object Object]');
    assert.equal(JSON.stringify(item), '{}');
  }
  await child.get_me({a:1});
  await tools.call('github__get_me', {b:2});
  assert.equal(await tools['sandbox-use'].command_run(), 'found');
  return child;
};
const search = async (q) => {` + portalSearch + `};
(async () => {
  assert.equal(typeof await run(), 'object');
  assert.deepEqual(calls, [{a:1},{b:2}]);
  assert.equal((await search({category:'github'})).count, 2);
  for (const category of ['sandbox-use','sandbox_use']) assert.equal((await search({category})).count,1);
  assert.ok((await search({category:'absent'})).categories.includes('sandbox-use'));
  assert.equal((await search({names:['github__get_me']})).tools[0].name,'github_get_me');
  assert.equal((await search({names:['one-foo-bar']})).suggestions.length,2);
  assert.equal((await search({names:['github_get_m']})).suggestions[0],'github_get_me');
  const ranked=await search({words:['create','pull','request'],limit:1});
  assert.equal(ranked.tools[0].name,'git_create_pull_request');
  assert.equal(ranked.total,3);
  assert.equal((await search({words:['sandbox-use','codespace']})).count,1);
  assert.equal((await search({words:['big'],limit:300})).truncated,true);
  process.stdout.write('ok');
})().catch(err => {console.error(err); process.exitCode = 1});`
	out, err := exec.CommandContext(ctx, node, "-e", program).CombinedOutput()
	if err != nil || string(out) != "ok" {
		t.Fatalf("generated program: %v %s", err, out)
	}
}

// Exercise both the real esbuild transform and the exact JS sent by execute.
// Only these static fixtures run under Node, never network-supplied code.
func TestPortalExecution(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("requires node")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, tc := range []struct{ src, data, warning string }{
		{`async () => 5`, "5", ""},
		{`/* @codemode unwrap-mcp-results */ async () => {throw new Error("ran")}`, "ran", "throw"},
		{`async () => 1; return 2`, "2", ""},
		{`async () => 1, () => {throw new Error("do not run")}`, "null", "W_NO_RETURN"},
		{`await Promise.resolve(1)`, "null", "W_NO_RETURN"},
		{`return null`, "null", ""},
		{`return 'undefined'`, `"undefined"`, ""},
		{`return '7213000000000000001'`, `"7213000000000000001"`, ""},
		{`return '1.10'`, `"1.10"`, ""},
		{`return 'true'`, `"true"`, ""},
		{`return '{"a":1}'`, `"{\"a\":1}"`, ""},
		{`console.log("ready",42); return {mcli:1,truncated:true}`, `{"mcli":1,"truncated":true}`, ""},
		{`return 'x'.repeat(25000)`, "25000", "W_OUTPUT_TRUNCATED"},
		{`return {a:'x'.repeat(25000)}`, "25008", "W_OUTPUT_TRUNCATED"},
	} {
		t.Run(tc.src, func(t *testing.T) {
			p, err := script.Prepare([]byte(tc.src), "test.ts")
			if err != nil {
				t.Fatal(err)
			}
			js := `const run=` + portalProgram(p.Code) + `;run().then(s=>process.stdout.write(s)).catch(e=>{console.error(e.message);process.exitCode=1})`
			out, err := exec.CommandContext(ctx, node, "-e", js).CombinedOutput()
			if tc.warning == "throw" {
				if err == nil || strings.TrimSpace(string(out)) != tc.data {
					t.Fatalf("expected thrown error: %v %s", err, out)
				}
				return
			}
			if err != nil {
				t.Fatalf("%v %s", err, out)
			}
			r := portalUnwrap(&output.Result{OK: true, Data: out})
			if tc.warning == "W_OUTPUT_TRUNCATED" {
				if r.ExitCode() != 5 || r.Meta == nil || !r.Meta.Truncated || fmt.Sprint(r.Meta.OriginalLength) != tc.data || len(r.Data) != 0 {
					t.Fatalf("bad limit: %+v", r)
				}
			} else if !r.OK || string(r.Data) != tc.data {
				t.Fatalf("got %s (%v), want %s", r.Data, r.Error, tc.data)
			}
			if strings.Contains(tc.src, "console.log") && r.Console != "ready 42" {
				t.Errorf("console=%q", r.Console)
			}
			if tc.warning == "" && len(r.Warnings) != 0 || tc.warning != "" && (len(r.Warnings) != 1 || !strings.Contains(string(r.Warnings[0]), tc.warning)) {
				t.Errorf("warnings=%s", r.Warnings)
			}
		})
	}
}

type portalFixture struct {
	remoteSession
	call func(string, string) *output.Result
}

func (s portalFixture) Call(_ context.Context, name string, args any) *output.Result {
	return s.call(name, args.(map[string]string)["code"])
}

func TestPortalStatus(t *testing.T) {
	for _, msg := range []string{"Execution timed out", "Worker exceeded CPU time limit"} {
		r := portalUnwrap(output.Fail(output.New(output.CodeFacade, msg)))
		if r.ExitCode() != 4 || r.Error.Code != output.CodeTimeout || r.Error.Hint != output.HintUncertain {
			t.Fatal(r)
		}
	}
	r := portalUnwrap(output.SuccessValue("partial\n--- TRUNCATED ---\nResponse was ~28000 characters"))
	if r.ExitCode() != 5 || r.Meta.OriginalLength != 28000 {
		t.Fatal(r)
	}
	r = portalUnwrap(output.SuccessValue("partial\n--- TRUNCATED ---\nResponse was ~32,446 tokens."))
	if r.ExitCode() != 5 || !r.Meta.Truncated || r.Meta.OriginalLength != 0 {
		t.Fatal(r)
	}
	if r := portalUnwrap(output.SuccessValue("unexpected")); r.OK || r.Error.Code != output.CodeProtocol {
		t.Fatal(r)
	}
	calls := 0
	sess := portalFixture{call: func(name, code string) *output.Result {
		calls++
		if strings.Contains(code, "private note") {
			t.Fatal("note leaked")
		}
		if name == "run" {
			return output.Fail(output.New(output.CodeFacade, "ReferenceError: Unknown tool: github_get_m"))
		}
		return output.SuccessValue(map[string]any{"missing": "github_get_m", "suggestions": []string{"github_get_me"}})
	}}
	r = portalRun(context.Background(), sess, "run", "search", ops.ExecuteArgs{Note: "private note", TimeoutMS: 80000})
	if calls != 2 || r.OK || len(r.Warnings) != 2 || len(r.Error.Suggestions) != 1 || r.Error.Suggestions[0] != "github_get_me" {
		t.Fatalf("unexpected result: %+v", r)
	}
}

func TestPortalSchemaBatches(t *testing.T) {
	names := make([]string, 20)
	for i := range names {
		names[i] = fmt.Sprintf("github_method_%d", i)
	}
	calls := 0
	sess := portalFixture{call: func(name, code string) *output.Result {
		calls++
		var q query
		_, s, _ := strings.Cut(code, "const q = ")
		if err := json.NewDecoder(strings.NewReader(s)).Decode(&q); err != nil {
			t.Fatal(err)
		}
		if len(q.Names) > 8 {
			t.Fatal("unbounded schema query")
		}
		if len(q.Names) > 3 {
			return output.SuccessValue(map[string]any{"truncated": true, "originalLength": 30000})
		}
		tools := []map[string]any{}
		for _, n := range q.Names {
			tools = append(tools, map[string]any{"name": n, "inputSchema": map[string]string{"type": "object"}})
		}
		return output.SuccessValue(map[string]any{"tools": tools, "count": len(tools)})
	}}
	r := portalCatalog(context.Background(), sess, "search", query{Names: names})
	var got struct {
		Tools []struct {
			Name        string
			InputSchema json.RawMessage
		}
		Count int
	}
	if !r.OK || calls <= 4 || json.Unmarshal(r.Data, &got) != nil || got.Count != 20 || len(got.Tools) != 20 {
		t.Fatalf("schema: %v %s", r.Error, r.Data)
	}
	for i, tool := range got.Tools {
		if tool.Name != names[i] || len(tool.InputSchema) == 0 {
			t.Fatal(tool)
		}
	}
}
