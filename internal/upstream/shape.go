// shape.go 对齐 magpie 0.2.92 的 WorkBuddy 请求体整形：
//
//	内容分片归一（file/document/audio → text）、reasoning_content → reasoning、
//	首条 system 补齐、工具名净化与 JSON Schema 修补、默认思考档注入。
//
// 与 magpie 的差异：schema 折叠（objectRoot）取保守实现——只合并能安全合并的
// 对象分支，不完整的 union 原样保留，宁可让上游报 11133 也不篡改语义。
package upstream

import (
	"encoding/base64"
	"fmt"
	"strings"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// 内容分片
// ---------------------------------------------------------------------------

// defaultSystem 是 WorkBuddy 桌面端在缺 system 时使用的默认提示词（magpie
// DEFAULT_SYSTEM 同文）。首条不是 system 时上游报 11128 "first message is not
// system prompt"。
const defaultSystem = "You are a helpful assistant."

// fileTextMax 单个文件分片最多解码的字节数（magpie FILE_TEXT_MAX）。
const fileTextMax = 64 * 1024

// dataURLPrefix 是 data URL 的前缀。单独成常量，避免与入站 SSE 的
// 「data:」前缀解析混淆（sse_single_source_test 的结构约束）。
const dataURLPrefix = "data:"

// normalizeParts 把非 text/image_url 的内容分片改写成上游接受的形态。
// 上游 /v2/chat/completions 只认 text 与 image_url，其它类型整条请求 400
// 11101 "unsupported content type"，且之后的每条重放都会再撞一次。
func normalizeParts(obj map[string]any) bool {
	msgs, ok := obj["messages"].([]any)
	if !ok {
		return false
	}
	changed := false
	for _, mi := range msgs {
		m, ok := mi.(map[string]any)
		if !ok {
			continue
		}
		parts, ok := m["content"].([]any)
		if !ok {
			continue
		}
		needs := false
		for _, pi := range parts {
			p, ok := pi.(map[string]any)
			if !ok {
				needs = true
				break
			}
			t, _ := p["type"].(string)
			if t != "text" && t != "image_url" {
				needs = true
				break
			}
		}
		if !needs {
			continue
		}
		out := make([]any, 0, len(parts))
		for _, pi := range parts {
			p, ok := pi.(map[string]any)
			if !ok {
				if s, ok := pi.(string); ok {
					out = append(out, map[string]any{"type": "text", "text": s})
					continue
				}
				continue
			}
			if n := normalizePart(p); n != nil {
				out = append(out, n)
			}
		}
		if len(out) == 0 {
			out = []any{map[string]any{"type": "text", "text": ""}}
		}
		m["content"] = out
		changed = true
	}
	return changed
}

func normalizePart(p map[string]any) map[string]any {
	t, _ := p["type"].(string)
	switch t {
	case "text", "image_url":
		return p
	case "input_text", "output_text":
		s, _ := p["text"].(string)
		return map[string]any{"type": "text", "text": s}
	case "input_image":
		if u, ok := p["image_url"].(string); ok && u != "" {
			img := map[string]any{"url": u}
			if d, ok := p["detail"].(string); ok && d != "" {
				img["detail"] = d
			}
			return map[string]any{"type": "image_url", "image_url": img}
		}
		if img, ok := p["image_url"].(map[string]any); ok {
			if u, _ := img["url"].(string); u != "" {
				return map[string]any{"type": "image_url", "image_url": img}
			}
		}
		if u, ok := p["url"].(string); ok && u != "" {
			img := map[string]any{"url": u}
			if d, ok := p["detail"].(string); ok && d != "" {
				img["detail"] = d
			}
			return map[string]any{"type": "image_url", "image_url": img}
		}
		note := "image"
		if id, ok := p["file_id"].(string); ok && id != "" {
			note += ", file_id=" + id
		}
		return textPart("[attachment: " + note + "]")
	case "file", "input_file", "document":
		return normalizeFilePart(p)
	case "input_audio", "audio":
		meta := []string{"audio"}
		src := p
		if a, ok := p["input_audio"].(map[string]any); ok {
			src = a
		} else if a, ok := p["audio"].(map[string]any); ok {
			src = a
		}
		if f, ok := src["format"].(string); ok && strings.TrimSpace(f) != "" {
			meta = append(meta, strings.TrimSpace(f))
		}
		if d, ok := src["data"].(string); ok && d != "" {
			meta = append(meta, fmt.Sprintf("%.1f KB", float64(base64Len(d))/1024))
		}
		return textPart("[attachment: " + strings.Join(meta, ", ") + "]")
	default:
		name := t
		if name == "" {
			name = "unknown"
		}
		return textPart("[unsupported content: " + name + "]")
	}
}

func textPart(s string) map[string]any { return map[string]any{"type": "text", "text": s} }

// normalizeFilePart 把文件分片解成 text。支持 data URL、base64、内联文本与
// 远端 URL（远端只给占位，不代取——代取会把任意 URL 变成 SSRF 面）。
func normalizeFilePart(p map[string]any) map[string]any {
	name, _ := p["filename"].(string)
	if name == "" {
		name, _ = p["name"].(string)
	}
	var raw string
	if f, ok := p["file"].(map[string]any); ok {
		if d, ok := f["file_data"].(string); ok {
			raw = d
		}
		if name == "" {
			if n, ok := f["filename"].(string); ok {
				name = n
			}
		}
	}
	if raw == "" {
		if d, ok := p["file_data"].(string); ok {
			raw = d
		}
	}
	if raw == "" {
		if d, ok := p["data"].(string); ok {
			raw = d
		}
	}
	if name == "" {
		name = "file"
	}
	if raw == "" {
		if u, ok := p["file_url"].(string); ok && u != "" {
			return textPart("[attachment: " + name + ", " + u + "]")
		}
		return textPart("[attachment: " + name + "]")
	}
	mime := ""
	payload := raw
	if strings.HasPrefix(raw, dataURLPrefix) {
		if i := strings.Index(raw, ","); i > 0 {
			payload = raw[i+1:]
			mime = strings.TrimPrefix(raw[:i], dataURLPrefix)
			if j := strings.Index(mime, ";"); j >= 0 {
				mime = mime[:j]
			}
		}
	}
	if mime != "" && !isTextMIME(mime) {
		return textPart("[attachment: " + name + " (" + mime + ")]")
	}
	text, total, truncated := decodeText(payload)
	if !truncated && total >= 0 && !isPrintable(text) {
		return textPart("[attachment: " + name + "]")
	}
	body := text
	if truncated {
		body += fmt.Sprintf("\n...[truncated, %d bytes total]", total)
	}
	label := "file"
	if name != "" {
		label = name
	}
	return textPart("[attachment: " + label + "]\n" + body)
}

func isTextMIME(m string) bool {
	m = strings.ToLower(strings.TrimSpace(m))
	switch m {
	case "application/json", "application/ld+json", "application/xml", "application/xhtml+xml",
		"application/yaml", "application/x-yaml", "application/toml",
		"application/javascript", "application/x-javascript", "application/x-sh",
		"application/x-python", "application/sql", "application/graphql":
		return true
	}
	return strings.HasPrefix(m, "text/")
}

// decodeText 解 base64（失败时按明文处理），截断到 fileTextMax。
func decodeText(s string) (text string, total int, truncated bool) {
	raw := []byte(s)
	if b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s)); err == nil && len(b) > 0 {
		raw = b
	}
	if len(raw) > fileTextMax {
		return safeCut(raw, fileTextMax), len(raw), true
	}
	return string(raw), len(raw), false
}

