package workflow

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kasuganosora/thinkbot/agent/tools"
	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/subagent"
)

func TestBuildUpstreamContext_DiamondDAG_DirectAndTransitiveDeps(t *testing.T) {
	wf := NewWorkflow("wf-diamond", "req", []*DAGNode{
		{ID: "root", Name: "discover"},
		{ID: "midA", Name: "backend", Dependencies: []string{"root"}},
		{ID: "midB", Name: "frontend", Dependencies: []string{"root"}},
		{ID: "leaf", Name: "integrate", Dependencies: []string{"midA", "midB"}, Task: "Run integration tests"},
	})
	wf.RebuildIndex()

	root, _ := wf.GetNode("root")
	root.Status = NodeCompleted
	root.Result = "architecture notes from root"

	midA, _ := wf.GetNode("midA")
	midA.Status = NodeCompleted
	midA.Result = strings.Repeat("B", 2600) // > ledgerEvidenceRunes (2000)

	midB, _ := wf.GetNode("midB")
	midB.Status = NodeCompleted
	midB.Result = "frontend built cleanly"

	leaf, _ := wf.GetNode("leaf")
	ctx := BuildUpstreamContext(wf, leaf)
	if ctx == "" {
		t.Fatal("expected non-empty ledger context")
	}

	posMidA := strings.Index(ctx, "- midA(backend) [rel=dep,")
	posMidB := strings.Index(ctx, "- midB(frontend) [rel=dep,")
	posRoot := strings.Index(ctx, "- root(discover) [rel=ancestor,")
	if posMidA < 0 || posMidB < 0 || posRoot < 0 {
		t.Fatalf("missing direct/transitive ledger headers:\n%s", ctx)
	}
	if !(posMidA < posRoot && posMidB < posRoot) {
		t.Errorf("direct dependencies must be prioritized before transitive ancestors: midA=%d midB=%d root=%d", posMidA, posMidB, posRoot)
	}
	if !strings.Contains(ctx, "architecture notes from root") {
		t.Error("expected transitive ancestor excerpt")
	}
	if !strings.Contains(ctx, `read_node_output with nodeId="midA"`) {
		t.Errorf("expected read_node_output pagination hint for truncated midA:\n%s", ctx)
	}
	if !strings.HasSuffix(ctx, "\n[Your Task]\nRun integration tests") {
		t.Error("expected verbatim [Your Task] suffix")
	}
}

func TestBuildUpstreamContext_FailedAndDegradedMetadataAndWrites(t *testing.T) {
	wf := NewWorkflow("wf-meta", "req", []*DAGNode{
		{ID: "n1", Name: "migrate"},
		{ID: "n2", Name: "verify"},
		{ID: "n3", Name: "summary", Dependencies: []string{"n1", "n2"}, Task: "Report final state"},
	})
	wf.RebuildIndex()

	n1, _ := wf.GetNode("n1")
	n1.Status = NodeCompleted
	n1.Outcome = OutcomePartial
	n1.OutcomeReason = "only 2 of 4 modules migrated"
	n1.Result = "migrated core and auth"
	n1.WrittenOps = map[string][]string{
		"e.go": {"write"},
		"a.go": {"write"},
		"c.go": {"edit"},
		"b.go": {"write"},
		"d.go": {"write"},
	}

	n2, _ := wf.GetNode("n2")
	n2.Status = NodeFailed
	n2.InterruptedRuns = 1
	n2.Error = "exit status 1: INJECTED_ERROR_PAYLOAD"

	n3, _ := wf.GetNode("n3")
	ctx := BuildUpstreamContext(wf, n3)

	if !strings.Contains(ctx, "outcome=partial") || !strings.Contains(ctx, "reason=only 2 of 4 modules migrated") {
		t.Errorf("missing degraded outcome/reason metadata:\n%s", ctx)
	}
	if !strings.Contains(ctx, "writes=a.go, b.go, c.go (+2 more)") {
		t.Errorf("expected sorted top-3 writes with (+2 more):\n%s", ctx)
	}
	if !strings.Contains(ctx, "status=failed") || !strings.Contains(ctx, "interrupted=1") {
		t.Errorf("expected failed status and interrupted count:\n%s", ctx)
	}

	// Verify failed node error text is fenced inside UPSTREAM_DATA markers, not raw outside.
	delim := upstreamDelimPattern.FindString(ctx)
	if delim == "" {
		t.Fatalf("missing UPSTREAM_DATA delimiter:\n%s", ctx)
	}
	parts := strings.Split(ctx, delim)
	// Odd-indexed segments are inside open/close delimiter pairs; even-indexed segments are outside.
	for i := 0; i < len(parts); i += 2 {
		if strings.Contains(parts[i], "INJECTED_ERROR_PAYLOAD") {
			t.Fatalf("error payload escaped outside UPSTREAM_DATA fence in segment %d", i)
		}
	}
	if !strings.Contains(ctx, "INJECTED_ERROR_PAYLOAD") {
		t.Error("expected failed error excerpt inside fence")
	}
}

