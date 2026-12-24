package llm

import (
	"context"
	"encoding/json"

	"github.com/kasuganosora/thinkbot/util/traceid"
)

func modelIDForParams(p GenerateParams) string {
	if p.Model != nil {
		return p.Model.ID
	}
	return ""
}

// streamSingleStepWithSchemaRetry 为 OrchestrateStream(MaxSteps==0) 提供单次工具 Schema
// 拒绝退避重试：仅在尚未向下游发出任何实质片段前拦截 ToolSchemaRejected 的 ErrorPart，
// 排空失败流并剥离扩展校验关键字重连一次。
func streamSingleStepWithSchemaRetry(ctx context.Context, prov Provider, params GenerateParams, baseTools []Tool, compat ModelCompat) (*StreamResult, error) {
	provSR, err := prov.DoStream(ctx, params)
	if err != nil {
		if IsToolSchemaRejectedError(err) {
			if logger := traceid.L(ctx); logger != nil {
				logger.Warnw("tool schema rejected on single-step stream start, retrying once with validation keywords stripped",
					"provider", prov.Name(), "model", modelIDForParams(params))
			}
			params.Tools = sanitizeToolsForModel(baseTools, compat, true)
			return prov.DoStream(ctx, params)
		}
		return nil, err
	}

	out := make(chan StreamPart, 64)
	go func() {
		defer close(out)
		send := func(part StreamPart) bool {
			select {
			case out <- part:
				return true
			case <-ctx.Done():
				return false
			}
		}

		emitted := false
		retried := false
		var bufferedPreParts []StreamPart
		flushPreParts := func() bool {
			for _, bp := range bufferedPreParts {
				if !send(bp) {
					bufferedPreParts = nil
					return false
				}
			}
			bufferedPreParts = nil
			return true
		}
		for part := range provSR.Stream {
			if retried {
				continue
			}
			switch p := part.(type) {
			case *ErrorPart:
				if !emitted && IsToolSchemaRejectedError(p.Error) {
					retried = true
					bufferedPreParts = nil
					if logger := traceid.L(ctx); logger != nil {
						logger.Warnw("tool schema rejected on single-step stream, retrying once with validation keywords stripped",
							"provider", prov.Name(), "model", modelIDForParams(params))
					}
					continue
				}
				if !flushPreParts() {
					return
				}
				if !send(part) {
					return
				}
				continue
			case *TextDeltaPart:
				if p.Text != "" {
					emitted = true
				}
			case *ReasoningDeltaPart:
				if p.Text != "" {
					emitted = true
				}
			case *StreamToolCallPart:
				emitted = true
			}
			if !emitted {
				bufferedPreParts = append(bufferedPreParts, part)
				continue
			}
			if len(bufferedPreParts) > 0 {
				if !flushPreParts() {
					return
				}
			}
			if !send(part) {
				return
			}
		}

		if !retried {
			if len(bufferedPreParts) > 0 {
				_ = flushPreParts()
			}
			return
		}
		params.Tools = sanitizeToolsForModel(baseTools, compat, true)
		retrySR, rerr := prov.DoStream(ctx, params)
		if rerr != nil {
			send(&ErrorPart{Error: rerr})
			return
		}
		for part := range retrySR.Stream {
			if !send(part) {
				return
			}
		}
	}()

	return &StreamResult{Stream: out}, nil
}

var stripValidationSchemaKeys = map[string]struct{}{
	"pattern":              {},
	"format":               {},
	"minLength":            {},
	"maxLength":            {},
	"minItems":             {},
	"maxItems":             {},
	"uniqueItems":          {},
	"minimum":              {},
	"maximum":              {},
	"exclusiveMinimum":     {},
	"exclusiveMaximum":     {},
	"multipleOf":           {},
	"minProperties":        {},
	"maxProperties":        {},
	"additionalProperties": {},
	"$schema":              {},
}

var lengthLimitSchemaKeys = map[string]struct{}{
	"minLength": {},
	"maxLength": {},
	"minItems":  {},
	"maxItems":  {},
}