// safeCut 按 UTF-8 边界截断，避免切出半个汉字。
func safeCut(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	for n > 0 && !utf8.RuneStart(b[n]) {
		n--
	}
	return string(b[:n])
}

func isPrintable(s string) bool {
	if s == "" {
		return true
	}
	bad := 0
	for _, r := range s {
		if r == utf8.RuneError || (r < 0x20 && r != '\n' && r != '\r' && r != '\t') {
			bad++
		}
	}
	return bad*10 < len([]rune(s))
}

func base64Len(s string) int {
	n := len(strings.TrimSpace(s))
	if n == 0 {
		return 0
	}
	if i := strings.Index(s, ","); i > 0 && strings.HasPrefix(s, dataURLPrefix) {
		return base64Len(s[i+1:])
	}
	pad := 0
	if strings.HasSuffix(s, "==") {
		pad = 2
	} else if strings.HasSuffix(s, "=") {
		pad = 1
	}
	return n*3/4 - pad
}

// ---------------------------------------------------------------------------
// reasoning 字段
// ---------------------------------------------------------------------------

// asReasoning 把历史里的 reasoning_content / reasoning_details 改写成
// `reasoning`：WorkBuddy 丢弃 reasoning_content（magpie 实测，同段文字放
// reasoning 才到模型），不改写等于多轮思考上下文全丢。
func asReasoning(obj map[string]any) bool {
	msgs, ok := obj["messages"].([]any)
	if !ok {
		return false
	}
	changed := false
	for _, mi := range msgs {
		m, ok := mi.(map[string]any)
		if !ok || m["role"] != "assistant" {
			continue
		}
		rc, hasRC := m["reasoning_content"]
		rd, hasRD := m["reasoning_details"]
		if !hasRC && !hasRD {
			continue
		}
		text := ""
		if s, ok := rc.(string); ok && s != "" {
			text = s
		}
		if text == "" && hasRD {
			text = reasoningDetailsText(rd)
		}
		if text != "" {
			if cur, ok := m["reasoning"].(string); !ok || cur == "" {
				m["reasoning"] = text
			}
		}
		delete(m, "reasoning_content")
		delete(m, "reasoning_details")
		changed = true
	}
	return changed
}