func TestBuildUpstreamContext_NonDepCompletedSiblingGetsBriefSummary(t *testing.T) {
	wf := NewWorkflow("wf-sib", "req", []*DAGNode{
		{ID: "dep1", Name: "upstream"},
		{ID: "sibDone", Name: "sibling_done"},
		{ID: "sibRun", Name: "sibling_running"},
		{ID: "sibPend", Name: "sibling_pending"},
		{ID: "target", Name: "consumer", Dependencies: []string{"dep1"}, Task: "Do target"},
	})
	wf.RebuildIndex()

	dep1, _ := wf.GetNode("dep1")
	dep1.Status = NodeCompleted
	dep1.Result = "direct dep payload"

	sibDone, _ := wf.GetNode("sibDone")
	sibDone.Status = NodeCompleted
	sibDone.Result = "SIBLING_HEAD_" + strings.Repeat("Z", 600) + "_SIBLING_TAIL"
	sibDone.WrittenOps = map[string][]string{"sib.txt": {"write"}}

	sibRun, _ := wf.GetNode("sibRun")
	sibRun.Status = NodeRunning
	sibRun.Result = "should not appear"

	target, _ := wf.GetNode("target")
	ctx := BuildUpstreamContext(wf, target)

	if !strings.Contains(ctx, "- sibDone(sibling_done) [rel=other, status=completed, outcome=ok, writes=sib.txt]") {
		t.Errorf("expected compact sibling header with writes:\n%s", ctx)
	}
	if !strings.Contains(ctx, "SIBLING_HEAD_") {
		t.Error("expected brief excerpt prefix of completed sibling")
	}
	if strings.Contains(ctx, "_SIBLING_TAIL") {
		t.Error("non-dep sibling excerpt must be capped to brief budget (~240 runes)")
	}
	if strings.Contains(ctx, "sibling_running") || strings.Contains(ctx, "sibling_pending") {
		t.Errorf("non-terminal siblings must not appear in ledger:\n%s", ctx)
	}
}

