package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// workflowConfigDigestPayload 仅包含影响工作流语义的非敏感配置字段，
// 绝不包含任何 API URL、密钥或环境变量。
type workflowConfigDigestPayload struct {
	Model              string `json:"model"`
	DefaultToolProfile string `json:"defaultToolProfile"`
	SerializeWrites    bool   `json:"serializeWrites"`
	GoalMode           bool   `json:"goalMode"`
}

// configFingerprint 计算当前引擎与目标模式配置的 16 位十六进制 SHA-256 指纹。
func (m *Manager) configFingerprint(goalMode bool) string {
	model := strings.TrimSpace(m.ec.AnalyzerModel)
	if m.ec.BindLiveModel != nil {
		if _, liveModel, _ := m.ec.BindLiveModel(context.Background()); strings.TrimSpace(liveModel) != "" {
			model = strings.TrimSpace(liveModel)
		}
	}
	profile := strings.ToLower(strings.TrimSpace(m.ec.DefaultToolProfile))
	if profile == "" {
		profile = string(ProfileFull)
	}
	payload := workflowConfigDigestPayload{
		Model:              model,
		DefaultToolProfile: profile,
		SerializeWrites:    !m.ec.DisableWriteSerialization,
		GoalMode:           goalMode,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// detectConfigDrift 在 Resume / Recover / 配额恢复时比对工作流配置指纹。
// 若配置已漂移则标记 ConfigChangedOnResume=true 并刷新为当前指纹。
func (m *Manager) detectConfigDrift(wf *Workflow) {
	if m == nil || wf == nil {
		return
	}
	cur := m.configFingerprint(wf.GoalMode)
	if wf.ConfigFingerprint != "" && wf.ConfigFingerprint != cur {
		wf.ConfigChangedOnResume = true
		m.logger.Infow("workflow engine configuration changed since previous run",
			"workflow_id", wf.ID, "prev_fingerprint", wf.ConfigFingerprint, "cur_fingerprint", cur)
	}
	wf.ConfigFingerprint = cur
}
