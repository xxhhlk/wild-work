package upstream

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func sseFrame(t *testing.T, delta map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"id":     "c1",
		"object": "chat.completion.chunk",
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         delta,
			"finish_reason": nil,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return "data: " + string(b) + "\n\n"
}

func TestDSMLStreamConversion(t *testing.T) {
	var body strings.Builder
	body.WriteString(sseFrame(t, map[string]any{"role": "assistant", "content": "before "}))
	body.WriteString(sseFrame(t, map[string]any{"content": `<|DSML|tool_calls><|DSML|invoke name="read_file">`}))
	body.WriteString(sseFrame(t, map[string]any{"content": `<|DSML|parameter name="path" string="true">/tmp/a</|DSML|parameter></|DSML|invoke></|DSML|tool_calls>`}))
	body.WriteString(sseFrame(t, map[string]any{"content": " after"}))
	body.WriteString("data: [DONE]\n\n")

	w := httptest.NewRecorder()
	if err := StreamCapture(w, strings.NewReader(body.String()), nil); err != nil {
		t.Fatalf("stream: %v", err)
	}
	out := w.Body.String()
	if strings.Contains(out, "DSML") {
		t.Fatalf("DSML text leaked: %s", out)
	}
	if !strings.Contains(out, `"name":"read_file"`) {
		t.Fatalf("tool call missing: %s", out)
	}
	if !strings.Contains(out, `before `) || !strings.Contains(out, ` after`) {
		t.Fatalf("text lost: %s", out)
	}
	// 工具调用帧的 finish_reason 必须是 tool_calls
	if !strings.Contains(out, `"finish_reason":"tool_calls"`) {
		t.Fatalf("finish_reason: %s", out)
	}
}

func TestDSMLAggregateConversion(t *testing.T) {
	var body strings.Builder
	body.WriteString(sseFrame(t, map[string]any{"role": "assistant", "content": "hi "}))
	body.WriteString(sseFrame(t, map[string]any{"content": `<|DSML|tool_calls><|DSML|invoke name="f"><|DSML|parameter name="n" string="false">42</|DSML|parameter></|DSML|invoke></|DSML|tool_calls>`}))
	body.WriteString("data: [DONE]\n\n")

	out, err := Aggregate(strings.NewReader(body.String()))
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	choices, _ := out["choices"].([]any)
	if len(choices) != 1 {
		t.Fatalf("choices %d", len(choices))
	}
	ch, _ := choices[0].(map[string]any)
	msg, _ := ch["message"].(map[string]any)
	if ch["finish_reason"] != "tool_calls" {
		t.Fatalf("finish %v", ch["finish_reason"])
	}
	tcs, _ := msg["tool_calls"].([]any)
	if len(tcs) != 1 {
		t.Fatalf("tool_calls %v", msg["tool_calls"])
	}
	tc, _ := tcs[0].(map[string]any)
	fn, _ := tc["function"].(map[string]any)
	if fn["name"] != "f" || !strings.Contains(fn["arguments"].(string), "42") {
		t.Fatalf("call %+v", fn)
	}
}
