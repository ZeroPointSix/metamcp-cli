package cli

import (
	"context"
	"os/exec"
	"testing"
	"time"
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
  tools: async () => [{name:'github_get_me'}, {name:'github-read'}, {name:'githubx_other'}]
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
  return child;
};
const search = async (q) => {` + portalSearch + `};
(async () => {
  assert.equal(typeof await run(), 'object');
  assert.deepEqual(calls, [{a:1},{b:2}]);
  assert.equal((await search({category:'github'})).count, 2);
  process.stdout.write('ok');
})().catch(err => {console.error(err); process.exitCode = 1});`
	out, err := exec.CommandContext(ctx, node, "-e", program).CombinedOutput()
	if err != nil || string(out) != "ok" {
		t.Fatalf("generated program: %v %s", err, out)
	}
}
