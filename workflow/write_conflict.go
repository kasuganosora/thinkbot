package workflow

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/kasuganosora/thinkbot/llm"
)

// writeFlushDebounce 是工作区写操作防抖落盘间隔，用于在节点运行期间及时持久化
// 4 个文件工具的写入记录、缩窄崩溃丢记录的窗口（sandbox_exec/run_code 仍不记写入）。
// 定义为 var 便于单测缩短等待时间。
var writeFlushDebounce = time.Second

type writeFlushHookCtxKey struct{}

// writeFlushHook 接收增量写操作（仅本次自上次落盘以来的新增记录）并由 Scheduler 持锁合并落盘。
type writeFlushHook func(delta map[string][]string)

func withWriteFlushHook(ctx context.Context, fn writeFlushHook) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, writeFlushHookCtxKey{}, fn)
}

func writeFlushHookFromContext(ctx context.Context) writeFlushHook {
	fn, _ := ctx.Value(writeFlushHookCtxKey{}).(writeFlushHook)
	return fn
}

// ============================================================================
// 并发写冲突检测
//
// 背景：工作流默认并行 3 个节点（MaxParallel），它们共享**同一个 bot 工作区**
// （sandbox/tools.go:86-89），且工作区层面**没有任何文件锁**。
// 两个节点覆盖同一文件时不会报错、不会留痕，表现为「结果莫名不对」。
//
// 设计取舍：**只检测、不阻断**。
//
// 串行化写操作会废掉并行这个核心价值，而我们对冲突的真实频率毫无数据。
// 先把冲突变成可见事件，积累数据后再决定要不要限制。
// 两种极端情况下的正确对策完全不同（没冲突→什么都不用做；
// 很频繁→需要按路径范围调度），没数据就动手是赌博。
// ============================================================================

// writeRecorder 记录单次节点执行期间的写操作。
//
// 实现 llm.PathRecorder，通过 ctx 注入给 sandbox 的写类工具。
// 必须线程安全：节点内部的多步编排可能并发调工具。
type writeRecorder struct {
	mu       sync.Mutex
	byPath   map[string][]string // path → 操作列表
	order    []string            // 保持首次出现顺序，便于输出稳定
	synced   map[string]int      // path → 已通过 drainUnsynced 同步走的条数，避免重复计数
	onFlush  writeFlushHook
	debounce time.Duration
	timer    *time.Timer
	closed   bool

	// flushMu 串行化后台防抖 flush 与结束时的 closeAndDrain，确保 closeAndDrain 返回后
	// 不会再有延迟回调触发 onFlush。
	flushMu sync.Mutex
}

var _ llm.PathRecorder = (*writeRecorder)(nil)

func newWriteRecorder() *writeRecorder {
	return &writeRecorder{
		byPath: make(map[string][]string),
		synced: make(map[string]int),
	}
}

func newWriteRecorderWithFlush(onFlush writeFlushHook, debounce time.Duration) *writeRecorder {
	if debounce <= 0 {
		debounce = writeFlushDebounce
	}
	return &writeRecorder{
		byPath:   make(map[string][]string),
		synced:   make(map[string]int),
		onFlush:  onFlush,
		debounce: debounce,
	}
}

// RecordWrite 实现 llm.PathRecorder。
func (r *writeRecorder) RecordWrite(path string, op string) {
	if path == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.byPath[path]; !exists {
		r.order = append(r.order, path)
	}
	r.byPath[path] = append(r.byPath[path], op)
	if r.onFlush != nil && !r.closed && r.timer == nil {
		r.timer = time.AfterFunc(r.debounce, r.flush)
	}
}

// drainUnsyncedLocked 提取尚未同步的新增写操作并推进游标。调用方必须持有 r.mu。
func (r *writeRecorder) drainUnsyncedLocked() map[string][]string {
	var delta map[string][]string
	for _, p := range r.order {
		ops := r.byPath[p]
		start := r.synced[p]
		if start >= len(ops) {
			continue
		}
		if delta == nil {
			delta = make(map[string][]string)
		}
		delta[p] = append([]string(nil), ops[start:]...)
		r.synced[p] = len(ops)
	}
	return delta
}

