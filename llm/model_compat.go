package llm

import "strings"

// ModelCompat 描述单个模型族的协议与工具 Schema 兼容性策略。
//
// 集中管理各模型/网关的已知兼容差异，避免厂商特判散落在调用点。
type ModelCompat struct {
	// DowngradeRequiredToolChoice 表示该模型（如思考模式下的 deepseek-*）
	// 拒绝 tool_choice="required"，需要降级为 "auto"。
	DowngradeRequiredToolChoice bool

	// EnsureObjectProperties 为缺失 "properties" 字段的 type:"object" 节点补齐空对象 {}，
	// 避免 GLM / Gemini 等严格校验网关返回 HTTP 400。
	EnsureObjectProperties bool

	// OmitSchemaPatterns 预先剥离工具 Schema 中的 "pattern" 正则约束关键字。
	OmitSchemaPatterns bool

	// OmitSchemaLengthLimits 预先剥离 minLength / maxLength / minItems / maxItems。
	OmitSchemaLengthLimits bool

	// RetryOmitUnsupportedSchema 当上游因工具 Schema 校验关键字返回 HTTP 400/422 时，
	// 允许编排层在未输出任何内容前剥离扩展校验关键字并原地单次退避重试。
	RetryOmitUnsupportedSchema bool
}

// normalizeModelFamily 剥离最后一个 '/' 之前的供应商/路由命名空间并转小写。
// 例如 "openrouter/deepseek/deepseek-reasoner" -> "deepseek-reasoner"。
func normalizeModelFamily(modelID string) string {
	m := strings.ToLower(strings.TrimSpace(modelID))
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	return m
}

// CompatForModel 返回指定模型 ID 对应的兼容性配置。
func CompatForModel(modelID string) ModelCompat {
	compat := ModelCompat{
		EnsureObjectProperties:     true,
		RetryOmitUnsupportedSchema: true,
	}

	family := normalizeModelFamily(modelID)
	switch {
	case strings.HasPrefix(family, "deepseek-"):
		compat.DowngradeRequiredToolChoice = true
	case strings.HasPrefix(family, "glm-"):
		compat.EnsureObjectProperties = true
	case strings.HasPrefix(family, "gemini-"):
		compat.EnsureObjectProperties = true
		compat.OmitSchemaPatterns = true
	case strings.HasPrefix(family, "kimi-"):
		compat.EnsureObjectProperties = true
	case strings.HasPrefix(family, "qwen"):
		compat.EnsureObjectProperties = true
	case strings.HasPrefix(family, "nemotron"):
		compat.EnsureObjectProperties = true
	}

	return compat
}
