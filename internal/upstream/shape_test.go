package upstream

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"wild-work/internal/auth"
)

func testAuth() *auth.Auth {
	return &auth.Auth{Kind: "workbuddy", AccessToken: "at", UID: "u1"}
}

// bodyOf 解出请求体（可能 gzip）。
func bodyOf(t *testing.T, r *http.Request) string {
	t.Helper()
	var rd io.Reader = r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Fatalf("gzip: %v", err)
		}
		defer zr.Close()
		rd = zr
	}
	b, err := io.ReadAll(rd)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(b)
}

func chatObj(t *testing.T, body string) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(body), &obj); err != nil {
		t.Fatalf("unmarshal %s: %v", body, err)
	}
	return obj
}

func msgsOf(obj map[string]any) []any {
	m, _ := obj["messages"].([]any)
	return m
}

func TestNormalizeParts(t *testing.T) {
	src := `{"model":"m","messages":[{"role":"user","content":[` +
		`{"type":"input_text","text":"hello"},` +
		`{"type":"input_image","image_url":"https://x/a.png"},` +
		`{"type":"file","filename":"a.txt","file_data":"data:text/plain;base64,aGk="},` +
		`{"type":"document","name":"b.bin","file_data":"AAEC"},` +
		`{"type":"input_audio","input_audio":{"format":"wav","data":"AAAA"}},` +
		`{"type":"mystery"}]}]}`
	out, _ := prepareBodyWithNames([]byte(src), shapeOptions{workbuddy: true})
	obj := chatObj(t, string(out))
	msgs := msgsOf(obj)
	if len(msgs) != 2 {
		t.Fatalf("msgs %d", len(msgs))
	}
	parts, _ := msgs[1].(map[string]any)["content"].([]any)
	if len(parts) != 6 {
		t.Fatalf("parts %d", len(parts))
	}
	p0, _ := parts[0].(map[string]any)
	if p0["type"] != "text" || p0["text"] != "hello" {
		t.Fatalf("input_text: %+v", p0)
	}
	p1, _ := parts[1].(map[string]any)
	if p1["type"] != "image_url" {
		t.Fatalf("input_image: %+v", p1)
	}
	p2, _ := parts[2].(map[string]any)
	if p2["type"] != "text" || !strings.Contains(p2["text"].(string), "hi") {
		t.Fatalf("file: %+v", p2)
	}
	p3, _ := parts[3].(map[string]any)
	if p3["type"] != "text" || !strings.Contains(p3["text"].(string), "b.bin") {
		t.Fatalf("binary file: %+v", p3)
	}
	p4, _ := parts[4].(map[string]any)
	if p4["type"] != "text" || !strings.Contains(p4["text"].(string), "audio") {
		t.Fatalf("audio: %+v", p4)
	}
	p5, _ := parts[5].(map[string]any)
	if p5["type"] != "text" || !strings.Contains(p5["text"].(string), "mystery") {
		t.Fatalf("unknown: %+v", p5)
	}
}

func TestAsReasoning(t *testing.T) {
	src := `{"model":"m","messages":[` +
		`{"role":"system","content":"s"},` +
		`{"role":"assistant","content":"a","reasoning_content":"think"},` +
		`{"role":"user","content":"u"}]}`
	obj := chatObj(t, string(PrepareBody([]byte(src))))
	msgs := msgsOf(obj)
	m, _ := msgs[1].(map[string]any)
	if m["reasoning"] != "think" {
		t.Fatalf("reasoning missing: %+v", m)
	}
	if _, ok := m["reasoning_content"]; ok {
		t.Fatal("reasoning_content kept")
	}
}

