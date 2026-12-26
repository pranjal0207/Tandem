package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/anthropics/anthropic-sdk-go/v2"

	pb "tandem/gen"
	"tandem/internal/model"
	"tandem/internal/workspace"
)

// scripted always proposes the right change, with no model and no tokens.
type scripted struct{}

func (scripted) program(_ context.Context, t task) (string, model.Usage, int, error) {
	return t.program, model.Usage{}, 0, nil
}

func (scripted) updates(_ context.Context, t task, s workspace.State) ([]*pb.Change, model.Usage, int, error) {
	return workspace.Diff(s, t.oracle(s)), model.Usage{}, 0, nil
}

type claudeProposer struct{ claude *model.Claude }

func (c claudeProposer) program(ctx context.Context, t task) (string, model.Usage, int, error) {
	program, usage, err := c.claude.Program(ctx, workspace.Fields, t.request)
	return program, usage, 1, err
}

const toolPrompt = `You make a bulk change to a table using tools. Call read_records to see the data, then
call update_records once with every value that must change. Your updates are not applied until the
user approves them. Change only what the request asks for. When you have recorded the updates, reply
with one short sentence.`

const maxTurns = 8

var batchTools = []anthropic.BetaToolUnionParam{
	{OfTool: &anthropic.BetaToolParam{
		Name:        "read_records",
		Description: anthropic.String("Returns every record as JSON."),
		InputSchema: anthropic.BetaToolInputSchemaParam{Properties: map[string]any{}},
	}},
	{OfTool: &anthropic.BetaToolParam{
		Name:        "update_records",
		Description: anthropic.String("Records new values for any number of record fields."),
		InputSchema: anthropic.BetaToolInputSchemaParam{
			Properties: map[string]any{"updates": map[string]any{"type": "array", "items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"record_id": map[string]any{"type": "string"},
					"field":     map[string]any{"type": "string"},
					"value":     map[string]any{"type": []string{"string", "number"}},
				},
				"required": []string{"record_id", "field", "value"},
			}}},
			Required: []string{"updates"},
		},
	}},
}

// updates runs the tool loop against a fixed view of the table.
func (c claudeProposer) updates(ctx context.Context, t task, state workspace.State) (changes []*pb.Change, total model.Usage, calls int, err error) {
	next := state.Clone()
	messages := []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(
		"Schema:\n" + model.Schema(workspace.Fields) + "\nRequested change: " + t.request))}
	for calls < maxTurns {
		res, usage, err := c.claude.Create(ctx, anthropic.BetaMessageNewParams{
			System:   []anthropic.BetaTextBlockParam{{Text: toolPrompt}},
			Messages: messages,
			Tools:    batchTools,
		})
		calls++
		total.Add(usage)
		if err != nil {
			return nil, total, calls, err
		}
		if res.StopReason != anthropic.BetaStopReasonToolUse {
			return workspace.Diff(state, next), total, calls, nil
		}
		var results []anthropic.BetaContentBlockParamUnion
		for _, block := range res.Content {
			use, ok := block.AsAny().(anthropic.BetaToolUseBlock)
			if !ok {
				continue
			}
			reply, err := call(use.Name, use.JSON.Input.Raw(), state, next)
			if err != nil {
				reply = err.Error()
			}
			results = append(results, anthropic.NewBetaToolResultBlock(use.ID, reply, err != nil))
		}
		messages = append(messages, res.ToParam(), anthropic.NewBetaUserMessage(results...))
	}
	return nil, total, calls, errors.New("too many tool turns")
}

// call runs one tool. read is what the model sees; writes go to next.
func call(name, input string, read, next workspace.State) (string, error) {
	switch name {
	case "read_records":
		return read.Input()
	case "update_records":
		var args struct {
			Updates []struct {
				RecordID string `json:"record_id"`
				Field    string `json:"field"`
				Value    any    `json:"value"`
			} `json:"updates"`
		}
		if err := json.Unmarshal([]byte(input), &args); err != nil {
			return "", errors.New("the input does not match the schema")
		}
		for _, u := range args.Updates { // all or nothing, so check before writing
			if next[u.RecordID] == nil {
				return "", errors.New("unknown record_id")
			}
			if err := workspace.Check(u.Field, u.Value); err != nil {
				return "", err
			}
		}
		for _, u := range args.Updates {
			next[u.RecordID][u.Field] = u.Value
		}
		return fmt.Sprintf("recorded %d updates", len(args.Updates)), nil
	default:
		return "", errors.New("unknown tool")
	}
}