func reasoningDetailsText(v any) string {
	items, ok := v.([]any)
	if !ok {
		return ""
	}
	var full, summary strings.Builder
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		switch m["type"] {
		case "reasoning.text":
			if s, ok := m["text"].(string); ok {
				full.WriteString(s)
			}
		case "reasoning.summary":
			if s, ok := m["summary"].(string); ok {
				summary.WriteString(s)
			}
		}
	}
	if full.Len() > 0 {
		return full.String()
	}
	return summary.String()
}

// ---------------------------------------------------------------------------
// 首条 system / 调用文本占位
// ---------------------------------------------------------------------------

func ensureLeadingSystem(obj map[string]any) bool {
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return false
	}
	if m, ok := msgs[0].(map[string]any); ok {
		if r, _ := m["role"].(string); r == "system" {
			return false
		}
	}
	obj["messages"] = append([]any{map[string]any{"role": "system", "content": defaultSystem}}, msgs...)
	return true
}

// callTextModel 是只有 tool_calls、content 为空的历史会被拒的模型（magpie
// callText：kimi-k3.1-pro 系）。
func callTextModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	return strings.HasPrefix(m, "kimi-k3.1-pro")
}

const callPlaceholder = "(tool call)"

func callText(obj map[string]any) bool {
	model, _ := obj["model"].(string)
	if !callTextModel(model) {
		return false
	}
	msgs, ok := obj["messages"].([]any)
	if !ok {
		return false
	}
	changed := false
	for _, mi := range msgs {
		m, ok := mi.(map[string]any)
		if !ok || m["role"] != "assistant" {
			continue
		}
		tcs, _ := m["tool_calls"].([]any)
		if len(tcs) == 0 || !emptyContent(m["content"]) {
			continue
		}
		m["content"] = callPlaceholder
		changed = true
	}
	return changed
}