func TestBuildUpstreamContext_LedgerBudgetOverflowCap(t *testing.T) {
	nodes := make([]*DAGNode, 0, 12)
	var deps []string
	for i := 1; i <= 4; i++ {
		id := fmt.Sprintf("anc%d", i)
		nodes = append(nodes, &DAGNode{ID: id, Name: fmt.Sprintf("祖先%d", i)})
	}
	for i := 1; i <= 4; i++ {
		id := fmt.Sprintf("dep%d", i)
		deps = append(deps, id)
		nodes = append(nodes, &DAGNode{ID: id, Name: fmt.Sprintf("依赖%d", i), Dependencies: []string{fmt.Sprintf("anc%d", i)}})
	}
	for i := 1; i <= 3; i++ {
		id := fmt.Sprintf("sib%d", i)
		nodes = append(nodes, &DAGNode{ID: id, Name: fmt.Sprintf("兄弟%d", i)})
	}
	longTask := "完整任务正文：" + strings.Repeat("不能被截断", 80)
	nodes = append(nodes, &DAGNode{ID: "sink", Name: "汇总", Dependencies: deps, Task: longTask})

	wf := NewWorkflow("wf-overflow", "req", nodes)
	wf.RebuildIndex()

	for _, n := range wf.Nodes {
		if n.ID == "sink" {
			continue
		}
		n.Status = NodeCompleted
		n.Result = n.ID + ":" + strings.Repeat("中文账本测试", 500) // ~3000 runes
	}

	sink, _ := wf.GetNode("sink")
	ctx := BuildUpstreamContext(wf, sink)
	if !utf8.ValidString(ctx) {
		t.Fatal("ledger output contains invalid UTF-8")
	}

	const sep = "\n[Your Task]\n"
	idx := strings.LastIndex(ctx, sep)
	if idx < 0 {
		t.Fatalf("missing %q", sep)
	}
	upstream := ctx[:idx]
	task := ctx[idx+len(sep):]

	if got := utf8.RuneCountInString(upstream); got > maxUpstreamContextChars {
		t.Errorf("ledger exceeded max budget: got %d runes, max %d", got, maxUpstreamContextChars)
	}
	if task != longTask {
		t.Errorf("[Your Task] must remain intact")
	}
}

func TestBuildUpstreamContext_TruncationOffsetMatchesReadNodeOutput(t *testing.T) {
	wf := NewWorkflow("wf-offset", "req", []*DAGNode{
		{ID: "up", Name: "upstream"},
		{ID: "down", Name: "consumer", Dependencies: []string{"up"}, Task: "Continue from upstream"},
	})
	wf.RebuildIndex()

	up, _ := wf.GetNode("up")
	up.Status = NodeFailed
	up.Error = "boom-failure"
	up.Result = strings.Repeat("R", 2500)

	down, _ := wf.GetNode("down")
	ctx := BuildUpstreamContext(wf, down)
	if ctx == "" {
		t.Fatal("expected non-empty ledger context")
	}

	hintIdx := strings.Index(ctx, "call read_node_output with nodeId=\"up\" offset=")
	if hintIdx < 0 {
		t.Fatalf("expected truncation hint for failed upstream node:\n%s", ctx)
	}
	offsetStr := ctx[hintIdx+len("call read_node_output with nodeId=\"up\" offset="):]
	end := strings.IndexAny(offsetStr, ")\n")
	if end < 0 {
		t.Fatalf("could not parse offset from hint: %q", offsetStr)
	}
	var offset int
	if _, err := fmt.Sscanf(offsetStr[:end], "%d", &offset); err != nil {
		t.Fatalf("parse offset: %v from %q", err, offsetStr[:end])
	}

	page, err := ReadNodeOutput(wf, "up", offset, 20)
	if err != nil {
		t.Fatalf("ReadNodeOutput(offset=%d): %v", offset, err)
	}
	if page.Content == "" || page.Content[0] != 'R' {
		t.Fatalf("offset %d should land on unread Result runes, got content %q", offset, page.Content)
	}

	// The excerpt prefixes "error: ...\n" before Result. read_node_output pages
	// Result directly, so the hinted offset must equal the number of Result
	// runes already shown, not the combined excerpt length.
	prefix := "error: boom-failure\n"
	fenceStart := strings.Index(ctx, prefix)
	if fenceStart < 0 {
		t.Fatalf("expected error-prefixed excerpt in ledger:\n%s", ctx)
	}
	rest := ctx[fenceStart+len(prefix):]
	shown := rest
	if i := strings.Index(shown, "..."); i >= 0 {
		shown = shown[:i]
	}
	resultShown := utf8.RuneCountInString(shown)
	if resultShown == 0 {
		t.Fatalf("could not measure shown Result runes from excerpt")
	}
	if offset != resultShown {
		t.Fatalf("read_node_output offset=%d, want shown Result runes %d (excerpt includes %q prefix)", offset, resultShown, prefix)
	}
	if offset >= 1997 {
		t.Fatalf("offset=%d still counts the error prefix; read_node_output would skip unread Result runes", offset)
	}
}

