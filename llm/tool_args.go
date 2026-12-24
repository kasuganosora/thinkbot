package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	// maxToolArgJSONDepth bounds recursive JSON token inspection so deeply
	// nested adversarial payloads cannot overflow the stack.
	maxToolArgJSONDepth = 64

	// maxToolArgRawSnippetRunes caps the redacted raw argument prefix echoed
	// back to the model when JSON parsing fails.
	maxToolArgRawSnippetRunes = 200
)

// errDuplicateJSONKey marks a JSON object containing duplicate keys.
// Conservative repair must never mask or repair duplicate keys.
var errDuplicateJSONKey = errors.New("duplicate JSON object key")

// ParseToolCallArgs parses raw tool-call JSON arguments using ParseToolArguments
// and returns (parsedInput, rawArguments, parseErrorString).
//
// Adapters should call this helper at every tool-call parse boundary instead of
// ignoring json.Unmarshal errors.
func ParseToolCallArgs(raw string) (any, string, string) {
	input, err := ParseToolArguments(raw)
	if err != nil {
		return nil, raw, err.Error()
	}
	return input, raw, ""
}

// ParseToolArguments strictly decodes a model-emitted tool argument string.
//
// Rules:
//   - Empty or whitespace-only input returns an empty object map[string]any{}
//     so no-argument tools keep working cleanly.
//   - Valid JSON (including non-object JSON values) is returned as decoded,
//     except that duplicate object keys at any nesting depth are rejected.
//   - Only three conservative, semantics-preserving repairs are attempted:
//     1. Top-level JSON string wrapping a valid JSON object (double-encoded).
//     Double-encoded non-object JSON (array/number/bool/string/null) is rejected.
//     2. Trailing commas outside string literals immediately before '}' or ']'.
//     3. Missing closing '}' / ']' delimiters at the end when all string
//     literals are already closed and the last token is a complete value.
//   - Duplicate keys and truncated string literals are NEVER repaired.
func ParseToolArguments(raw string) (any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}, nil
	}

	val, err := decodeStrictJSON(trimmed)
	if err == nil {
		if val == nil {
			return map[string]any{}, nil
		}
		// Safe repair #3: double-encoded JSON object passed as a JSON string.
		if s, ok := val.(string); ok {
			inner := strings.TrimSpace(s)
			if inner == "" {
				return map[string]any{}, nil
			}
			if strings.HasPrefix(inner, "{") {
				obj, ierr := decodeStrictJSON(inner)
				if ierr == nil {
					if m, ok := obj.(map[string]any); ok {
						return m, nil
					}
				}
				if ierr != nil {
					return nil, ierr
				}
				return nil, fmt.Errorf("double-encoded tool arguments must be a JSON object")
			}
			if innerJSON, ierr := decodeStrictJSON(inner); ierr == nil {
				return nil, fmt.Errorf("double-encoded tool arguments must be a JSON object, got %T", innerJSON)
			}
		}
		return val, nil
	}

	// Never repair duplicate keys.
	if errors.Is(err, errDuplicateJSONKey) {
		return nil, err
	}

	// Safe repair #1: strip trailing commas outside strings (only before '}' or ']').
	candidate := stripJSONTrailingCommas(trimmed)
	if candidate != trimmed {
		val, rerr := decodeStrictJSON(candidate)
		if rerr == nil {
			return val, nil
		}
		if errors.Is(rerr, errDuplicateJSONKey) {
			return nil, rerr
		}
	}

	// Safe repair #2: append missing closing '}' / ']' when strings are closed
	// and the input ended on a complete value token.
	if closed, ok := closeMissingJSONDelimiters(candidate); ok {
		val, cerr := decodeStrictJSON(closed)
		if cerr == nil {
			return val, nil
		}
		if errors.Is(cerr, errDuplicateJSONKey) {
			return nil, cerr
		}
	}

	return nil, err
}