func emptyContent(c any) bool {
	switch v := c.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case []any:
		for _, p := range v {
			pm, ok := p.(map[string]any)
			if !ok {
				return false
			}
			if t, _ := pm["text"].(string); t != "" {
				return false
			}
		}
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// 工具名净化
// ---------------------------------------------------------------------------

func validToolName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

func safeToolName(name string, taken map[string]bool) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	base := b.String()
	if base == "" {
		base = "tool"
	}
	n := base
	for i := 2; taken[n]; i++ {
		n = fmt.Sprintf("%s_%d", base, i)
	}
	taken[n] = true
	return n
}

// fitTools 修补工具定义，返回「净化名 → 客户端原名」的映射（空表示无改动）。
//   - 名字只允许 [A-Za-z0-9_-]，非法字符改 _（magpie safeName）
//   - JSON Schema：items 元组、pattern 里的 \0、无 type 的 enum、布尔子 schema、
//     required 非数组、未知 type、根不是 object（保守折叠）
func fitTools(obj map[string]any) map[string]string {
	tools, ok := obj["tools"].([]any)
	if !ok || len(tools) == 0 {
		return nil
	}
	taken := map[string]bool{}
	for _, ti := range tools {
		t, ok := ti.(map[string]any)
		if !ok {
			continue
		}
		fn, _ := t["function"].(map[string]any)
		if fn == nil {
			continue
		}
		if n, _ := fn["name"].(string); validToolName(n) {
			taken[n] = true
		}
	}
	names := map[string]string{}
	theirs := map[string]string{}
	for _, ti := range tools {
		t, ok := ti.(map[string]any)
		if !ok {
			continue
		}
		fn, _ := t["function"].(map[string]any)
		if fn == nil {
			continue
		}
		if n, _ := fn["name"].(string); n != "" && !validToolName(n) {
			safe := safeToolName(n, taken)
			names[safe] = n
			theirs[n] = safe
			fn["name"] = safe
		}
		params, ok := fn["parameters"].(map[string]any)
		if !ok {
			if fn["parameters"] != nil {
				fn["parameters"] = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			continue
		}
		fitSchema(params, 0)
		fitShape(params, 0)
		typeUnions(params, params, 0)
		objectRoot(params)
	}
	if len(theirs) > 0 {
		if msgs, ok := obj["messages"].([]any); ok {
			for _, mi := range msgs {
				m, ok := mi.(map[string]any)
				if !ok {
					continue
				}
				if tcs, ok := m["tool_calls"].([]any); ok {
					for _, ci := range tcs {
						c, ok := ci.(map[string]any)
						if !ok {
							continue
						}
						fn, _ := c["function"].(map[string]any)
						if fn == nil {
							continue
						}
						if n, _ := fn["name"].(string); theirs[n] != "" {
							fn["name"] = theirs[n]
						}
					}
				}
				if m["role"] == "tool" {
					if n, _ := m["name"].(string); theirs[n] != "" {
						m["name"] = theirs[n]
					}
				}
			}
		}
		if tc, ok := obj["tool_choice"].(map[string]any); ok {
			if fn, ok := tc["function"].(map[string]any); ok {
				if n, _ := fn["name"].(string); theirs[n] != "" {
					fn["name"] = theirs[n]
				}
			}
		}
	}
	return names
}

var jsonTypes = map[string]bool{
	"string": true, "number": true, "integer": true, "boolean": true,
	"object": true, "array": true, "null": true,
}

var subOne = []string{"items", "additionalItems", "unevaluatedItems", "contains", "not", "if", "then", "else", "propertyNames", "additionalProperties", "unevaluatedProperties"}
var subList = []string{"anyOf", "oneOf", "allOf", "prefixItems"}
var subMap = []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"}

func boolSchemaAllowed(key string) bool {
	return key == "additionalProperties" || key == "unevaluatedProperties"
}

func fitSchema(s map[string]any, depth int) {
	if s == nil || depth > 64 {
		return
	}
	if p, ok := s["pattern"].(string); ok && strings.Contains(p, `\0`) {
		np := strings.ReplaceAll(p, `\\0`, "\x00")
		np = strings.ReplaceAll(np, `\0`, `\u0000`)
		s["pattern"] = np
	}
	if p, _ := s["pattern"].(string); p == `^[^\uD800-\uDFFF]*$` {
		delete(s, "pattern")
	}
	if items, ok := s["items"].([]any); ok {
		kept := make([]any, 0, len(items))
		for _, it := range items {
			if m, ok := it.(map[string]any); ok {
				kept = append(kept, m)
			}
		}
		if len(kept) == 0 {
			s["items"] = map[string]any{}
		} else if len(kept) == 1 {
			s["items"] = kept[0]
		} else {
			s["items"] = map[string]any{"anyOf": kept}
		}
		delete(s, "additionalItems")
	}
	for _, k := range subOne {
		if v, ok := s[k]; ok {
			if m, ok := v.(map[string]any); ok {
				fitSchema(m, depth+1)
			}
		}
	}
	for _, k := range subList {
		if list, ok := s[k].([]any); ok {
			for _, v := range list {
				if m, ok := v.(map[string]any); ok {
					fitSchema(m, depth+1)
				}
			}
		}
	}
	for _, k := range subMap {
		if m, ok := s[k].(map[string]any); ok {
			for _, v := range m {
				if sm, ok := v.(map[string]any); ok {
					fitSchema(sm, depth+1)
				}
			}
		}
	}
}

func fitShape(s map[string]any, depth int) {
	if s == nil || depth > 64 {
		return
	}
	if raw, ok := s["type"]; ok {
		var list []string
		switch v := raw.(type) {
		case string:
			list = []string{v}
		case []any:
			for _, x := range v {
				if t, ok := x.(string); ok {
					list = append(list, t)
				}
			}
		}
		seen := map[string]bool{}
		var uniq []string
		for _, t := range list {
			t = strings.ToLower(t)
			if jsonTypes[t] && !seen[t] {
				seen[t] = true
				uniq = append(uniq, t)
			}
		}
		var want any
		switch len(uniq) {
		case 0:
			want = nil
		case 1:
			want = uniq[0]
		default:
			arr := make([]any, len(uniq))
			for i, t := range uniq {
				arr[i] = t
			}
			want = arr
		}
		if want == nil {
			delete(s, "type")
		} else {
			s["type"] = want
		}
	}
	if req, ok := s["required"]; ok {
		list, ok := req.([]any)
		if !ok {
			delete(s, "required")
		} else {
			kept := make([]any, 0, len(list))
			for _, k := range list {
				if _, ok := k.(string); ok {
					kept = append(kept, k)
				}
			}
			s["required"] = kept
		}
	}
	fitEnum(s)
	for _, k := range subOne {
		v, ok := s[k]
		if !ok {
			continue
		}
		if b, ok := v.(bool); ok && !boolSchemaAllowed(k) {
			if b {
				s[k] = map[string]any{}
			} else {
				s[k] = map[string]any{"not": map[string]any{}}
			}
		}
		if m, ok := s[k].(map[string]any); ok {
			fitShape(m, depth+1)
		}
	}
	for _, k := range subList {
		list, ok := s[k].([]any)
		if !ok {
			continue
		}
		for i, v := range list {
			if b, ok := v.(bool); ok {
				if b {
					list[i] = map[string]any{}
				} else {
					list[i] = map[string]any{"not": map[string]any{}}
				}
			}
			if m, ok := list[i].(map[string]any); ok {
				fitShape(m, depth+1)
			}
		}
	}
	for _, k := range subMap {
		m, ok := s[k].(map[string]any)
		if !ok {
			continue
		}
		for name, v := range m {
			if b, ok := v.(bool); ok {
				if b {
					m[name] = map[string]any{}
				} else {
					m[name] = map[string]any{"not": map[string]any{}}
				}
			}
			if sm, ok := m[name].(map[string]any); ok {
				fitShape(sm, depth+1)
			}
		}
	}
}

func valueType(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case []any:
		return "array"
	case float64:
		if x == float64(int64(x)) {
			return "integer"
		}
		return "number"
	case int64:
		return "integer"
	case int:
		return "integer"
	case string:
		return "string"
	case bool:
		return "boolean"
	case map[string]any:
		return "object"
	}
	return "unknown"
}

