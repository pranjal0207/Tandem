package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"tandem/internal/model"
	"tandem/internal/workspace"
)

// Each scripted program must agree with its Go oracle, or the scores mean nothing.
func TestProgramsMatchOracles(t *testing.T) {
	seed := workspace.State{}
	seed.Apply(workspace.Seed())
	for _, task := range tasks {
		input, _ := seed.Input()
		output, err := runner{}.Run(context.Background(), task.program, input)
		if err != nil {
			t.Fatal(task.name, err)
		}
		got, err := workspace.Decode(output, seed)
		if err != nil {
			t.Fatal(task.name, err)
		}
		want := task.oracle(seed)
		if d := workspace.Diff(got, want); len(d) != 0 {
			t.Errorf("%s: program and oracle differ: %v", task.name, d)
		}
		if len(workspace.Diff(seed, want)) == 0 {
			t.Errorf("%s changes nothing on the seed data", task.name)
		}
	}
}

func TestScriptedRun(t *testing.T) {
	code, blind, checked := run(context.Background(), scripted{}, 3, 2, 7)
	if code.correct != code.trials || code.failed != 0 || code.staleCells != 0 {
		t.Errorf("program arm: %+v", code)
	}
	if blind.trials != 15 || checked.failed != 0 || checked.staleCells != 0 {
		t.Errorf("tool arms: %+v %+v", blind, checked)
	}
}

// The tool loop, against a stub that reads, updates and stops. No key needed.
func TestToolLoop(t *testing.T) {
	var requests []string
	replies := []string{
		`{"type":"tool_use","id":"t1","name":"read_records","input":{}}`,
		`{"type":"tool_use","id":"t2","name":"update_records","input":{"updates":[{"record_id":"p01","field":"qty","value":9},{"record_id":"zz","field":"qty","value":1}]}}`,
		`{"type":"tool_use","id":"t3","name":"update_records","input":{"updates":[{"record_id":"p02","field":"status","value":"hold"}]}}`,
		`{"type":"text","text":"Done."}`,
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		block := replies[len(requests)]
		requests = append(requests, string(body))
		stop := "tool_use"
		if len(requests) == len(replies) {
			stop = "end_turn"
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"m","type":"message","role":"assistant","model":"claude-opus-5-6","stop_reason":"`+
			stop+`","content":[`+block+`],"usage":{"input_tokens":10,"output_tokens":2}}`)
	}))
	defer api.Close()
	p := claudeProposer{model.NewClaude("claude-opus-5-6",
		option.WithBaseURL(api.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))}

	seed := workspace.State{}
	seed.Apply(workspace.Seed())
	changes, usage, calls, err := p.updates(context.Background(), tasks[0], seed)
	if err != nil || calls != 4 || usage != (model.Usage{Input: 40, Output: 8}) {
		t.Fatal(changes, usage, calls, err)
	}
	// The call with an unknown id records nothing, not even its valid row.
	if len(changes) != 1 || changes[0].RecordId != "p02" || changes[0].Old.GetStringValue() != "ok" {
		t.Fatalf("changes: %v", changes)
	}
	if !strings.Contains(requests[1], "Router") || !strings.Contains(requests[2], `"is_error":true`) {
		t.Error("tool results were not sent back")
	}
}
