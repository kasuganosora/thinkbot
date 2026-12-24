package llm

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
)

// ============================================================================
// HITL Pre-Approval Parameter Binding & Single-Use Atomic Consumption
//
// Pre-approvals injected on HITL resume are bound to both tool name and the
// canonical SHA-256 hash of the approved JSON input, and may be consumed at
// most once via atomic CompareAndSwap. Any parameter mismatch, empty hash,
// malformed JSON, or replay attempt fails closed and falls back to the regular
// ApprovalHandler.
// ============================================================================

// CanonicalInputHash computes the deterministic SHA-256 hex digest of a tool
// call input after recursive JSON canonicalization (sorted object keys, no
// whitespace). nil and empty maps normalize to "{}".
func CanonicalInputHash(input any) (string, error) {
	if input == nil {
		return CanonicalInputJSONHash("{}")
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return "", fmt.Errorf("llm: canonical input marshal failed: %w", err)
	}
	return CanonicalInputJSONHash(string(raw))
}

// CanonicalInputJSONHash parses rawJSON strictly, recursively canonicalizes it
// (sorted object keys, no whitespace; empty/whitespace/"null" normalize to "{}"),
// and returns its lowercase SHA-256 hex digest. Invalid JSON or trailing tokens
// return an error (fail-closed).
func CanonicalInputJSONHash(rawJSON string) (string, error) {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" {
		trimmed = "{}"
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return "", fmt.Errorf("llm: canonical input JSON invalid: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return "", fmt.Errorf("llm: canonical input JSON has trailing data")
		}
		return "", fmt.Errorf("llm: canonical input JSON trailing syntax error: %w", err)
	}
	if val == nil {
		val = map[string]any{}
	}
	var buf bytes.Buffer
	if err := writeCanonicalJSON(&buf, val); err != nil {
		return "", err
	}
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:]), nil
}

func writeCanonicalJSON(buf *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if x {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case string:
		b, err := json.Marshal(x)
		if err != nil {
			return err
		}
		buf.Write(b)
	case json.Number:
		canon, err := canonicalJSONNumber(x.String())
		if err != nil {
			return err
		}
		buf.WriteString(canon)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return fmt.Errorf("llm: non-finite float in canonical JSON")
		}
		b, err := json.Marshal(x)
		if err != nil {
			return err
		}
		buf.Write(b)
	case []any:
		buf.WriteByte('[')
		for i, elem := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalJSON(buf, elem); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, err := json.Marshal(k)
			if err != nil {
				return err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			if err := writeCanonicalJSON(buf, x[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return err
		}
		var normalized any
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		if err := dec.Decode(&normalized); err != nil {
			return err
		}
		return writeCanonicalJSON(buf, normalized)
	}
	return nil
}

func canonicalJSONNumber(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("llm: empty JSON number")
	}
	if !strings.ContainsAny(s, ".eE") {
		if iv, err := strconv.ParseInt(s, 10, 64); err == nil {
			return strconv.FormatInt(iv, 10), nil
		}
		if uv, err := strconv.ParseUint(s, 10, 64); err == nil {
			return strconv.FormatUint(uv, 10), nil
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return "", fmt.Errorf("llm: invalid JSON number %q", raw)
	}
	if f == 0 {
		return "0", nil
	}
	// Normalize integer-valued floats like 1.0 or 1e2 to exact integer representation
	// within IEEE-754 exact integer range so Go float64 and raw JSON numbers hash identically.
	if f == math.Trunc(f) && math.Abs(f) <= 9007199254740991 {
		return strconv.FormatInt(int64(f), 10), nil
	}
	b, err := json.Marshal(f)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// PreApprovalEntry binds a single human approval decision to a specific tool
// name and canonical input hash, and can be consumed at most once atomically.
type PreApprovalEntry struct {
	ToolApprovalResult
	// InputHash is the canonical SHA-256 hex digest of the approved input.
	// Empty InputHash is rejected (fail-closed) by Consume.
	InputHash string
	consumed  atomic.Bool
}

// NewPreApprovalEntry constructs a single-use, parameter-bound pre-approval entry.
func NewPreApprovalEntry(toolName, inputHash string, res ToolApprovalResult) *PreApprovalEntry {
	if res.ToolName == "" {
		res.ToolName = toolName
	}
	return &PreApprovalEntry{
		ToolApprovalResult: res,
		InputHash:          strings.TrimSpace(inputHash),
	}
}

// PreApprovalMap 预批准表：键为工具名，值为绑定参数哈希且单次原子消费的预批准条目。
type PreApprovalMap map[string]*PreApprovalEntry

// Consume atomically consumes the pre-approval for toolName iff the tool name
// matches, InputHash is non-empty and equals CanonicalInputHash(input), and the
// entry has not been consumed yet. Any mismatch or error fails closed and
// returns (zero, false) so the caller falls back to ApprovalHandler.
func (m PreApprovalMap) Consume(toolName string, input any) (ToolApprovalResult, bool) {
	if len(m) == 0 || toolName == "" {
		return ToolApprovalResult{}, false
	}
	entry, ok := m[toolName]
	if !ok || entry == nil {
		return ToolApprovalResult{}, false
	}
	if entry.ToolName != "" && entry.ToolName != toolName {
		return ToolApprovalResult{}, false
	}
	if entry.InputHash == "" {
		return ToolApprovalResult{}, false
	}
	gotHash, err := CanonicalInputHash(input)
	if err != nil || gotHash != entry.InputHash {
		return ToolApprovalResult{}, false
	}
	if !entry.consumed.CompareAndSwap(false, true) {
		return ToolApprovalResult{}, false
	}
	return entry.ToolApprovalResult, true
}