func TestReadNodeOutput_PaginationUTF8AndErrors(t *testing.T) {
	wf := NewWorkflow("wf-page", "req", []*DAGNode{
		{ID: "n1", Name: "chinese"},
		{ID: "n2", Name: "empty"},
	})
	wf.RebuildIndex()

	// 5000 multi-byte Chinese runes with invisible char to verify sanitization.
	fullClean := strings.Repeat("甲乙丙丁戊", 1000)
	n1, _ := wf.GetNode("n1")
	n1.Status = NodeCompleted
	n1.Outcome = OutcomePartial
	n1.OutcomeReason = "capped"
	n1.WrittenOps = map[string][]string{"out.md": {"write"}}
	n1.Result = "\u200B" + fullClean

	n2, _ := wf.GetNode("n2")
	n2.Status = NodeFailed
	n2.Error = "no output"

	// Paginate n1 with limit=2000 across 3 pages.
	var rebuilt strings.Builder
	offset := 0
	pages := 0
	for {
		page, err := ReadNodeOutput(wf, "n1", offset, 2000)
		if err != nil {
			t.Fatalf("page %d (offset=%d) error: %v", pages, offset, err)
		}
		if page.TotalRunes != 5000 || page.NodeID != "n1" || page.Outcome != "partial" {
			t.Fatalf("unexpected page metadata: %+v", page)
		}
		if len(page.Writes) != 1 || page.Writes[0] != "out.md" {
			t.Fatalf("unexpected writes: %v", page.Writes)
		}
		if !strings.Contains(page.UntrustedNotice, "UNTRUSTED DATA") {
			t.Error("expected untrusted notice on page")
		}
		rebuilt.WriteString(page.Content)
		pages++
		if !page.HasMore {
			if page.NextOffset != 0 {
				t.Errorf("last page should have NextOffset=0, got %d", page.NextOffset)
			}
			break
		}
		offset = page.NextOffset
	}
	if pages != 3 {
		t.Fatalf("expected 3 pages, got %d", pages)
	}
	if rebuilt.String() != fullClean {
		t.Fatal("rebuilt paginated output does not match full sanitized output")
	}

	// Limit clamping to maxReadNodeOutputLimit (6000).
	clamped, err := ReadNodeOutput(wf, "n1", 0, 99999)
	if err != nil {
		t.Fatalf("clamped read failed: %v", err)
	}
	if clamped.Limit != maxReadNodeOutputLimit || clamped.ReturnedRunes != 5000 || clamped.HasMore {
		t.Fatalf("unexpected clamped page: %+v", clamped)
	}

	// Empty node: offset=0 succeeds, offset=1 fails.
	emptyPage, err := ReadNodeOutput(wf, "n2", 0, 100)
	if err != nil {
		t.Fatalf("empty node offset=0 failed: %v", err)
	}
	if emptyPage.TotalRunes != 0 || emptyPage.HasMore || emptyPage.Error != "no output" {
		t.Fatalf("unexpected empty page: %+v", emptyPage)
	}
	if _, err := ReadNodeOutput(wf, "n2", 1, 100); err == nil {
		t.Fatal("expected error for offset=1 on empty node")
	}

	// Error cases: unknown nodeId, negative offset, offset == total, offset > total.
	if _, err := ReadNodeOutput(wf, "missing", 0, 100); err == nil || !strings.Contains(err.Error(), "unknown nodeId") {
		t.Fatalf("expected unknown nodeId error, got: %v", err)
	}
	if _, err := ReadNodeOutput(wf, "n1", -1, 100); err == nil {
		t.Fatal("expected error for negative offset")
	}
	if _, err := ReadNodeOutput(wf, "n1", 5000, 100); err == nil {
		t.Fatal("expected out-of-range error for offset == totalRunes")
	}
	if _, err := ReadNodeOutput(wf, "n1", 5001, 100); err == nil {
		t.Fatal("expected out-of-range error for offset > totalRunes")
	}

	// Exercise the llm.Tool wrapper directly.
	tool := newReadNodeOutputTool(func(nodeID string, off, lim int) (*NodeOutputPage, error) {
		return ReadNodeOutput(wf, nodeID, off, lim)
	})
	rawRes, err := tool.Execute(&llm.ToolExecContext{Context: context.Background()}, map[string]any{
		"nodeId": "n1",
		"offset": float64(10),
		"limit":  float64(5),
	})
	if err != nil {
		t.Fatalf("tool execute failed: %v", err)
	}
	gotPage, ok := rawRes.(*NodeOutputPage)
	if !ok || gotPage.ReturnedRunes != 5 || gotPage.Offset != 10 || gotPage.NextOffset != 15 {
		t.Fatalf("unexpected tool page result: %#v", rawRes)
	}
	if _, err := tool.Execute(&llm.ToolExecContext{Context: context.Background()}, map[string]any{
		"nodeId": "n1",
		"offset": float64(1.5),
	}); err == nil {
		t.Fatal("expected error for non-integer offset")
	}
}

