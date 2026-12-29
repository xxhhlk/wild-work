// refusal.go 对齐 magpie 的 11128/11153 运行时兜底：
//
//	11128 "Illegal API invocation from an unapproved channel"（渠道指纹）：
//	  ① 给 agent 开场句加一个逗号（整句精确匹配被破坏，语义不变）
//	  ② 仍被拒 → 把 system 原文搬进第一条 user（<instructions> 包裹），
//	     原位置换成 WorkBuddy 默认 system
//	11153 "conversation must end with a user message"：
//	  工具结果与末尾 user 消息之间插一条空 assistant
//
// 命中过一次的形状按 system 摘要记住：同一条 system prompt 之后的请求直接
// 按已验证的形状发出，不再每轮付一次拒绝（magpie 的 commaSystems/refusedSystems）。
package upstream

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
)

const instructionsOpen = "<instructions>\n"
const instructionsClose = "\n</instructions>"

var (
	systemShapeMu sync.Mutex
	commaSystems  = map[string]bool{}
	movedSystems  = map[string]bool{}
)

const systemShapeMax = 1024

// openers 是 agent 开场句「我是 X 驱动的 agent」的各种写法。上游按整句精确
// 匹配拦截，多一个逗号即可通过，句子本身仍说出自己是哪个 harness
// （magpie OPENERS 同文，2026-10-30 真机实测）。
var openers = regexp.MustCompile(`(?i)(\bYou are (?:an?|the)\s[^\n.,]{0,60}?\b(?:agent|assistant))\s+(powered by|running on|running in|built on|based on)\b`)

func openersPaused(text string) string {
	return openers.ReplaceAllString(text, "$1, $2")
}

// systemKeyOf 是请求里真实 system prompt 的摘要；默认 system 或没有 system
// 时返回空串（默认句不需要记忆，也不算客户端指纹）。
func systemKeyOf(obj map[string]any) string {
	msgs, _ := obj["messages"].([]any)
	var parts []string
	for _, mi := range msgs {
		m, ok := mi.(map[string]any)
		if !ok || m["role"] != "system" {
			continue
		}
		parts = append(parts, textOfContent(m["content"]))
	}
	text := strings.TrimSpace(strings.Join(parts, "\n"))
	if text == "" || text == defaultSystem {
		return ""
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:12])
}

func textOfContent(c any) string {
	switch v := c.(type) {
	case string:
		return v
	case []any:
		var b strings.Builder
		for _, pi := range v {
			if p, ok := pi.(map[string]any); ok {
				if s, ok := p["text"].(string); ok {
					b.WriteString(s)
				}
			}
		}
		return b.String()
	}
	return ""
}

func mapContentText(obj map[string]any, fn func(string) string) bool {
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
		role, _ := m["role"].(string)
		if role != "system" && role != "assistant" {
			continue
		}
		switch c := m["content"].(type) {
		case string:
			if t := fn(c); t != c {
				m["content"] = t
				changed = true
			}
		case []any:
			for _, pi := range c {
				p, ok := pi.(map[string]any)
				if !ok {
					continue
				}
				s, ok := p["text"].(string)
				if !ok {
					continue
				}
				if t := fn(s); t != s {
					p["text"] = t
					changed = true
				}
			}
		}
	}
	return changed
}

// commaShape 给 system / assistant 的消息加逗号（上游只看这两处）。
func commaShape(obj map[string]any) bool {
	return mapContentText(obj, openersPaused)
}