func fitEnum(s map[string]any) {
	raw, ok := s["enum"]
	if !ok {
		return
	}
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		delete(s, "enum")
		return
	}
	listed := map[string]bool{}
	switch t := s["type"].(type) {
	case string:
		listed[t] = true
	case []any:
		for _, x := range t {
			if str, ok := x.(string); ok {
				listed[str] = true
			}
		}
	}
	nonNull := 0
	for t := range listed {
		if t != "null" {
			nonNull++
		}
	}
	if nonNull == 1 {
		return
	}
	byType := map[string][]any{}
	var order []string
	for _, v := range list {
		t := valueType(v)
		if _, ok := byType[t]; !ok {
			order = append(order, t)
		}
		byType[t] = append(byType[t], v)
	}
	if ints, ok := byType["integer"]; ok {
		byType["number"] = append(byType["number"], ints...)
		delete(byType, "integer")
	}
	hasNull := false
	if _, ok := byType["null"]; ok {
		delete(byType, "null")
		hasNull = true
	}
	if len(byType) <= 1 {
		t := ""
		for k := range byType {
			t = k
		}
		var want any
		if t == "" {
			want = "null"
		} else if hasNull {
			want = []any{t, "null"}
		} else {
			want = t
		}
		s["type"] = want
		return
	}
	var split []any
	for _, t := range order {
		vs, ok := byType[t]
		if !ok {
			continue
		}
		split = append(split, map[string]any{"type": t, "enum": vs})
	}
	if hasNull {
		split = append(split, map[string]any{"type": "null"})
	}
	delete(s, "enum")
	delete(s, "type")
	if anyOf, ok := s["anyOf"].([]any); ok && anyOf != nil {
		allOf, _ := s["allOf"].([]any)
		s["allOf"] = append(allOf, map[string]any{"anyOf": split})
	} else {
		s["anyOf"] = split
	}
}