// decodeStrictJSON parses a single JSON value while rejecting duplicate object
// keys at any depth and rejecting trailing tokens after the root value.
func decodeStrictJSON(s string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	val, err := decodeStrictValue(dec, 0)
	if err != nil {
		return nil, err
	}
	if tok, err := dec.Token(); err != io.EOF {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("unexpected trailing JSON token %v", tok)
	}
	return val, nil
}

func decodeStrictValue(dec *json.Decoder, depth int) (any, error) {
	if depth > maxToolArgJSONDepth {
		return nil, fmt.Errorf("JSON nesting depth exceeds %d", maxToolArgJSONDepth)
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	switch delim {
	case '{':
		obj := make(map[string]any)
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyTok.(string)
			if !ok {
				return nil, fmt.Errorf("expected object key string, got %T", keyTok)
			}
			if _, exists := obj[key]; exists {
				return nil, fmt.Errorf("%w: %q", errDuplicateJSONKey, key)
			}
			val, err := decodeStrictValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			obj[key] = val
		}
		endTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if endTok != json.Delim('}') {
			return nil, fmt.Errorf("expected '}', got %v", endTok)
		}
		return obj, nil

	case '[':
		arr := make([]any, 0)
		for dec.More() {
			item, err := decodeStrictValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, item)
		}
		endTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if endTok != json.Delim(']') {
			return nil, fmt.Errorf("expected ']', got %v", endTok)
		}
		return arr, nil

	default:
		return nil, fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
}

// stripJSONTrailingCommas removes commas outside string literals that are
// immediately followed (ignoring JSON whitespace) by '}' or ']'.
// Commas at bare EOF are intentionally left intact so truncated lists/objects
// are not silently accepted.
func stripJSONTrailingCommas(s string) string {
	var out bytes.Buffer
	out.Grow(len(s))
	inStr := false
	esc := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			out.WriteByte(c)
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			out.WriteByte(c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\r' || s[j] == '\n') {
				j++
			}
			if j < len(s) && (s[j] == '}' || s[j] == ']') {
				continue
			}
		}
		out.WriteByte(c)
	}
	return out.String()
}

// closeMissingJSONDelimiters appends missing closing '}' / ']' characters at
// EOF when all string literals are closed and the payload ends on a complete
// value token (not mid-string, mid-key, after ':' or ',').
func closeMissingJSONDelimiters(s string) (string, bool) {
	if s == "" || (s[0] != '{' && s[0] != '[') {
		return "", false
	}
	var stack []byte
	inStr := false
	esc := false
	var lastSig byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
				lastSig = '"'
			}
			continue
		}
		switch c {
		case ' ', '\t', '\r', '\n':
			continue
		case '"':
			inStr = true
		case '{':
			stack = append(stack, '}')
			lastSig = '{'
		case '[':
			stack = append(stack, ']')
			lastSig = '['
		case '}', ']':
			if len(stack) == 0 || stack[len(stack)-1] != c {
				return "", false
			}
			stack = stack[:len(stack)-1]
			lastSig = c
		default:
			lastSig = c
		}
	}
	if inStr || len(stack) == 0 {
		return "", false
	}
	// Do not close if the payload stopped right after a key/value separator or comma.
	if lastSig == ':' || lastSig == ',' {
		return "", false
	}
	// Only close when ending on a plausible complete JSON value/container token.
	switch {
	case lastSig == '"' || lastSig == '}' || lastSig == ']' || lastSig == '{' || lastSig == '[':
	case lastSig >= '0' && lastSig <= '9':
	case lastSig == 'e' || lastSig == 'l': // true, false, null
	default:
		return "", false
	}
	var sb strings.Builder
	sb.Grow(len(s) + len(stack))
	sb.WriteString(s)
	for i := len(stack) - 1; i >= 0; i-- {
		sb.WriteByte(stack[i])
	}
	return sb.String(), true
}

// truncateRunes safely truncates s to at most maxRunes UTF-8 code points.
func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "..."
}