// flush 由防抖定时器触发，把未同步的增量写操作交给 onFlush 落盘。
func (r *writeRecorder) flush() {
	r.flushMu.Lock()
	defer r.flushMu.Unlock()

	r.mu.Lock()
	r.timer = nil
	if r.closed || r.onFlush == nil {
		r.mu.Unlock()
		return
	}
	delta := r.drainUnsyncedLocked()
	fn := r.onFlush
	r.mu.Unlock()

	if len(delta) > 0 {
		fn(delta)
	}
}

// closeAndDrain 停止防抖定时器，等待任何正在执行的 flush 结束，并返回剩余未同步的增量写操作。
func (r *writeRecorder) closeAndDrain() map[string][]string {
	r.mu.Lock()
	r.closed = true
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	r.mu.Unlock()

	// 等待可能已在运行的 flush() 退出，之后不再有并发回调。
	r.flushMu.Lock()
	defer r.flushMu.Unlock()

	r.mu.Lock()
	defer r.mu.Unlock()
	return r.drainUnsyncedLocked()
}

// ops 返回本次执行写过的路径及其操作类型（拷贝，调用方可安全持有）。
func (r *writeRecorder) ops() map[string][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string][]string, len(r.order))
	for _, p := range r.order {
		out[p] = append([]string(nil), r.byPath[p]...)
	}
	return out
}

// WriteConflict 一次并发写冲突。
type WriteConflict struct {
	// Path 发生冲突的相对路径。
	Path string `json:"path"`
	// NodeIDs 涉及该路径的节点（按 ID 排序，便于稳定比对）。
	NodeIDs []string `json:"nodeIds"`
	// Ops 各节点在该路径上的操作类型（write/replace/delete/move）。
	Ops []string `json:"ops"`
	// Destructive 是否涉及删除或移动。
	//
	// 破坏性冲突更严重：一个节点删掉/移走文件，另一个节点正在读或写它，
	// 损失不可逆且通常不表现为错误。
	Destructive bool `json:"destructive"`
}

// destructiveOps 视为破坏性的操作类型。
func isDestructiveOp(op string) bool {
	return op == "delete" || op == "move"
}

// detectWriteConflicts 在整条工作流范围内检测写路径冲突。
//
// 只统计**已完成或正在执行**的节点——pending 节点还没写过任何东西，
// 把它们算进来会产生大量虚假冲突。
func (wf *Workflow) detectWriteConflicts() []WriteConflict {
	type entry struct {
		nodeID string
		op     string
	}
	byPath := make(map[string][]entry)

	for _, n := range wf.Nodes {
		if len(n.WrittenOps) == 0 {
			continue
		}
		if n.Status != NodeCompleted && n.Status != NodeRunning && n.Status != NodeReviewing {
			continue
		}
		for p, ops := range n.WrittenOps {
			for _, op := range ops {
				byPath[p] = append(byPath[p], entry{nodeID: n.ID, op: op})
			}
		}
	}

	var conflicts []WriteConflict
	for path, entries := range byPath {
		if len(entries) < 2 {
			continue
		}
		// 同一节点重复写同一路径不算冲突（它自己覆盖自己是有意的）
		nodeSet := make(map[string]bool, len(entries))
		for _, e := range entries {
			nodeSet[e.nodeID] = true
		}
		if len(nodeSet) < 2 {
			continue
		}

		ids := make([]string, 0, len(nodeSet))
		for id := range nodeSet {
			ids = append(ids, id)
		}
		sort.Strings(ids)

		ops := make([]string, 0, len(entries))
		destructive := false
		for _, e := range entries {
			ops = append(ops, e.op)
			if isDestructiveOp(e.op) {
				destructive = true
			}
		}
		conflicts = append(conflicts, WriteConflict{
			Path:        path,
			NodeIDs:     ids,
			Ops:         ops,
			Destructive: destructive,
		})
	}

	sort.Slice(conflicts, func(i, j int) bool {
		return conflicts[i].Path < conflicts[j].Path
	})
	return conflicts
}