func localRef(root, s map[string]any) map[string]any {
	ref, _ := s["$ref"].(string)
	if !strings.HasPrefix(ref, "#/") {
		return s
	}
	var at any = root
	for _, k := range strings.Split(ref[2:], "/") {
		k = strings.ReplaceAll(k, "~1", "/")
		k = strings.ReplaceAll(k, "~0", "~")
		m, ok := at.(map[string]any)
		if !ok {
			return s
		}
		at = m[k]
	}
	if m, ok := at.(map[string]any); ok {
		return m
	}
	return s
}

func objectBranch(root, b map[string]any, seen map[string]bool, depth int) bool {
	if b == nil || depth > 16 {
		return false
	}
	if t, ok := b["type"]; ok {
		return t == "object"
	}
	ref, _ := b["$ref"].(string)
	if ref == "" || seen[ref] {
		return false
	}
	seen[ref] = true
	t := localRef(root, b)
	return objectBranch(root, t, seen, depth+1)
}

func typeUnions(s, root map[string]any, depth int) {
	if s == nil || depth > 64 {
		return
	}
	if _, has := s["type"]; !has {
		if oneOf, ok := s["oneOf"].([]any); ok && len(oneOf) > 0 {
			all := true
			for _, b := range oneOf {
				bm, ok := b.(map[string]any)
				if !ok || !objectBranch(root, bm, map[string]bool{}, 0) {
					all = false
					break
				}
			}
			if all {
				s["type"] = "object"
			}
		}
	}
	for _, k := range subOne {
		if m, ok := s[k].(map[string]any); ok {
			typeUnions(m, root, depth+1)
		}
	}
	for _, k := range subList {
		if list, ok := s[k].([]any); ok {
			for _, v := range list {
				if m, ok := v.(map[string]any); ok {
					typeUnions(m, root, depth+1)
				}
			}
		}
	}
	for _, k := range subMap {
		if m, ok := s[k].(map[string]any); ok {
			for _, v := range m {
				if sm, ok := v.(map[string]any); ok {
					typeUnions(sm, root, depth+1)
				}
			}
		}
	}
}

