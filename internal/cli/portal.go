package cli

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ZeroPointSix/metamcp-cli/internal/ops"
	"github.com/ZeroPointSix/metamcp-cli/internal/output"
	"github.com/ZeroPointSix/metamcp-cli/internal/script"
)

// Return compact JSON text so the portal cannot pretty-print a result past
// its cap. The outer object distinguishes JSON-looking strings and no return.
const portalEnvelope = `
const logs = [];
const log = (...args) => logs.push(args.map(x => typeof x === "string" ? x : JSON.stringify(x) ?? String(x)).join(" "));
const console = {log, info:log, warn:log, error:log, debug:log};
const value = await (async () => {
`

const portalEnd = `
})();
const result = JSON.stringify({mcli:1, value:value === undefined ? null : value,
  missing:value === undefined || undefined, console:logs.join("\n") || undefined});
if (result.length > 24000) {
  const originalLength = typeof value === "string" ? value.length : (JSON.stringify(value) || "").length;
  return JSON.stringify({mcli:1,truncated:true,originalLength,encodedLength:result.length});
}
return result;
}`

func portalProgram(code string) string {
	return portalExecute + portalEnvelope + script.PortalCode(code) + portalEnd
}

func portalWarn(res *output.Result, code, message string) {
	w, _ := json.Marshal(map[string]string{"code": code, "message": message})
	res.Warnings = append(res.Warnings, w)
}

func portalNote(res *output.Result) {
	portalWarn(res, "W_NOTE_IGNORED", "CF portal does not record --note; the note was not sent.")
}

func portalLimit(n int) *output.Result {
	err := output.New(output.CodeOutputLimit, "CF portal output exceeds the response limit (about 24000 characters including encoding and console)")
	err.Hint = "For reads, select fewer fields or use return text.slice(0, 20000). Inspect target state before retrying any write."
	res := output.Fail(err)
	res.Meta = &output.Meta{Truncated: true, OriginalLength: n}
	portalWarn(res, "W_OUTPUT_TRUNCATED", "The output is incomplete; no partial data was returned.")
	return res
}

// Some gateways report approximate token counts, not character lengths.
// Do not silently turn e.g. "~32,446 tokens" into an original length of 32.
var gatewayCut = regexp.MustCompile(`(?m)^--- TRUNCATED ---\r?(?:\n|$)(?:Response was ~?([0-9,]+) characters\b)?`)

// An upstream error is not evidence that a write failed. Never replay it.
func portalStatus(res *output.Result) *output.Result {
	var text string
	if res.Error != nil {
		text = res.Error.Message
		if strings.Contains(text, "Execution timed out") || strings.Contains(text, "Worker exceeded CPU time limit") {
			return output.Fail(output.New(output.CodeTimeout, "CF portal execution reached its time or CPU limit"))
		}
	} else if json.Unmarshal(res.Data, &text) != nil {
		return res
	}
	if match := gatewayCut.FindStringSubmatch(text); match != nil {
		n, _ := strconv.Atoi(strings.ReplaceAll(match[1], ",", ""))
		return portalLimit(n)
	}
	return res
}

func portalUnwrap(res *output.Result) *output.Result {
	res = portalStatus(res)
	if !res.OK {
		return res
	}
	var env struct {
		MCLI               int
		Value              json.RawMessage
		Console            string
		Missing, Truncated bool
		OriginalLength     int
	}
	if json.Unmarshal(res.Data, &env) != nil || env.MCLI != 1 || (!env.Truncated && len(env.Value) == 0) {
		return output.Fail(output.New(output.CodeProtocol, "invalid portal execute response; inspect target state before retrying a write"))
	}
	if env.Truncated {
		return portalLimit(env.OriginalLength)
	}
	res.Data, res.Console = env.Value, env.Console
	if env.Missing {
		portalWarn(res, "W_NO_RETURN", "Script returned undefined; use return to supply a value.")
	}
	return res
}

func portalRun(ctx context.Context, sess remoteSession, execute, search string, exec ops.ExecuteArgs) *output.Result {
	res := portalUnwrap(sess.Call(ctx, execute, map[string]string{"code": portalProgram(exec.Code)}))
	if exec.Note != "" {
		portalNote(res)
	}
	if exec.TimeoutMS > 60000 {
		portalWarn(res, "W_PORTAL_TIMEOUT", "The CF portal may stop at about 60s regardless of --timeout. Start long tasks in the upstream tool and poll their status.")
	}
	if res.Error != nil && res.Error.Code == output.CodeFacade {
		if m := unknownPortalTool.FindStringSubmatch(res.Error.Message); m != nil {
			// Only read the catalog for suggestions, within the original budget.
			lookup, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			hint := portalCatalog(lookup, sess, search, query{Names: []string{m[1]}})
			if hint.Error != nil {
				res.Error.Suggestions = hint.Error.Suggestions
			} else {
				var out struct{ Tools []listedTool }
				if json.Unmarshal(hint.Data, &out) == nil && len(out.Tools) == 1 {
					res.Error.Suggestions = []string{out.Tools[0].Name}
				}
			}
		}
	}
	return res
}

var unknownPortalTool = regexp.MustCompile(`(?:Unknown tool: |codemode\.)([A-Za-z0-9_-]+)(?: is not a function)?\s*$`)
