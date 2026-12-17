package workflow

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kasuganosora/thinkbot/config"
	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/subagent"
)

func TestAnalysisFailureMessage_DistinguishesCauses(t *testing.T) {
	limit := 20 * time.Minute
	le := llm.NewLLMError(llm.ErrorReasonInvalidRequest, "synth", "provider request failed with HTTP 400")
	le.SafeDetail = "param=temperature, type=invalid_request_error"
	modelErr := fmt.Errorf("%w: %w", errAnalyzerModel, le)

	cases := []struct {
		name    string
		err     error
		want    []string
		notWant []string
	}{
		{
			name:    "timeout",
			err:     &analysisTimeoutError{limit: limit},
			want:    []string{"需求分析超时", "20m0s"},
			notWant: []string{"模型服务不稳定", "无法解析", "步数预算"},
		},
		{
			name:    "parse",
			err:     fmt.Errorf("%w: missing comma", errAnalyzerParse),
			want:    []string{"模型输出无法解析为 DAG"},
			notWant: []string{"模型服务不稳定", "需求分析超时", "步数预算", "模型调用出错"},
		},
		{
			name:    "budget",
			err:     fmt.Errorf("%w: reached hard cap 8", errAnalyzerToolBudget),
			want:    []string{"探查步数预算已用尽"},
			notWant: []string{"模型服务不稳定", "需求分析超时", "模型调用出错"},
		},
		{
			name:    "timeout during budget",
			err:     &analysisTimeoutError{limit: limit, cause: fmt.Errorf("%w: cap", errAnalyzerToolBudget)},
			want:    []string{"需求分析超时", "20m0s", "探查步数预算已用尽"},
			notWant: []string{"模型服务不稳定"},
		},
		{
			name:    "timeout during parse",
			err:     &analysisTimeoutError{limit: limit, cause: fmt.Errorf("%w: bad", errAnalyzerParse)},
			want:    []string{"需求分析超时", "模型输出无法解析为 DAG"},
			notWant: []string{"模型服务不稳定", "步数预算"},
		},
		{
			name:    "model",
			err:     modelErr,
			want:    []string{"模型调用出错", "provider request failed with HTTP 400", "param=temperature", "type=invalid_request_error"},
			notWant: []string{"模型服务不稳定", "需求分析超时", "无法解析", "步数预算"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := analysisFailureMessage(tc.err, limit)
			for _, want := range tc.want {
				if !strings.Contains(msg, want) {
					t.Errorf("message %q missing %q", msg, want)
				}
			}
			for _, bad := range tc.notWant {
				if strings.Contains(msg, bad) {
					t.Errorf("message %q unexpectedly contains %q", msg, bad)
				}
			}
		})
	}
	if errors.Is(modelErr, errAnalyzerParse) || errors.Is(modelErr, errAnalyzerToolBudget) {
		t.Fatal("model error must not classify as parse or budget")
	}
}

func TestAnalyzerPromptAndDurationMatchWatchdog(t *testing.T) {
	prompt := buildAnalyzerSystemPrompt()
	phrase := nodeHardLimitPhrase()
	if phrase != "120 minutes" {
		t.Fatalf("node hard limit phrase = %q, want 120 minutes", phrase)
	}
	if !strings.Contains(prompt, phrase) || !strings.Contains(prompt, nodeHardLimitCompound()) {
		t.Fatalf("prompt missing derived limit %q / %q", phrase, nodeHardLimitCompound())
	}
	if strings.Contains(prompt, "30 minutes") || strings.Contains(prompt, "30-minute") || strings.Contains(prompt, "about 30") {
		t.Fatal("analyzer prompt still advertises a 30 minute node cap")
	}
	if !strings.Contains(prompt, fmt.Sprintf("%d", analyzerExploreSoftSteps)) || !strings.Contains(prompt, fmt.Sprintf("%d", analyzerExploreHardSteps)) {
		t.Fatal("prompt missing exploration step budget")
	}
	if got := subagent.HardTimeoutFor(nodeStuckTimeout); got != 120*time.Minute {
		t.Fatalf("watchdog hard limit = %s, want 120m", got)
	}
	def := config.DefaultWorkflowConfig()
	if def.AnalyzerMaxDurationMS != 1200000 {
		t.Fatalf("AnalyzerMaxDurationMS = %d, want 1200000", def.AnalyzerMaxDurationMS)
	}
	if config.DefaultMap()[config.KeyWorkflowAnalyzerMaxDuration] != "1200000" {
		t.Fatalf("seeded duration = %s", config.DefaultMap()[config.KeyWorkflowAnalyzerMaxDuration])
	}
}
