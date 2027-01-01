package ops

import (
	"context"
	"encoding/json"

	"github.com/ZeroPointSix/metamcp-cli/internal/mcpconn"
	"github.com/ZeroPointSix/metamcp-cli/internal/output"
)

// CallArgs invokes an advertised tool with exact raw JSON arguments over IPC.
type CallArgs struct {
	Name string                     `json:"name"`
	Args map[string]json.RawMessage `json:"args,omitempty"`
}

// Call preserves ordinary MCP results without applying MetaMCP's private
// envelope heuristics. A tool failure is not a transport retry signal.
func Call(ctx context.Context, c *mcpconn.Conn, name string, args any) *output.Result {
	res, err := c.CallTool(ctx, name, args)
	if err != nil {
		return output.Fail(err)
	}
	if res.IsError {
		if msg, _, ok := texts(res); ok && msg != "" {
			return output.Fail(output.Newf(output.CodeFacade, "%s returned isError: %s", name, msg))
		}
		if data, _, ok := payload(res); ok {
			return output.Fail(output.Newf(output.CodeFacade, "%s returned isError: %s", name, data))
		}
		return output.Fail(output.Newf(output.CodeFacade, "%s returned isError", name))
	}
	if res.StructuredContent == nil && len(res.Content) != 1 {
		return output.SuccessValue(res.Content)
	}
	if raw, _, ok := payload(res); ok {
		return output.Success(raw)
	}
	return output.SuccessValue(res.Content)
}
