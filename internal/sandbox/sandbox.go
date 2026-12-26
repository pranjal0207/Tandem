// Package sandbox runs one untrusted JavaScript program in a fresh
// QuickJS-in-WebAssembly instance.
//
// The WebAssembly instance is the security boundary: no filesystem, network or
// host functions of ours. Removing globals on top of that is what makes a
// program's result repeatable, so a re-run at commit can be compared.
package sandbox

import (
	"context"
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/fastschema/qjs"
)

const (
	MaxProgram = 20_000  // bytes of source
	MaxOutput  = 1 << 20 // bytes of JSON
	memory     = 64 << 20
	evalMillis = 1000
	deadline   = 3 * time.Second // hard stop for the whole instance
)

// Error carries one of a fixed set of codes. Exception text stays inside,
// because it can quote record values.
type Error string

func (e Error) Error() string { return string(e) }

const (
	ErrImport   = Error("import_not_allowed")
	ErrTooLarge = Error("program_too_large")
	ErrTimeout  = Error("timeout")
	ErrMemory   = Error("out_of_memory")
	ErrProgram  = Error("program_error")
	ErrOutput   = Error("output_too_large")
)

// Dynamic import() reaches QuickJS's native std and os modules. With eval and
// the function constructors gone, it can only be written literally, so
// rejecting the word is enough. Strings containing it are rejected too.
var importWord = regexp.MustCompile(`\bimport\b`)

// lockdown keeps a short list of pure globals and removes every way to turn a
// string into code.
const lockdown = `(() => {
  const keep = new Set(["Object", "Array", "String", "Number", "Boolean", "Math", "JSON", "Map", "Set",
    "RegExp", "Symbol", "Error", "TypeError", "RangeError", "SyntaxError", "parseInt", "parseFloat",
    "isNaN", "isFinite", "NaN", "Infinity", "undefined", "globalThis"]);
  for (const f of [function () {}, async function () {}, function* () {}, async function* () {}]) {
    Object.defineProperty(Object.getPrototypeOf(f), "constructor",
      { value: undefined, writable: false, configurable: false });
  }
  for (const name of Object.getOwnPropertyNames(globalThis)) {
    if (!keep.has(name)) delete globalThis[name];
  }
  delete Math.random;
  const left = Object.getOwnPropertyNames(globalThis).filter((n) => !keep.has(n));
  if (left.length) throw new Error("globals left: " + left);
})()`

// Run evaluates program, which must declare transform(records), on the records
// in input and returns the JSON of its result. The result is untrusted.
func Run(ctx context.Context, program, input string) (output string, err error) {
	if len(program) > MaxProgram {
		return "", ErrTooLarge
	}
	if importWord.MatchString(program) {
		return "", ErrImport
	}
	Warm() // compiling the module must not count against this run's deadline
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	defer func() {
		if recover() != nil {
			output, err = "", classify(ctx, nil)
		}
	}()

	rt, err := qjs.New(options(ctx))
	if err != nil {
		return "", classify(ctx, err)
	}
	defer rt.Close()

	v, err := rt.Eval("lockdown.js", qjs.Code(lockdown))
	if err != nil {
		return "", classify(ctx, err)
	}
	v.Free()

	quoted, err := json.Marshal(input)
	if err != nil {
		return "", ErrProgram
	}
	// One synchronous eval: parse, define, call and serialize, so no queued job
	// can run between the program's definition and its result.
	script := "(() => { const stringify = JSON.stringify, records = JSON.parse(" + string(quoted) + ");\n" +
		"return stringify((() => {\n" + program + "\n;return transform(records); })()); })()"
	v, err = rt.Eval("program.js", qjs.Code(script))
	if err != nil {
		return "", classify(ctx, err)
	}
	defer v.Free()
	if !v.IsString() {
		return "", ErrProgram
	}
	out := v.String()
	if len(out) > MaxOutput {
		return "", ErrOutput
	}
	return out, nil
}

// options sets the limits. MaxExecutionTime only interrupts between bytecode
// instructions, and a built-in such as join over a huge length never gets
// there. CloseOnContextDone stops the whole instance at the context deadline.
// It slows heavy loops several times over, which small tables can afford.
func options(ctx context.Context) qjs.Option {
	return qjs.Option{
		Context:            ctx,
		CloseOnContextDone: true,
		DisableFilesystem:  true,
		MemoryLimit:        memory,
		MaxExecutionTime:   evalMillis,
		Stdout:             io.Discard,
		Stderr:             io.Discard,
	}
}

// Warm compiles the QuickJS module, once per process. It takes a few hundred
// milliseconds; later instances reuse it.
var Warm = sync.OnceFunc(func() {
	if rt, err := qjs.New(options(context.Background())); err == nil {
		rt.Close()
	}
})

func classify(ctx context.Context, err error) error {
	message := ""
	if err != nil {
		message = err.Error()
	}
	switch {
	case strings.Contains(message, "out of memory"):
		return ErrMemory
	case ctx.Err() != nil || strings.Contains(message, "interrupted"):
		return ErrTimeout
	default:
		return ErrProgram
	}
}
