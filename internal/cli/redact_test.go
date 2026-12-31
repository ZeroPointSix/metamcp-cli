package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ZeroPointSix/metamcp-cli/internal/config"
	"github.com/ZeroPointSix/metamcp-cli/internal/output"
)

func TestRedactDiagnostics(t *testing.T) {
	cfg := &config.Resolved{ClientID: "fixture", ClientSecret: "fixture-long", Bearer: `mark"<&`}
	r := output.Fail(output.New(output.CodeFacade, "ReferenceError: fixture-long"))
	r.Error.Hint, r.Error.TraceID = cfg.Bearer, cfg.ClientID
	r.Error.Suggestions = []string{cfg.ClientSecret}
	r.Console = cfg.ClientSecret
	r.Meta = &output.Meta{TraceID: cfg.Bearer}
	r.Data = json.RawMessage(`{"fixture":["fixture-long",9007199254740993]}`)
	r.Diagnostics = []json.RawMessage{json.RawMessage(`{"hint":"mark\"\u003c\u0026"}`)}
	r.Trace = json.RawMessage(`["fixt\u0075re"]`)
	r.Warnings = []json.RawMessage{r.Trace}
	redactDiagnostics(cfg, r)
	out, err := json.Marshal(r)
	if err != nil || !strings.Contains(string(out), "ReferenceError") || !strings.Contains(string(out), "9007199254740993") {
		t.Fatal("damaged diagnostics")
	}
	for _, s := range []string{"fixture", "-long", "mark"} {
		if strings.Contains(string(out), s) {
			t.Error("unredacted diagnostic")
		}
	}
}