func TestEnsureLeadingSystem(t *testing.T) {
	out, _ := prepareBodyWithNames([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`), shapeOptions{workbuddy: true})
	obj := chatObj(t, string(out))
	msgs := msgsOf(obj)
	first, _ := msgs[0].(map[string]any)
	if len(msgs) != 2 || first["role"] != "system" || first["content"] != defaultSystem {
		t.Fatalf("leading system: %+v", msgs)
	}
}

func TestFitToolsNamesAndSchema(t *testing.T) {
	src := `{"model":"m","messages":[` +
		`{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"bad name.x","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"c1","name":"bad name.x","content":"ok"},` +
		`{"role":"user","content":"go"}],` +
		`"tools":[{"type":"function","function":{"name":"bad name.x","parameters":{` +
		`"type":["Object"],"properties":{"e":{"enum":["a","b"]},"x":{"type":"any"},"p":{"type":["string","bogus"]}},` +
		`"items":[{"type":"string"},{"type":"number"}],"required":"e"}}}]}`
	out, names := prepareBodyWithNames([]byte(src), shapeOptions{workbuddy: true})
	obj := chatObj(t, string(out))
	orig := names["bad_name_x"]
	if orig != "bad name.x" {
		t.Fatalf("names: %v", names)
	}
	msgs := msgsOf(obj)
	tc, _ := msgs[1].(map[string]any)["tool_calls"].([]any)
	fn, _ := tc[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "bad_name_x" {
		t.Fatalf("history tool name: %v", fn["name"])
	}
	tm, _ := msgs[2].(map[string]any)
	if tm["name"] != "bad_name_x" {
		t.Fatalf("tool name: %v", tm["name"])
	}
	tools, _ := obj["tools"].([]any)
	t0, _ := tools[0].(map[string]any)
	tfn, _ := t0["function"].(map[string]any)
	params, _ := tfn["parameters"].(map[string]any)
	if params["type"] != "object" {
		t.Fatalf("root type: %v", params["type"])
	}
	if _, ok := params["items"]; !ok {
		t.Fatal("items tuple should become a schema")
	}
	props, _ := params["properties"].(map[string]any)
	if e, _ := props["e"].(map[string]any); e["type"] != "string" {
		t.Fatalf("enum type: %+v", props["e"])
	}
	if x, _ := props["x"].(map[string]any); x["type"] != nil {
		t.Fatalf("unknown type kept: %+v", props["x"])
	}
	if p, _ := props["p"].(map[string]any); p["type"] != "string" {
		t.Fatalf("type list: %+v", props["p"])
	}
	if _, ok := params["required"]; ok {
		t.Fatal("non-array required kept")
	}
}

func TestDefaultEffortInjection(t *testing.T) {
	lookup := func(m string) string {
		if m == "deepseek-v4.1-flash" {
			return "high"
		}
		return ""
	}
	opt := shapeOptions{workbuddy: true, defaultEffort: lookup}
	obj := chatObj(t, string(mustPrepare(t, `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`, opt)))
	if obj["reasoning_effort"] != "high" {
		t.Fatalf("effort: %v", obj["reasoning_effort"])
	}
	// 客户端显式档位不覆盖
	obj = chatObj(t, string(mustPrepare(t, `{"model":"deepseek-v4.1-flash","reasoning_effort":"low","messages":[{"role":"user","content":"hi"}]}`, opt)))
	if obj["reasoning_effort"] != "low" {
		t.Fatalf("explicit effort: %v", obj["reasoning_effort"])
	}
	// 短输出预算不注入
	obj = chatObj(t, string(mustPrepare(t, `{"model":"deepseek-v4.1-flash","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, opt)))
	if _, ok := obj["reasoning_effort"]; ok {
		t.Fatal("small budget injected effort")
	}
}

func mustPrepare(t *testing.T, src string, opt shapeOptions) []byte {
	t.Helper()
	out, _ := prepareBodyWithNames([]byte(src), opt)
	return out
}

func TestRefusalCommaRetry(t *testing.T) {
	calls := 0
	c := testClient(func(r *http.Request) (*http.Response, error) {
		calls++
		body := bodyOf(t, r)
		if calls == 1 {
			if strings.Contains(body, ", powered by") {
				t.Fatal("first send already paused")
			}
			return jsonResp(400, `{"code":11128,"msg":"Illegal API invocation from an unapproved channel"}`), nil
		}
		if !strings.Contains(body, ", powered by") {
			t.Fatalf("comma retry missing: %s", body)
		}
		return jsonResp(200, "data: {}\n\n"), nil
	})
	sys := "You are an AI agent powered by SomeHarness."
	a := testAuth()
	rc, status, _, _, err := c.ChatStreamAuth(a, []byte(`{"model":"m","messages":[{"role":"system","content":"`+sys+`"},{"role":"user","content":"hi"}]}`))
	if err != nil || status != 200 || rc == nil {
		t.Fatalf("status=%d err=%v", status, err)
	}
	rc.Close()
	if calls != 2 {
		t.Fatalf("calls %d", calls)
	}
}

func TestRefusalMoveRetry(t *testing.T) {
	calls := 0
	c := testClient(func(r *http.Request) (*http.Response, error) {
		calls++
		body := bodyOf(t, r)
		if calls == 1 {
			return jsonResp(400, `{"code":11128,"msg":"Illegal API invocation from an unapproved channel"}`), nil
		}
		if calls == 2 {
			// 逗号不够，仍拒
			return jsonResp(400, `{"code":11128,"msg":"Illegal API invocation from an unapproved channel"}`), nil
		}
		if !strings.Contains(body, "instructions") || !strings.Contains(body, "You are an AI agent, powered by FooBar.") {
			t.Fatalf("move retry body: %s", body)
		}
		obj := chatObj(t, body)
		msgs := msgsOf(obj)
		first, _ := msgs[0].(map[string]any)
		if first["content"] != defaultSystem {
			t.Fatalf("move kept old system: %+v", first)
		}
		return jsonResp(200, "data: {}\n\n"), nil
	})
	sys := "You are an AI agent powered by FooBar."
	a := testAuth()
	rc, status, _, _, err := c.ChatStreamAuth(a, []byte(`{"model":"m","messages":[{"role":"system","content":"`+sys+`"},{"role":"user","content":"hi"}]}`))
	if err != nil || status != 200 || rc == nil {
		t.Fatalf("status=%d err=%v", status, err)
	}
	rc.Close()
	if calls != 3 {
		t.Fatalf("calls %d", calls)
	}
}

func TestAfterToolsRetry(t *testing.T) {
	calls := 0
	c := testClient(func(r *http.Request) (*http.Response, error) {
		calls++
		body := bodyOf(t, r)
		if calls == 1 {
			return jsonResp(400, `{"code":11153,"msg":"the conversation must end with a user message"}`), nil
		}
		obj := chatObj(t, body)
		msgs := msgsOf(obj)
		// 期望：...tool, assistant(""), user
		if len(msgs) < 3 {
			t.Fatalf("msgs %d", len(msgs))
		}
		last, _ := msgs[len(msgs)-1].(map[string]any)
		prev, _ := msgs[len(msgs)-2].(map[string]any)
		if last["role"] != "user" || prev["role"] != "assistant" || prev["content"] != "" {
			t.Fatalf("after-tools shape: %+v / %+v", prev, last)
		}
		return jsonResp(200, "data: {}\n\n"), nil
	})
	a := testAuth()
	body := `{"model":"glm-5.2","messages":[{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"ok"},{"role":"user","content":"next"}]}`
	rc, status, _, _, err := c.ChatStreamAuth(a, []byte(body))
	if err != nil || status != 200 || rc == nil {
		t.Fatalf("status=%d err=%v", status, err)
	}
	rc.Close()
	if calls != 2 {
		t.Fatalf("calls %d", calls)
	}
}

func TestRestoreToolNames(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(
				"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"bad_name_x\",\"arguments\":\"{}\"}}]}}]}\n\n" +
					"data: {\"choices\":[{\"delta\":{\"content\":\"bad_name_x\"}}]}\n\n")),
		}, nil
	})
	a := testAuth()
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"bad name.x","parameters":{"type":"object","properties":{}}}}]}`
	rc, status, _, _, err := c.ChatStreamAuth(a, []byte(body))
	if err != nil || status != 200 {
		t.Fatalf("status=%d err=%v", status, err)
	}
	raw, _ := io.ReadAll(rc)
	rc.Close()
	out := string(raw)
	if !strings.Contains(out, `"name":"bad name.x"`) {
		t.Fatalf("name not restored: %s", out)
	}
	// 正文里的同名文本不能被改写
	if strings.Count(out, "bad_name_x") != 1 {
		t.Fatalf("content touched: %s", out)
	}
}
