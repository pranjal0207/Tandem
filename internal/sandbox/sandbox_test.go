package sandbox

import (
	"context"
	"errors"
	"testing"
	"time"
)

const input = `[{"id":"p01","qty":2,"price":3}]`

func run(body string) (string, error) {
	return Run(context.Background(), "function transform(records) {\n"+body+"\n}", input)
}

func TestTransforms(t *testing.T) {
	out, err := run(`for (const r of records) r.total = r.qty * r.price; return records`)
	if err != nil || out != `[{"id":"p01","qty":2,"price":3,"total":6}]` {
		t.Fatalf("%s %v", out, err)
	}
}

// Each body returns what it managed to reach; anything but "no" is an escape.
func TestNothingToReach(t *testing.T) {
	for name, body := range map[string]string{
		"globals": `return [typeof std, typeof os, typeof Date, typeof performance, typeof navigator, typeof eval,
			typeof Function, typeof Promise, typeof setTimeout, typeof console, typeof print, typeof scriptArgs,
			typeof WeakRef, typeof SharedArrayBuffer, typeof bjson].every(t => t === "undefined") ? "no" : "yes"`,
		"random":      `return typeof Math.random === "undefined" ? "no" : "yes"`,
		"constructor": `return (() => {}).constructor || (async () => {}).constructor || (function*(){}).constructor ? "yes" : "no"`,
		"chain":       `return [].map.constructor || ({}).constructor.constructor || records.constructor.constructor ? "yes" : "no"`,
	} {
		if out, err := run(body); err != nil || out != `"no"` {
			t.Errorf("%s: %s %v", name, out, err)
		}
	}
}

func TestImportRejected(t *testing.T) {
	for _, body := range []string{
		`import("qjs:os"); return records`,
		`import("qjs:std").then(m => m.exit(1)); return records`,
		`import /* */ ("qjs:bjson"); return records`,
	} {
		if _, err := run(body); !errors.Is(err, ErrImport) {
			t.Errorf("%s: %v", body, err)
		}
	}
	// Ways around the word check: an escaped keyword, or building the code.
	for _, body := range []string{
		"imp\\u006Frt('qjs:os'); return records",
		`eval("imp" + "ort('qjs:os')"); return records`,
		`(() => {}).constructor("return imp" + "ort('qjs:os')")(); return records`,
		`import.meta; return records`,
	} {
		if out, err := run(body); err == nil {
			t.Errorf("%s ran: %s", body, out)
		}
	}
}

func TestLimits(t *testing.T) {
	for name, c := range map[string]struct {
		body string
		want Error
	}{
		"loop":       {`for (;;) {}`, ErrTimeout},
		"microtasks": {`(async () => { for (;;) await 0 })(); return records`, ""},
		"memory":     {`const a = []; for (;;) a.push("x".repeat(8e6) + a.length)`, ErrMemory},
		"output":     {`return "x".repeat(2e6)`, ErrOutput},
		"throws":     {`throw new Error("price is 3")`, ErrProgram},
		"recursion":  {`const f = () => f(); return f()`, ErrProgram},
		"no return":  {``, ErrProgram},
		"syntax":     {`}{`, ErrProgram},
	} {
		start := time.Now()
		_, err := run(c.body)
		took := time.Since(start)
		if took > 5*time.Second {
			t.Errorf("%s took %v", name, took)
		}
		// An endless microtask loop may end as a timeout or a program error, and
		// under -race the memory bomb can hit the deadline first.
		if name == "memory" && errors.Is(err, ErrTimeout) {
			t.Log("memory bomb stopped by the deadline")
		} else if c.want == "" && err == nil {
			t.Errorf("%s: succeeded", name)
		} else if c.want != "" && !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", name, err, c.want)
		}
		t.Logf("%s: %v in %v", name, err, took.Round(time.Millisecond))
	}
}

func TestFreshInstanceAndRepeatable(t *testing.T) {
	body := `globalThis.seen = (globalThis.seen || 0) + 1; return globalThis.seen`
	for range 2 {
		if out, err := run(body); err != nil || out != "1" {
			t.Fatalf("state leaked between runs: %s %v", out, err)
		}
	}
}

func TestAsyncTransformGivesNoRecords(t *testing.T) {
	out, err := Run(context.Background(), `async function transform(r) { return r }`, input)
	if err == nil && out != "{}" {
		t.Fatalf("got %s", out)
	}
}

// Built-ins that loop without ever reaching the interpreter's time check.
func TestLongBuiltinsAreStopped(t *testing.T) {
	for _, body := range []string{
		`return [].join.call({length: 2**53 - 1}, "")`,
		`return [].reverse.call({length: 2**53 - 1})`,
		`return [].indexOf.call({length: 2**53 - 1}, 1)`,
		`return [].lastIndexOf.call({length: 2**53 - 1}, 1)`,
		`return new Array(2**32 - 1).includes(1)`,
		`return /(a+)+$/.test("a".repeat(40) + "b")`,
	} {
		done := make(chan error, 1)
		go func() { _, err := run(body); done <- err }()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%s succeeded", body)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s is still running", body)
		}
	}
}
