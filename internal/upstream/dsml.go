// dsml.go DeepSeek 系模型把工具调用写成文本（`<|DSML|tool_calls>` …）时的
// 响应侧还原，对齐 magpie 的 undsml：
//
//	流式：delta.content 跨帧缓冲，闭标签到了产出标准 tool_calls 帧
//	非流式（Aggregate）：content 里的块转成 message.tool_calls
//
// 只在正文里真的出现 DSML 标签时生效，其它渠道/模型零改动。
package upstream

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

const (
	dsmlBlockOpen    = `<|DSML|tool_calls>`
	dsmlBlockOpenAlt = `<|DSML|tool_calls|`
	dsmlBlockClose   = `</|DSML|tool_calls>`
)

var (
	reDSMLBlockOpen = regexp.MustCompile(`<\|DSML\|tool_calls[>|]`)
	reDSMLInvoke    = regexp.MustCompile(`(?s)<\|DSML\|invoke name="([^"]*)">(.*?)</\|DSML\|invoke>`)
	reDSMLParam     = regexp.MustCompile(`(?s)<\|DSML\|parameter name="([^"]*)" string="(true|false)">(.*?)</\|DSML\|parameter>`)
)

type dsmlBlock struct {
	names  []string
	bodies []string
}

// parseDSMLBlocks 提取成对的调用块，返回块列表与剥离后的正文。
// 残缺块原样留在正文里，不伪造 tool_calls。
func parseDSMLBlocks(s string) ([]dsmlBlock, string) {
	if reDSMLBlockOpen.FindStringIndex(s) == nil {
		return nil, s
	}
	var blocks []dsmlBlock
	var rest strings.Builder
	from := 0
	for {
		loc := reDSMLBlockOpen.FindStringIndex(s[from:])
		if loc == nil {
			rest.WriteString(s[from:])
			break
		}
		i := from + loc[0]
		openEnd := from + loc[1]
		j := strings.Index(s[openEnd:], dsmlBlockClose)
		if j < 0 {
			rest.WriteString(s[from:])
			break
		}
		closeEnd := openEnd + j + len(dsmlBlockClose)
		rest.WriteString(s[from:i])
		inner := s[openEnd : openEnd+j]
		var blk dsmlBlock
		for _, m := range reDSMLInvoke.FindAllStringSubmatch(inner, -1) {
			blk.names = append(blk.names, m[1])
			blk.bodies = append(blk.bodies, m[2])
		}
		if len(blk.names) > 0 {
			blocks = append(blocks, blk)
		}
		from = closeEnd
	}
	return blocks, strings.TrimSpace(rest.String())
}

func dsmlToToolCalls(blocks []dsmlBlock) []any {
	var out []any
	seq := 0
	for _, b := range blocks {
		for k, name := range b.names {
			buf, err := json.Marshal(parseDSMLParams(b.bodies[k]))
			if err != nil {
				buf = []byte("{}")
			}
			out = append(out, map[string]any{
				"id":    "call_dsml_" + strconv.Itoa(seq),
				"index": seq,
				"type":  "function",
				"function": map[string]any{
					"name":      name,
					"arguments": string(buf),
				},
			})
			seq++
		}
	}
	return out
}

func parseDSMLParams(body string) map[string]any {
	args := map[string]any{}
	for _, m := range reDSMLParam.FindAllStringSubmatch(body, -1) {
		name, typ, val := m[1], m[2], m[3]
		if typ == "true" {
			args[name] = val
			continue
		}
		var v any
		if err := json.Unmarshal([]byte(val), &v); err == nil {
			args[name] = v
		} else {
			args[name] = val
		}
	}
	return args
}

// convertDSMLAggregate 把聚合结果里的 DSML 正文改成 message.tool_calls。
func convertDSMLAggregate(obj map[string]any) bool {
	choices, _ := obj["choices"].([]any)
	changed := false
	for _, c := range choices {
		choice, _ := c.(map[string]any)
		if choice == nil {
			continue
		}
		msg, _ := choice["message"].(map[string]any)
		if msg == nil {
			continue
		}
		if hasToolCalls(msg) {
			if choice["finish_reason"] != "tool_calls" {
				choice["finish_reason"] = "tool_calls"
				changed = true
			}
			continue
		}
		content, _ := msg["content"].(string)
		if !strings.Contains(content, "DSML") {
			continue
		}
		blocks, rest := parseDSMLBlocks(content)
		if len(blocks) == 0 {
			continue
		}
		msg["tool_calls"] = dsmlToToolCalls(blocks)
		msg["content"] = rest
		choice["finish_reason"] = "tool_calls"
		changed = true
	}
	return changed
}

func hasToolCalls(msg map[string]any) bool {
	raw, ok := msg["tool_calls"]
	if !ok || raw == nil {
		return false
	}
	if tcs, ok := raw.([]any); ok {
		return len(tcs) > 0
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return false
	}
	s := strings.TrimSpace(string(b))
	return s != "" && s != "[]" && s != "null"
}

// dsmlStreamFilter 流式缓冲：透传态 / 缓冲态。
type dsmlStreamFilter struct {
	buf       strings.Builder
	inBlock   bool
	headProbe string
}

func (f *dsmlStreamFilter) feed(content string) (string, map[string]any) {
	if content == "" {
		return "", nil
	}
	if !f.inBlock {
		probe := f.headProbe + content
		loc := reDSMLBlockOpen.FindStringIndex(probe)
		if loc == nil {
			f.headProbe = tailPrefixAny(probe, []string{dsmlBlockOpen, dsmlBlockOpenAlt})
			return probe[:len(probe)-len(f.headProbe)], nil
		}
		before := probe[:loc[0]]
		f.headProbe = ""
		f.inBlock = true
		f.buf.Reset()
		f.buf.WriteString(probe[loc[0]:])
		if strings.Contains(f.buf.String(), dsmlBlockClose) {
			return before, f.takeFrame()
		}
		return before, nil
	}
	f.buf.WriteString(content)
	if strings.Contains(f.buf.String(), dsmlBlockClose) {
		return "", f.takeFrame()
	}
	return "", nil
}

func (f *dsmlStreamFilter) takeFrame() map[string]any {
	raw := f.buf.String()
	f.buf.Reset()
	f.inBlock = false
	blocks, _ := parseDSMLBlocks(raw)
	if len(blocks) == 0 {
		return nil
	}
	return map[string]any{
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         map[string]any{"tool_calls": dsmlToToolCalls(blocks)},
			"finish_reason": "tool_calls",
		}},
		"object": "chat.completion.chunk",
	}
}

// flush 流结束时吐出残余（截断块原样保留）。
func (f *dsmlStreamFilter) flush() string {
	var out strings.Builder
	out.WriteString(f.headProbe)
	f.headProbe = ""
	if f.buf.Len() > 0 {
		out.WriteString(f.buf.String())
		f.buf.Reset()
	}
	f.inBlock = false
	return out.String()
}

func tailPrefix(s, needle string) string {
	max := len(needle) - 1
	if len(s) < max {
		max = len(s)
	}
	for n := max; n > 0; n-- {
		if strings.HasSuffix(s, needle[:n]) {
			return s[len(s)-n:]
		}
	}
	return ""
}

func tailPrefixAny(s string, needles []string) string {
	best := ""
	for _, n := range needles {
		if t := tailPrefix(s, n); len(t) > len(best) {
			best = t
		}
	}
	return best
}
