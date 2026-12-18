package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/subagent"
)

const diagJSON = `{"category":"granularity","confidence":0.85,"reason":"模块过大","suggested_action":"refine","refine_hint":"按子目录拆"}`

const otherDiagJSON = `{"category":"other","confidence":0.2,"reason":"不确定","suggested_action":"escalate"}`

// staticTextProvider returns one fixed completion and records the user task.
type staticTextProvider struct {
	text string
	task string
}

func (p *staticTextProvider) Name() string { return "static-text" }
func (p *staticTextProvider) DoGenerate(context.Context, llm.GenerateParams) (*llm.GenerateResult, error) {
	return &llm.GenerateResult{Text: p.text, FinishReason: llm.FinishReasonStop}, nil
}
func (p *staticTextProvider) DoStream(_ context.Context, params llm.GenerateParams) (*llm.StreamResult, error) {
	for _, m := range params.Messages {
		if m.Role == llm.MessageRoleUser {
			p.task = llm.TextFromParts(m.Content)
		}
	}
	ch := make(chan llm.StreamPart, 1)
	go func() {
		defer close(ch)
		ch <- &llm.TextDeltaPart{Text: p.text}
		ch <- &llm.FinishStepPart{FinishReason: llm.FinishReasonStop}
	}()
	return &llm.StreamResult{Stream: ch}, nil
}

func TestResultParsing_TaggedBareFencedAndAmbiguous(t *testing.T) {
	fencedDAG := "```json\n" + testDAGJSON + "\n```"
	preambleDAG := "Here is the decomposition:\n" + testDAGJSON
	ambiguousDAG := testDAGJSON + "\n" + `{"nodes":[{"id":"n2","name":"b","task":"u","dependencies":[]}]}`
	garbage := "this is not a plan and has no json"

	t.Run("analyzer tagged", func(t *testing.T) {
		spec, err := parseDAGSpec("reasoning\n<result>" + testDAGJSON + "</result>")
		if err != nil || len(spec.Nodes) != 1 || spec.Nodes[0].ID != "n1" {
			t.Fatalf("tagged: spec=%v err=%v", spec, err)
		}
	})
	t.Run("analyzer bare", func(t *testing.T) {
		spec, err := parseDAGSpec(testDAGJSON)
		if err != nil || spec.Nodes[0].ID != "n1" {
			t.Fatalf("bare: %+v err=%v", spec, err)
		}
	})
	t.Run("analyzer preamble", func(t *testing.T) {
		spec, err := parseDAGSpec(preambleDAG)
		if err != nil || spec.Nodes[0].ID != "n1" {
			t.Fatalf("preamble: %+v err=%v", spec, err)
		}
	})
	t.Run("analyzer fenced", func(t *testing.T) {
		spec, err := parseDAGSpec(fencedDAG)
		if err != nil || spec.Nodes[0].ID != "n1" {
			t.Fatalf("fenced: %+v err=%v", spec, err)
		}
	})
	t.Run("analyzer ambiguous", func(t *testing.T) {
		_, err := parseDAGSpec(ambiguousDAG)
		if err == nil {
			t.Fatal("two JSON objects must be rejected")
		}
	})
	t.Run("analyzer garbage", func(t *testing.T) {
		_, err := parseDAGSpec(garbage)
		if !errors.Is(err, errNoResultTag) {
			t.Fatalf("garbage err=%v", err)
		}
	})

	// Heal uses parseDiagnosis. Refine uses parseDAGSpec (asserted via RefineNode below).
	t.Run("heal tagged", func(t *testing.T) {
		d, ok := parseDiagnosis("前言 <result>" + diagJSON + "</result> 后缀")
		if !ok || d.Category != "granularity" || d.RefineHint == "" {
			t.Fatalf("tagged diagnosis: ok=%v %+v", ok, d)
		}
	})
	t.Run("heal bare", func(t *testing.T) {
		d, ok := parseDiagnosis(diagJSON)
		if !ok || d.Category != "granularity" {
			t.Fatalf("bare diagnosis: ok=%v %+v", ok, d)
		}
	})
	t.Run("heal fenced", func(t *testing.T) {
		d, ok := parseDiagnosis("```json\n" + diagJSON + "\n```")
		if !ok || d.Category != "granularity" {
			t.Fatalf("fenced diagnosis: ok=%v %+v", ok, d)
		}
	})
	t.Run("heal preamble", func(t *testing.T) {
		d, ok := parseDiagnosis("conclusion:\n" + diagJSON)
		if !ok || d.SuggestedAction != "refine" {
			t.Fatalf("preamble diagnosis: ok=%v %+v", ok, d)
		}
	})
	t.Run("heal ambiguous", func(t *testing.T) {
		if _, ok := parseDiagnosis(diagJSON + "\n" + otherDiagJSON); ok {
			t.Fatal("two diagnosis objects must be rejected")
		}
	})
	t.Run("heal garbage", func(t *testing.T) {
		if _, ok := parseDiagnosis("完全没有 json 块"); ok {
			t.Fatal("garbage diagnosis must fail")
		}
	})
}

func TestDiagnoseAndRefine_BareJSONPaths(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ec := EngineConfig{AnalyzerMaxTokens: 1024, AnalyzerStuckTimeout: 5 * time.Second}
	node := &DAGNode{ID: "n1", Name: "review", Task: "review the module", Error: "hard kill"}
	wf := &Workflow{Requirement: "review the repo"}

	diagProv := &staticTextProvider{text: diagJSON}
	diag := NewAnalyzer(subagent.NewSubAgentManager(diagProv, "test-model"), nil, ec, nil)
	got, err := diag.DiagnoseNode(ctx, node, wf, nil)
	if err != nil || got.Category != "granularity" {
		t.Fatalf("diagnose bare JSON: %+v err=%v", got, err)
	}

	ambProv := &staticTextProvider{text: diagJSON + "\n" + otherDiagJSON}
	amb := NewAnalyzer(subagent.NewSubAgentManager(ambProv, "test-model"), nil, ec, nil)
	if _, err := amb.DiagnoseNode(ctx, node, wf, nil); err == nil {
		t.Fatal("diagnose must reject ambiguous JSON")
	}

	refineProv := &staticTextProvider{text: "```json\n" + testDAGJSON + "\n```"}
	refiner := NewAnalyzer(subagent.NewSubAgentManager(refineProv, "test-model"), nil, ec, nil)
	nodes, err := refiner.RefineNode(ctx, wf, node, "split by directory")
	if err != nil || len(nodes) != 1 || nodes[0].ID != "n1" {
		t.Fatalf("refine fenced JSON: nodes=%v err=%v", nodes, err)
	}
	if !strings.Contains(refineProv.task, nodeHardLimitPhrase()) {
		t.Fatalf("refine task missing derived hard limit %q:\n%s", nodeHardLimitPhrase(), refineProv.task)
	}
	if strings.Contains(refineProv.task, "120-minute") && nodeHardLimitCompound() != "120-minute" {
		t.Fatal("refine task hardcodes a duration that is not the derived cap")
	}
}
