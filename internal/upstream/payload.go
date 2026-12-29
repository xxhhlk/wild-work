// payload.go 改写发往上游的 chat 请求体：
//  1. 强制 stream:true（上游拒绝非流式）
//  2. tool_choice 归一化（上游该字段是 string，对象形式会 400 code=11101）
//  3. 与 magpie 对齐的整形：内容分片归一、首条 system 补齐、reasoning 字段、
//     工具名/Schema 修补、默认思考档（见 shape.go）
package upstream

import (
	"encoding/json"
	"log"
	"strings"
)

// shapeOptions 是请求整形的运行时参数（零值即通用整形）。
type shapeOptions struct {
	// workbuddy 开启 WorkBuddy 专有步骤：补首条 system、kimi 调用占位、
	// 默认思考档、已通过形状的记忆。其它渠道（deepai 等）保持原样。
	workbuddy bool
	// defaultEffort 按模型取上游目录声明的默认思考档（空表示不注入）。
	defaultEffort func(model string) string
}

// PrepareBody 单 pass 改写；无法解析时原样返回。兼容旧调用方（其他渠道/测试）。
func PrepareBody(src []byte) []byte {
	out, _ := prepareBody(src, shapeOptions{})
	return out
}

// prepareBodyWithNames 同 PrepareBody，额外返回「净化后的工具名 → 客户端原名」
// 的映射，供响应侧把工具名还原。
func prepareBodyWithNames(src []byte, opt shapeOptions) ([]byte, map[string]string) {
	return prepareBody(src, opt)
}

func prepareBody(src []byte, opt shapeOptions) ([]byte, map[string]string) {
	if len(src) == 0 {
		return src, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(src, &obj); err != nil {
		return src, nil
	}
	obj["stream"] = true
	// max_completion_tokens → max_tokens 翻译（吸收 PR #116，Closes #117）：
	// OpenAI 规范里 max_tokens 已 deprecated、max_completion_tokens 是新字段
	// （o-series 起引入）；DeepSeek Harness 等新客户端只发别名。WorkBuddy 上游
	//（CN /v2 与 global /console 同源，见 context_catalog「两区是同一套 API 的两次
	// 部署」实测结论）只认 max_tokens——别名透传会被上游忽略后回落默认输出上限
	//（实测 32000），长流任务被截。
	//   - 显式 max_tokens 存在 → 原样保留（显式优先，别名只删不译）；
	//   - 别名值为 0/null/负数/非数值 → 不翻译（0/null 语义是「未设置」，走上游
	//     默认；负数是非法值，翻译等于把垃圾搬进 max_tokens）；
	//   - 翻译后删别名字段（上游 Go struct 未知字段宽松，但留着徒增 body 体积与
	//     排障噪音）。
	translateMaxCompletionTokens(obj)
	// stream_options 仅当 body 未显式带时补 {include_usage: true}（D7）：
	// 官方 CLI 流式必发该字段，上游据此在末帧返回 usage 用量；显式带则不覆盖。
	if _, has := obj["stream_options"]; !has {
		obj["stream_options"] = map[string]any{"include_usage": true}
	}
	// 内容分片归一（file/document/audio → text）放在最前：上游只认 text 与
	// image_url，其它类型整条请求 400 11101，且之后每条重放都会再撞。
	normalizeParts(obj)
	normalizeRoles(obj) // developer → system（上游对 developer 角色触发内容过滤误杀）
	// 历史思考改写成 reasoning：WorkBuddy 丢弃 reasoning_content（magpie 实测）。
	asReasoning(obj)
	if opt.workbuddy {
		// 只有 tool_calls、content 为空的 assistant 历史在 kimi-k3.1-pro 上会被拒。
		callText(obj)
		// 首条必须是 system（上游 11128 "first message is not system prompt"）。
		ensureLeadingSystem(obj)
	}
	// 工具名净化 + JSON Schema 修补（Kimi/deepseek 对 enum/items/根类型挑剔）。
	names := fitTools(obj)
	normalizeToolChoice(obj)

	// tool 配对修补（见 tool_pairing.go）：先全量修补（补悬空/删孤儿/重排），
	// 再走 repack+cleanup 兜底（后者管到 Repair 跳过的空 id 边角）。所有模型一律
	// 执行（独立于 deepseek-only 的 sanitize 开关）。这是「让请求通过」的安全网——
	// 不完整配对的 tool_calls/tool 结果会让上游对之后每条消息都返 400，必须先行剔除；
	// 插在结果中间的非 tool 消息（Codex image_resize_notice）同样判配对断裂。
	//
	// 注：server 层已在转发前调过 RepairToolPairing（覆盖含自定义渠道在内的全渠道），
	// 这里是第二道——两条路径同一份判据，对已规整输入均零改动（快筛后直接返回）。
	if msgs, ok := obj["messages"].([]any); ok {
		msgs, _ = repackToolResultBlocks(msgs)
		msgs, _ = cleanupOrphanToolCalls(msgs)
		// 无改动时两步都返回原 slice，这里回写等于零操作；任一步重排/删除
		// （哪怕后续步骤零改动）也必须落到 obj——不能只在「最后一步改动」时回写，
		// 否则 repack 单独生效的结果会被原 slice 覆盖丢失。
		obj["messages"] = msgs
	}
	if opt.workbuddy {
		// 客户端没点名思考档时按上游目录的默认档注入（短输出预算不注入）。
		injectDefaultEffort(obj, opt.defaultEffort)
	}
	// 出站脱敏（规则见 sanitize.go）
	sanitizeMessagesInPlace(obj)
	if opt.workbuddy {
		// 记忆：这个 system prompt 之前用「加逗号」或「搬进 user」通过过，本次直接照做。
		applyKnownSystemShape(obj)
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return src, nil
	}
	return out, names
}

// translateMaxCompletionTokens 把 OpenAI 别名 max_completion_tokens 翻译为上游
// 认的 max_tokens（吸收 PR #116）。调用点在 PrepareBodyOptWithEffortsAndDefault
// 管线 stream 强制之后（同一预处理管线挂载，任务书 prompt-too-long §3）。
// 规则：显式 max_tokens 优先（别名只删）；别名非正数值（0/null/负数）不翻译；
// 非数值别名（字符串等畸形）不翻译（原样透传由上游报 11101 参数错）。
// 两域同口径：CN /v2 与 global /console 是同一套 API（见 context_catalog 文件头
// 实测结论），翻译不分 realm——global 域上游同样只认 max_tokens。
func translateMaxCompletionTokens(obj map[string]any) {
	alias, has := obj["max_completion_tokens"]
	delete(obj, "max_completion_tokens") // 无论翻译与否，别名一律删（见上方注释）
	if !has {
		return
	}
	if _, explicit := obj["max_tokens"]; explicit {
		return // 显式 max_tokens 优先：别名只删不译
	}
	// json.Unmarshal 数字 → float64（整数去整后回写，避免 1.28e5 科学计数法/小数尾
	// 巴进上游 body）；其他数值类型防御性兼容（int 家族——手构造 map 的调用方）。
	switch v := alias.(type) {
	case float64:
		if v > 0 && v == float64(int64(v)) {
			obj["max_tokens"] = int64(v)
		}
	case int64:
		if v > 0 {
			obj["max_tokens"] = v
		}
	case int:
		if v > 0 {
			obj["max_tokens"] = int64(v)
		}
	}
}

// normalizeRoles 把 messages 里的 developer 角色归一为 system。
//
// 背景：上游对 messages 的 role 字段做白名单校验，developer 不在白名单内，
// 命中即 HTTP 400 code=11128。developer 是 OpenAI 新规范里 system 的别名
// （Codex / Cursor 等新客户端用它承载 system 级指令），改写为 system 不丢语义。
//
// 此归一化是「协议兼容」（补上游 role 白名单），不是「内容脱敏」，
// 因此有意与 SanitizeFingerprints / sanitize 参数解耦：即使 sanitize=false 也照常归一。
//
// 只认 developer 这一个值：其余 role（system/user/assistant/tool/任意未知值）一律原样保留，
// 不合并、不重排、不删除任何消息（上游对多 system 的行为尚未实测，合并会引入新变量）。
func NormalizeRoles(obj map[string]any) {
	normalizeRoles(obj)
}

// normalizeRoles 是 NormalizeRoles 的实现体（保留原签名供包内 PrepareBody 调用）。
//
// 2026-10-18 导出 NormalizeRoles 的原因：本仓此前有 10 处渠道各自复制了这段逻辑，
// 而 officeace 漏做 ⇒ DSH 一发 developer 角色就必 400 ModelArts.81001
// （role 白名单不含 developer）。凡「不走 upstream.PrepareBody」的渠道，
// 请直接调 NormalizeRoles，不要再复制第 11 份。
func normalizeRoles(obj map[string]any) {
	msgs, ok := obj["messages"].([]any)
	if !ok {
		return
	}
	for i, m := range msgs {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		role, ok := msg["role"].(string)
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(role), "developer") {
			msg["role"] = "system"
			log.Printf("[upstream] role normalized developer->system idx=%d", i)
		}
	}
}

