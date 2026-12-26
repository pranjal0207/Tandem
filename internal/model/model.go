// Package model turns a plain-language request into a transform program.
// The model is given the schema and the request, never record values.
package model

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"tandem/internal/workspace"
)

type Usage struct{ Input, Output int64 }

func (u *Usage) Add(v Usage) { u.Input += v.Input; u.Output += v.Output }

type Writer interface {
	// Program returns JavaScript declaring transform(records).
	Program(ctx context.Context, fields []workspace.Field, request string) (string, Usage, error)
	// Name says who writes the programs, for display.
	Name() string
}

// New returns Claude when ANTHROPIC_API_KEY is set, and otherwise the offline
// fake. TANDEM_MODEL picks the model.
func New() Writer {
	if os.Getenv("ANTHROPIC_API_KEY") == "" {
		return Fake{}
	}
	id := os.Getenv("TANDEM_MODEL")
	if id == "" {
		id = "claude-opus-5-6"
	}
	return NewClaude(id)
}

// NewClaude builds a client. The SDK reads the key from the environment.
func NewClaude(model string, opts ...option.RequestOption) *Claude {
	return &Claude{client: anthropic.NewClient(opts...), model: model}
}

type Claude struct {
	client anthropic.Client
	model  string
}

func (c *Claude) Name() string { return c.model }

const programPrompt = `You write one JavaScript function that makes a bulk change to a table.
Reply with the source code only, with no prose.

Declare function transform(records). records is an array of objects, each with a string id and
exactly the fields in the schema. Return the array with the changed values.
Change values only: never add or remove records or fields, never change an id, and keep each
value's type. Strings must stay under 200 characters.

It runs in a bare, repeatable sandbox: there is no Date, no Math.random, no input or output, no
eval, no async code and no modules. Do not use the word "import" anywhere, not even in a comment.

You are given the schema only, not the data. Do not assume which values the table holds beyond
what the schema says.`

// Models that accept server-side refusal fallbacks.
var fallbackModels = []string{"claude-opus-5-6", "claude-opus-5-5", "claude-opus-5",
	"claude-sonnet-5-6", "claude-sonnet-5-5", "claude-fable-5-2", "claude-fable-5-1"}

// Create sends one request with this client's model settings. Errors are safe to show.
func (c *Claude) Create(ctx context.Context, params anthropic.BetaMessageNewParams) (*anthropic.BetaMessage, Usage, error) {
	params.Model = c.model
	params.MaxTokens = 16000
	params.OutputConfig.Effort = anthropic.BetaOutputConfigEffortMedium
	if slices.Contains(fallbackModels, c.model) {
		params.Betas = append(params.Betas, anthropic.AnthropicBetaServerSideFallback2026_07_01)
		params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
	}
	res, err := c.client.Beta.Messages.New(ctx, params)
	if err != nil {
		var api *anthropic.Error
		if errors.As(err, &api) {
			return nil, Usage{}, fmt.Errorf("the model request failed (HTTP %d)", api.StatusCode)
		}
		return nil, Usage{}, errors.New("the model request failed")
	}
	usage := Usage{res.Usage.InputTokens + res.Usage.CacheCreationInputTokens + res.Usage.CacheReadInputTokens,
		res.Usage.OutputTokens}
	switch res.StopReason {
	case anthropic.BetaStopReasonEndTurn, anthropic.BetaStopReasonToolUse:
		return res, usage, nil
	default:
		return nil, usage, fmt.Errorf("the model stopped early: %s", res.StopReason)
	}
}

// Schema describes the fields for a prompt.
func Schema(fields []workspace.Field) string {
	var b strings.Builder
	for _, f := range fields {
		fmt.Fprintf(&b, "- %s (%s): %s\n", f.Name, f.Type, f.Description)
	}
	return b.String()
}

func (c *Claude) Program(ctx context.Context, fields []workspace.Field, request string) (string, Usage, error) {
	res, usage, err := c.Create(ctx, anthropic.BetaMessageNewParams{
		System: []anthropic.BetaTextBlockParam{{Text: programPrompt}},
		Messages: []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(
			"Schema:\n" + Schema(fields) + "\nRequested change: " + request))},
	})
	if err != nil {
		return "", usage, err
	}
	var text strings.Builder
	for _, block := range res.Content {
		if t, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
			text.WriteString(t.Text)
		}
	}
	program := unfence(text.String())
	if program == "" {
		return "", usage, errors.New("the model returned no program")
	}
	return program, usage, nil
}

// unfence strips a Markdown code fence, if the reply has one.
func unfence(s string) string {
	if _, rest, ok := strings.Cut(s, "```"); ok {
		_, rest, _ = strings.Cut(rest, "\n") // the language tag
		s, _, _ = strings.Cut(rest, "```")
	}
	return strings.TrimSpace(s)
}

// Fake stands in when there is no API key. It runs a pasted function, or one of
// a few canned programs picked by keyword. It is not a model.
type Fake struct{}

func (Fake) Name() string { return "offline fake (no API key)" }

var canned = []struct{ keyword, program string }{
	{"total", `function transform(records) {
  for (const r of records) r.total = Math.round(r.qty * r.price * 100) / 100;
  return records;
}`},
	{"price", `function transform(records) {
  for (const r of records) {
    if (r.category === "hardware") r.price = Math.round(r.price * 110) / 100;
  }
  return records;
}`},
	{"reorder", `function transform(records) {
  for (const r of records) r.status = r.qty < r.reorder_level ? "reorder" : "ok";
  return records;
}`},
}

func (Fake) Program(_ context.Context, _ []workspace.Field, request string) (string, Usage, error) {
	request = strings.TrimSpace(request)
	if strings.HasPrefix(request, "function") {
		return request, Usage{}, nil
	}
	for _, c := range canned {
		if strings.Contains(strings.ToLower(request), c.keyword) {
			return c.program, Usage{}, nil
		}
	}
	return "", Usage{}, errors.New(`the offline fake only knows "total", "price" (hardware +10%) and "reorder", or paste a function transform(records)`)
}
