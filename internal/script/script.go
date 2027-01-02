// Package script turns a local TypeScript/JavaScript file into the code string
// MetaMCP's Code Mode `execute` tool accepts.
//
// Contract: a script is a function body. It may use top-level await, returns
// its result with `return`, and reaches tools only through the global `tools`
// object. The server wraps the code as `(async () => { "use strict"; <code> })()`,
// so imports, exports and modules are not available.
//
// Pipeline: wrap the source as `(async () => {\n<src>\n})`, strip types with
// esbuild's Transform API (no bundling), then submit
// `return await (<transpiled>)();`. A source map translates server-reported
// line numbers back to the caller's file.
package script

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/evanw/esbuild/pkg/api"

	"github.com/ZeroPointSix/metamcp-cli/internal/output"
)

const (
	// MaxSourceBytes bounds the file mcli is willing to read.
	MaxSourceBytes = 256 << 10
	// MaxCodeBytes is the legacy Code Mode input limit.
	MaxCodeBytes = 65536
	// MaxPortalBytes is a client safety bound, not a promise by the gateway.
	MaxPortalBytes = 4 << 20

	wrapPrefix   = "(async () => {\n"
	wrapSuffix   = "\n})"
	submitPrefix = "return await ("
	submitSuffix = ")();"
	// wrapLines is how many lines wrapPrefix adds before the caller's line 1.
	wrapLines = 1
)

var moduleSyntax = regexp.MustCompile(`^\s*(import\s*[\w*{'"]|import\s+type\b|export\b)`)

// Prepared is a script ready to submit.
type Prepared struct {
	Name string
	Code string
	src  []string
	smap *sourceMap
}

// Read loads a script from path, or from stdin when path is "-".
func Read(path string, stdin io.Reader) ([]byte, string, error) {
	return ReadLimit(path, stdin, MaxSourceBytes)
}

func ReadLimit(path string, stdin io.Reader, limit int) ([]byte, string, error) {
	return readInput(path, stdin, "script", output.CodeScriptTooLarge, limit)
}

// ReadJSON uses the same bounded reader, but argument errors are usage errors.
func ReadJSON(path string, stdin io.Reader) ([]byte, error) {
	return ReadJSONLimit(path, stdin, MaxSourceBytes)
}

func ReadJSONLimit(path string, stdin io.Reader, limit int) ([]byte, error) {
	data, _, err := readInput(path, stdin, "JSON arguments", output.CodeUsage, limit)
	return data, err
}

func readInput(path string, stdin io.Reader, kind, limitCode string, limit int) ([]byte, string, error) {
	var (
		data []byte
		err  error
		name = path
	)
	if path == "-" {
		name = "stdin.ts"
		data, err = io.ReadAll(io.LimitReader(stdin, int64(limit)+1))
	} else {
		var f *os.File
		f, err = os.Open(path)
		if err == nil {
			defer f.Close()
			data, err = io.ReadAll(io.LimitReader(f, int64(limit)+1))
		}
	}
	if err != nil {
		return nil, name, output.Newf(output.CodeUsage, "read %s: %v", kind, err)
	}
	if len(data) > limit {
		return nil, name, output.Newf(limitCode, "%s: input exceeds the %d KiB limit imposed by the CLI", kind, limit>>10)
	}
	return data, name, nil
}

func loaderFor(name string) api.Loader {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".js", ".mjs", ".cjs":
		return api.LoaderJS
	default:
		// TypeScript is a superset of JavaScript; stdin and unknown extensions
		// are treated as TypeScript.
		return api.LoaderTS
	}
}

// Prepare validates and transpiles a script.
func Prepare(src []byte, name string) (*Prepared, error) {
	return PrepareLimit(src, name, MaxCodeBytes)
}