// objectRoot 保守版：根不是 object 或带 union 时，把能安全合并的对象分支
// 并进根。任一分支读不懂（非对象、$ref 循环、深度超限）就整体放弃折叠，
// 只补 type=object（不丢字段，也不改变任何字段的既有语义）。
func objectRoot(ps map[string]any) {
	unions := []string{}
	for _, k := range []string{"allOf", "anyOf", "oneOf"} {
		if list, ok := ps[k].([]any); ok && len(list) > 0 {
			unions = append(unions, k)
		}
	}
	if ps["type"] == "object" && len(unions) == 0 {
		return
	}
	own, _ := ps["properties"].(map[string]any)
	if own == nil {
		own = map[string]any{}
	}
	required := map[string]bool{}
	if list, ok := ps["required"].([]any); ok {
		for _, k := range list {
			if s, ok := k.(string); ok {
				required[s] = true
			}
		}
	}
	merge := func(branches []any, all bool) bool {
		for _, b := range branches {
			bm, ok := b.(map[string]any)
			if !ok {
				return false
			}
			bm = localRef(ps, bm)
			if t, ok := bm["type"]; ok && t != "object" && !all {
				return false
			}
			props, _ := bm["properties"].(map[string]any)
			if props == nil {
				if all {
					continue
				}
				return false
			}
			for name, v := range props {
				if _, dup := own[name]; !dup {
					own[name] = v
				}
			}
			if list, ok := bm["required"].([]any); ok {
				for _, k := range list {
					if s, ok := k.(string); ok {
						required[s] = true
					}
				}
			}
		}
		return true
	}
	for _, k := range unions {
		list, _ := ps[k].([]any)
		if k == "allOf" {
			if !merge(list, true) {
				ps["type"] = "object"
				return
			}
			continue
		}
		if !merge(list, false) {
			ps["type"] = "object"
			return
		}
	}
	for _, k := range unions {
		delete(ps, k)
	}
	ps["type"] = "object"
	ps["properties"] = own
	if len(required) > 0 {
		list := make([]any, 0, len(required))
		for k := range required {
			list = append(list, k)
		}
		ps["required"] = list
	}
}

// ---------------------------------------------------------------------------
// 默认思考档
// ---------------------------------------------------------------------------

// smallBudget：输出预算不超过它的请求视为客户端自己的短请求（标题/分类），
// 不注入默认思考档，免得预算全花在思考上（magpie SMALL_BUDGET）。
const smallBudget = 1024

func namesEffort(obj map[string]any) bool {
	if _, ok := obj["reasoning_effort"]; ok {
		return true
	}
	if r, ok := obj["reasoning"].(map[string]any); ok {
		if _, ok := r["effort"]; ok {
			return true
		}
	}
	return false
}

func injectDefaultEffort(obj map[string]any, lookup func(string) string) bool {
	if lookup == nil || namesEffort(obj) {
		return false
	}
	if limit, ok := obj["max_tokens"].(float64); ok && limit > 0 && limit <= smallBudget {
		return false
	}
	if limit, ok := obj["max_tokens"].(int64); ok && limit > 0 && limit <= smallBudget {
		return false
	}
	model, _ := obj["model"].(string)
	effort := lookup(model)
	if effort == "" {
		return false
	}
	obj["reasoning_effort"] = effort
	return true
}

// ---------------------------------------------------------------------------
// 工具名回名（响应侧）
// ---------------------------------------------------------------------------
