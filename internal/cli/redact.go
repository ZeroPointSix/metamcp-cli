package cli

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"

	"github.com/ZeroPointSix/metamcp-cli/internal/config"
	"github.com/ZeroPointSix/metamcp-cli/internal/output"
)

// A gateway may echo headers in any diagnostic, including a partial result.
// Never rewrite ordinary successful business data or the result's wire keys.
func redactDiagnostics(cfg *config.Resolved, r *output.Result) {
	if r == nil {
		return
	}
	var secrets []string
	for _, s := range []string{cfg.APIKey, cfg.Bearer, cfg.ClientID, cfg.ClientSecret} {
		if s == "" {
			continue
		}
		secrets = append(secrets, s)
		quoted, _ := json.Marshal(s)
		if escaped := string(quoted[1 : len(quoted)-1]); escaped != s {
			secrets = append(secrets, escaped)
		}
	}
	if len(secrets) == 0 {
		return
	}
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	var pairs []string
	for _, s := range secrets {
		pairs = append(pairs, s, "[redacted]")
	}
	clean := strings.NewReplacer(pairs...).Replace
	if e := r.Error; e != nil {
		e.Message, e.Hint, e.TraceID = clean(e.Message), clean(e.Hint), clean(e.TraceID)
		for i, s := range e.Suggestions {
			e.Suggestions[i] = clean(s)
		}
	}
	if m := r.Meta; m != nil {
		m.TraceID, m.TerminalReason = clean(m.TraceID), clean(m.TerminalReason)
	}
	r.Console = clean(r.Console)
	for _, list := range [][]json.RawMessage{r.Diagnostics, r.Warnings} {
		for i, data := range list {
			list[i] = cleanJSON(data, clean)
		}
	}
	r.Trace = cleanJSON(r.Trace, clean)
	if !r.OK {
		r.Data = cleanJSON(r.Data, clean)
	}
}

func cleanJSON(data json.RawMessage, clean func(string) string) json.RawMessage {
	if len(data) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return json.RawMessage(`"[redacted]"`)
	}
	var walk func(any) any
	walk = func(node any) any {
		switch x := node.(type) {
		case string:
			return clean(x)
		case []any:
			for i, item := range x {
				x[i] = walk(item)
			}
		case map[string]any:
			out := make(map[string]any, len(x))
			for key, item := range x {
				out[clean(key)] = walk(item)
			}
			return out
		}
		return node
	}
	data, _ = json.Marshal(walk(v))
	return data
}