// sanitizeToolsForModel 生成面向模型发送的工具切片副本，按 compat 与退避开关净化
// 每个工具的 Parameters JSON Schema。
//
// 严格非破坏式：绝不原地修改输入切片、Tool.Parameters map、ToolDeferral.full 或 toolMap。
// Parameters 为 nil 的延迟占位工具保持 nil 不变。
func sanitizeToolsForModel(tools []Tool, compat ModelCompat, stripAllValidationKeywords bool) []Tool {
	if len(tools) == 0 {
		return tools
	}
	if !compat.EnsureObjectProperties && !compat.OmitSchemaPatterns && !compat.OmitSchemaLengthLimits && !stripAllValidationKeywords {
		return tools
	}

	out := make([]Tool, len(tools))
	for i, t := range tools {
		out[i] = t
		if t.Parameters == nil {
			continue
		}
		out[i].Parameters = sanitizeToolParametersValue(t.Parameters, compat, stripAllValidationKeywords)
	}
	return out
}

func sanitizeToolParametersValue(raw any, compat ModelCompat, stripAll bool) any {
	switch v := raw.(type) {
	case map[string]any:
		return sanitizeSchemaObject(v, compat, stripAll)
	case json.RawMessage:
		var m map[string]any
		if err := json.Unmarshal(v, &m); err != nil || m == nil {
			return raw
		}
		return sanitizeSchemaObject(m, compat, stripAll)
	case []byte:
		var m map[string]any
		if err := json.Unmarshal(v, &m); err != nil || m == nil {
			return raw
		}
		return sanitizeSchemaObject(m, compat, stripAll)
	default:
		// 其余自定义结构体（如未走 resolveSchema 的直接调用）转为 map 后深拷贝净化。
		data, err := json.Marshal(raw)
		if err != nil {
			return raw
		}
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil || m == nil {
			return raw
		}
		return sanitizeSchemaObject(m, compat, stripAll)
	}
}

func sanitizeSchemaObject(src map[string]any, compat ModelCompat, stripAll bool) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		if stripAll {
			if _, drop := stripValidationSchemaKeys[k]; drop {
				continue
			}
		} else {
			if compat.OmitSchemaPatterns && k == "pattern" {
				continue
			}
			if compat.OmitSchemaLengthLimits {
				if _, drop := lengthLimitSchemaKeys[k]; drop {
					continue
				}
			}
		}

		switch k {
		case "properties", "$defs", "definitions", "patternProperties", "dependentSchemas":
			if subMap, ok := v.(map[string]any); ok {
				cp := make(map[string]any, len(subMap))
				for propName, propVal := range subMap {
					if propSchema, ok := propVal.(map[string]any); ok {
						cp[propName] = sanitizeSchemaObject(propSchema, compat, stripAll)
					} else {
						cp[propName] = cloneSchemaArbitrary(propVal)
					}
				}
				dst[k] = cp
				continue
			}
		case "items", "additionalProperties", "not", "if", "then", "else", "propertyNames":
			if subSchema, ok := v.(map[string]any); ok {
				dst[k] = sanitizeSchemaObject(subSchema, compat, stripAll)
				continue
			}
			if arr, ok := v.([]any); ok {
				cp := make([]any, len(arr))
				for i, item := range arr {
					if itemSchema, ok := item.(map[string]any); ok {
						cp[i] = sanitizeSchemaObject(itemSchema, compat, stripAll)
					} else {
						cp[i] = cloneSchemaArbitrary(item)
					}
				}
				dst[k] = cp
				continue
			}
		case "anyOf", "oneOf", "allOf", "prefixItems":
			if arr, ok := v.([]any); ok {
				cp := make([]any, len(arr))
				for i, item := range arr {
					if itemSchema, ok := item.(map[string]any); ok {
						cp[i] = sanitizeSchemaObject(itemSchema, compat, stripAll)
					} else {
						cp[i] = cloneSchemaArbitrary(item)
					}
				}
				dst[k] = cp
				continue
			}
		}

		dst[k] = cloneSchemaArbitrary(v)
	}

	if compat.EnsureObjectProperties || stripAll {
		if typ, ok := dst["type"].(string); ok && typ == "object" {
			if _, hasProps := dst["properties"]; !hasProps {
				dst["properties"] = map[string]any{}
			}
		}
	}
	return dst
}

func cloneSchemaArbitrary(v any) any {
	switch x := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(x))
		for k, val := range x {
			cp[k] = cloneSchemaArbitrary(val)
		}
		return cp
	case []any:
		cp := make([]any, len(x))
		for i, val := range x {
			cp[i] = cloneSchemaArbitrary(val)
		}
		return cp
	case []string:
		return append([]string(nil), x...)
	default:
		return v
	}
}
