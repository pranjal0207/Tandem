package model

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"tandem/internal/workspace"
)

// stub answers as the API would, and keeps the request. No key or network needed.
func stub(t *testing.T, reply string, sent *string, header *http.Header) *Claude {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		*sent, *header = string(body), r.Header
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, reply)
	}))
	t.Cleanup(api.Close)
	return NewClaude("claude-opus-5-6",
		option.WithBaseURL(api.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
}

func message(stopReason, text string) string {
	b, _ := json.Marshal(map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-opus-5-6",
		"stop_reason": stopReason, "content": []any{map[string]any{"type": "text", "text": text}},
		"usage": map[string]any{"input_tokens": 10, "output_tokens": 5},
	})
	return string(b)
}

func TestProgramRequestAndReply(t *testing.T) {
	var sent string
	var header http.Header
	c := stub(t, message("end_turn", "Here:\n```js\nfunction transform(r) { return r }\n```\n"), &sent, &header)
	program, usage, err := c.Program(context.Background(), workspace.Fields, "double the prices")
	if err != nil || program != "function transform(r) { return r }" || usage != (Usage{10, 5}) {
		t.Fatalf("%q %v %v", program, usage, err)
	}
	for _, want := range []string{`"model":"claude-opus-5-6"`, `"effort":"medium"`, `"fallbacks":"default"`,
		"reorder_level (number)", "double the prices"} {
		if !strings.Contains(sent, want) {
			t.Errorf("request lacks %s", want)
		}
	}
	if !strings.Contains(header.Get("anthropic-beta"), "server-side-fallback-2026-07-01") {
		t.Errorf("betas: %q", header.Get("anthropic-beta"))
	}
	// Seed record names are data: they must not be in the request.
	for _, value := range []string{"Router", "Firewall", "p01"} {
		if strings.Contains(sent, value) {
			t.Errorf("request leaks record value %s", value)
		}
	}
}

func TestStoppedEarlyIsAnError(t *testing.T) {
	for _, reason := range []string{"refusal", "max_tokens"} {
		var sent string
		var header http.Header
		c := stub(t, message(reason, "function transform(r) {"), &sent, &header)
		if program, _, err := c.Program(context.Background(), workspace.Fields, "x"); err == nil {
			t.Errorf("%s: accepted %q", reason, program)
		}
	}
}