func TestExecutor_ReadNodeOutputInjectedOnlyWithToolResolver(t *testing.T) {
	wf := NewWorkflow("wf-tool", "req", []*DAGNode{{ID: "n1", Name: "one"}})
	wf.RebuildIndex()
	reader := func(nodeID string, offset, limit int) (*NodeOutputPage, error) {
		return ReadNodeOutput(wf, nodeID, offset, limit)
	}
	ctxWithReader := withNodeOutputReader(context.Background(), reader)
	node := &DAGNode{ID: "n1", Name: "one"}

	// Case 1: pure-LLM SubAgentManager (no ToolResolver) -> must NOT inject read_node_output.
	plainMgr := subagent.NewSubAgentManager(nil, "test-model")
	if plainMgr.HasToolResolver() {
		t.Fatal("expected HasToolResolver=false without SetToolResolver")
	}
	plainExec := NewExecutor(plainMgr, nil, nil)
	plainOpts := plainExec.nodeDelegateOpts(ctxWithReader, node, nodeExecBudgetNudge)
	plainSA := subagent.New(nil, "test-model", plainOpts...)
	defer plainSA.Close()

	// Case 2: tool-enabled SubAgentManager -> MUST inject read_node_output when reader present.
	toolMgr := tools.NewToolManager(nil, nil, nil)
	enabledMgr := subagent.NewSubAgentManager(nil, "test-model")
	enabledMgr.SetToolResolver(toolMgr, tools.ToolSessionContext{BotID: "bot-1"})
	if !enabledMgr.HasToolResolver() {
		t.Fatal("expected HasToolResolver=true after SetToolResolver")
	}
	enabledExec := NewExecutor(enabledMgr, nil, nil)
	enabledOpts := enabledExec.nodeDelegateOpts(ctxWithReader, node, nodeExecBudgetNudge)
	if len(enabledOpts) != len(plainOpts)+1 {
		t.Fatalf("expected 1 extra option (WithTools(read_node_output)) when ToolResolver configured; plain=%d enabled=%d",
			len(plainOpts), len(enabledOpts))
	}

	// Without reader in ctx, even tool-enabled manager does not add the extra option.
	noReaderOpts := enabledExec.nodeDelegateOpts(context.Background(), node, nodeExecBudgetNudge)
	if len(noReaderOpts) != len(plainOpts) {
		t.Fatalf("expected no read_node_output option without reader in ctx; got %d vs %d", len(noReaderOpts), len(plainOpts))
	}
}