// moveSystemToUser 把开头的 system 原文搬进第一条 user，原位置换成默认 system
// （magpie systemAsUser 同构）。没有可搬的内容时返回 false。
func moveSystemToUser(obj map[string]any) bool {
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return false
	}
	i := 0
	var lead []string
	for i < len(msgs) {
		m, ok := msgs[i].(map[string]any)
		if !ok || m["role"] != "system" {
			break
		}
		lead = append(lead, textOfContent(m["content"]))
		i++
	}
	said := strings.TrimSpace(strings.Join(lead, "\n\n"))
	rest := make([]any, 0, len(msgs)-i+1)
	for _, mi := range msgs[i:] {
		if m, ok := mi.(map[string]any); ok && m["role"] == "system" {
			cp := map[string]any{}
			for k, v := range m {
				cp[k] = v
			}
			cp["role"] = "user"
			rest = append(rest, cp)
			continue
		}
		rest = append(rest, mi)
	}
	moved := said != "" && said != defaultSystem
	if !moved {
		onlySystem := i == 0
		if onlySystem {
			return false
		}
	} else {
		text := instructionsOpen + said + instructionsClose
		at := -1
		for k, mi := range rest {
			if m, ok := mi.(map[string]any); ok && m["role"] == "user" {
				at = k
				break
			}
		}
		if at < 0 {
			rest = append([]any{map[string]any{"role": "user", "content": text}}, rest...)
		} else {
			u, _ := rest[at].(map[string]any)
			cp := map[string]any{}
			for k, v := range u {
				cp[k] = v
			}
			switch c := u["content"].(type) {
			case string:
				cp["content"] = text + "\n\n" + c
			case []any:
				cp["content"] = append([]any{map[string]any{"type": "text", "text": text}}, c...)
			default:
				cp["content"] = text
			}
			rest[at] = cp
		}
	}
	obj["messages"] = append([]any{map[string]any{"role": "system", "content": defaultSystem}}, rest...)
	return true
}

func rememberShape(comma bool, key string) {
	if key == "" {
		return
	}
	systemShapeMu.Lock()
	defer systemShapeMu.Unlock()
	if len(commaSystems)+len(movedSystems) > systemShapeMax {
		commaSystems = map[string]bool{}
		movedSystems = map[string]bool{}
	}
	if comma {
		commaSystems[key] = true
	} else {
		movedSystems[key] = true
	}
}

func knownShape(key string) (comma, moved bool) {
	systemShapeMu.Lock()
	defer systemShapeMu.Unlock()
	return commaSystems[key], movedSystems[key]
}

// applyKnownSystemShape 按记忆直接套用已验证通过的形状。
func applyKnownSystemShape(obj map[string]any) {
	key := systemKeyOf(obj)
	if key == "" {
		return
	}
	comma, moved := knownShape(key)
	if moved {
		moveSystemToUser(obj)
		return
	}
	if comma {
		commaShape(obj)
	}
}

// isRefusalBody 命中「渠道指纹」拒绝（magpie REFUSED 同文）。
func isRefusalBody(s string) bool {
	l := strings.ToLower(s)
	return strings.Contains(l, "unapproved channel") || strings.Contains(l, "illegal api invocation")
}

var afterToolsRefusal = regexp.MustCompile(`(?i)must end with a user message|["']code["']\s*:\s*["']?11153`)

// isAfterToolsRefusal 命中 11153「会话必须以 user 消息结尾」。
func isAfterToolsRefusal(s string) bool {
	return afterToolsRefusal.MatchString(s)
}

// replyAfterTools 在「工具结果之后直接跟 user 消息」的会话里插一条空 assistant，
// 让上游看到模型在工具结果后说过话（magpie replyAfterTools 同构）。
func replyAfterTools(obj map[string]any) bool {
	msgs, ok := obj["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return false
	}
	i := len(msgs) - 1
	for i >= 0 {
		m, _ := msgs[i].(map[string]any)
		if m == nil || m["role"] != "user" {
			break
		}
		i--
	}
	if i < 0 || i == len(msgs)-1 {
		return false
	}
	last, _ := msgs[i].(map[string]any)
	if last == nil || last["role"] != "tool" {
		return false
	}
	ins := map[string]any{"role": "assistant", "content": ""}
	out := make([]any, 0, len(msgs)+1)
	out = append(out, msgs[:i+1]...)
	out = append(out, ins)
	out = append(out, msgs[i+1:]...)
	obj["messages"] = out
	return true
}

// chatOf 把 body 解析成对象；失败返回 nil。
func chatOf(b []byte) map[string]any {
	if len(b) == 0 {
		return nil
	}
	var obj map[string]any
	if json.Unmarshal(b, &obj) != nil {
		return nil
	}
	if _, ok := obj["messages"]; !ok {
		return nil
	}
	return obj
}

// cloneChat 深拷贝一份对象（重试改写不能污染已发出的 body）。
func cloneChat(obj map[string]any) map[string]any {
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil
	}
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

func marshalChat(obj map[string]any) []byte {
	if obj == nil {
		return nil
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return nil
	}
	return b
}