// normalizeToolChoice 按上游 Go struct（string 类型）改写 OpenAI tool_choice。
//   - "none"            → 删 tool_choice + 删 tools/functions
//   - {"type":"none"}   → 同上
//   - {"type":"auto"/"required"} → 字符串 "auto"/"required"
//   - {"type":"function","function":{"name":"x"}} → 字符串 "x"
//   - 其他对象/非标量 → 删 tool_choice
func normalizeToolChoice(obj map[string]any) {
	suppress := func() {
		delete(obj, "tools")
		delete(obj, "functions")
	}
	tc, present := obj["tool_choice"]
	if !present {
		return
	}
	switch v := tc.(type) {
	case string:
		if strings.EqualFold(strings.TrimSpace(v), "none") {
			delete(obj, "tool_choice")
			suppress()
		}
	case map[string]any:
		typ, _ := v["type"].(string)
		typ = strings.ToLower(strings.TrimSpace(typ))
		switch typ {
		case "none":
			delete(obj, "tool_choice")
			suppress()
		case "auto", "required":
			obj["tool_choice"] = typ
		case "function":
			name := ""
			if fn, ok := v["function"].(map[string]any); ok {
				name, _ = fn["name"].(string)
			}
			if name == "" {
				name, _ = v["name"].(string)
			}
			if name = strings.TrimSpace(name); name != "" {
				obj["tool_choice"] = name
			} else {
				obj["tool_choice"] = "auto"
			}
		default:
			delete(obj, "tool_choice")
		}
	default:
		delete(obj, "tool_choice")
	}
}