func PrepareLimit(src []byte, name string, limit int) (*Prepared, error) {
	src = bytes.TrimPrefix(src, []byte("\xef\xbb\xbf"))
	text := strings.ReplaceAll(string(src), "\r\n", "\n")
	if strings.TrimSpace(text) == "" {
		return nil, output.New(output.CodeUsage, "script is empty")
	}
	lines := strings.Split(text, "\n")

	result := api.Transform(wrapPrefix+text+wrapSuffix, api.TransformOptions{
		Loader:         loaderFor(name),
		Sourcefile:     filepath.Base(name),
		Sourcemap:      api.SourceMapExternal,
		SourcesContent: api.SourcesContentExclude,
		LogLevel:       api.LogLevelSilent,
	})
	if len(result.Errors) > 0 {
		return nil, syntaxError(result.Errors[0], lines, name)
	}

	body := strings.TrimRight(string(result.Code), " \t\r\n")
	body = strings.TrimSuffix(body, ";")
	code := submitPrefix + body + submitSuffix
	if len(code) > limit {
		if limit != MaxCodeBytes {
			return nil, output.Newf(output.CodeScriptTooLarge, "transpiled script is %d bytes; CLI limit is %d", len(code), limit)
		}
		return nil, output.Newf(output.CodeScriptTooLarge,
			"transpiled script is %d bytes; the server accepts at most %d", len(code), MaxCodeBytes)
	}

	p := &Prepared{Name: name, Code: code, src: lines}
	if sm, err := parseSourceMap(result.Map); err == nil {
		p.smap = sm
	}
	return p, nil
}

// PortalCode also accepts a standalone arrow copied from the native portal.
// Validate the entire expression with esbuild: a prefix alone would also
// match an arrow followed by other statements, which must never be dropped.
func PortalCode(code string) string {
	body, ok := strings.CutPrefix(code, submitPrefix+wrapPrefix)
	if !ok {
		return code
	}
	body, ok = strings.CutSuffix(body, wrapSuffix+submitSuffix)
	if !ok {
		return code
	}
	expr := strings.TrimSuffix(strings.TrimSpace(body), ";")
	if !strings.HasPrefix(expr, "async () =>") && !strings.HasPrefix(expr, "() =>") {
		return code
	}
	// A computed key requires one AssignmentExpression, unlike parentheses
	// which would accept a comma expression and invoke its final operand.
	check := api.Transform("({["+expr+"\n]: 0})", api.TransformOptions{Loader: api.LoaderJS, LogLevel: api.LogLevelSilent})
	if len(check.Errors) != 0 {
		return code
	}
	return submitPrefix + expr + submitSuffix
}

func syntaxError(msg api.Message, lines []string, name string) error {
	line, col := 0, 0
	if msg.Location != nil {
		line = msg.Location.Line - wrapLines
		col = msg.Location.Column + 1
	}
	if line < 1 || line > len(lines) {
		// The error points into the wrapper, e.g. an unbalanced brace at EOF.
		line, col = len(lines), 0
	}
	src := lines[line-1]
	if moduleSyntax.MatchString(src) {
		e := output.Newf(output.CodeScriptModule, "%s:%d: import/export is not supported in mcli scripts", name, line)
		e.Line = line
		return e
	}
	e := output.Newf(output.CodeScriptSyntax, "%s:%d:%d: %s", name, line, col, msg.Text)
	e.Line, e.Column = line, col
	return e
}

// MapPosition translates a 1-based line/column in the submitted code to a
// 1-based line/column in the caller's file. ok is false when the position does
// not correspond to user code (for example, the generated wrapper).
func (p *Prepared) MapPosition(line, col int) (int, int, bool) {
	if p == nil || p.smap == nil || line < 1 {
		return 0, 0, false
	}
	genCol := col - 1
	if line == 1 {
		// The submitted code prepends submitPrefix to the transpiled first line.
		genCol -= len(submitPrefix)
	}
	srcLine, srcCol, ok := p.smap.lookup(line-1, max(genCol, 0))
	if !ok {
		return 0, 0, false
	}
	userLine := srcLine + 1 - wrapLines
	if userLine < 1 || userLine > len(p.src) {
		return 0, 0, false
	}
	return userLine, srcCol + 1, true
}

// SourceLine returns the caller's source text at a 1-based line.
func (p *Prepared) SourceLine(line int) string {
	if p == nil || line < 1 || line > len(p.src) {
		return ""
	}
	return p.src[line-1]
}
