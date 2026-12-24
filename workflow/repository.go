package workflow

import (
	"errors"
	"sort"
	"sync"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/kasuganosora/thinkbot/dao"
	"github.com/kasuganosora/thinkbot/util/errs"
)

// ============================================================================
// Repository — 持久化仓储（内存优先 + DB 双写）
// ============================================================================

var (
	// ErrStaleRevision 表示写入时指定的 ExpectedRevision 与持久化最新 Revision 不一致。
	ErrStaleRevision = errors.New("workflow stale revision")

	// ErrTerminalOverwrite 表示试图在未显式 AllowReopen 的情况下覆盖已处于终态的工作流状态
	// （如滞后 goroutine 把 terminated/completed 回写成 running，或将一种终态覆写为另一种终态）。
	ErrTerminalOverwrite = errors.New("workflow terminal state cannot be overwritten")
)

// SaveOptions 控制 Repository.SaveWithOptions 的乐观并发与终态保护行为。
type SaveOptions struct {
	// ExpectedRevision > 0 时要求存储中的当前 Revision 必须精确匹配，否则返回 ErrStaleRevision。
	ExpectedRevision int64
	// AllowReopen 为 true 时允许合法重开入口（Resume / restartFromNode / Steer）
	// 将终态工作流重新转回非终态。
	AllowReopen bool
}

// validateStatusTransition 校验工作流状态持久化转移不变量：
//   - 已终态 → 同一终态（如 SetNeedsContinuation / ConfirmContinuation / DissociateSessionWorkflows
//     更新元数据）：合法放行；
//   - 已终态 → 非终态：仅当 allowReopen == true 时允许，否则返回 ErrTerminalOverwrite；
//   - 已终态 A → 另一终态 B（如 terminated → completed）：始终拒绝并返回 ErrTerminalOverwrite。
func validateStatusTransition(cur, next WorkflowStatus, allowReopen bool) error {
	if !cur.IsTerminal() {
		return nil
	}
	if next == cur {
		return nil
	}
	if !next.IsTerminal() {
		if allowReopen {
			return nil
		}
		return errs.Wrapf(ErrTerminalOverwrite, "cannot transition terminal status %s to %s without AllowReopen", cur, next)
	}
	return errs.Wrapf(ErrTerminalOverwrite, "cannot overwrite terminal status %s with %s", cur, next)
}

// maxCacheSize 缓存条目上限。超过时淘汰最早的终态工作流。
const maxCacheSize = 500

// Repository 管理工作流的持久化。
// 读操作优先从内存 map 获取（O(1)），写操作同时更新内存和 DB。
type Repository struct {
	mu     sync.RWMutex
	cache  map[string]*Workflow
	db     *gorm.DB
	logger *zap.SugaredLogger
}

// NewRepository 创建仓储实例。
// db 可为 nil（纯内存模式，适用于测试）。
func NewRepository(db *gorm.DB, logger *zap.SugaredLogger) *Repository {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	SetPkgLogger(logger)
	return &Repository{
		cache:  make(map[string]*Workflow),
		db:     db,
		logger: logger.With("stage", "workflow_repo"),
	}
}

// DB 返回底层数据库连接（纯内存模式下返回 nil）。
func (r *Repository) DB() *gorm.DB {
	if r == nil {
		return nil
	}
	return r.db
}

// Save 保存工作流（内存 + DB 双写），默认启用终态防回写保护且不做 Revision CAS。
func (r *Repository) Save(wf *Workflow) error {
	return r.SaveWithOptions(wf, SaveOptions{})
}

// SaveWithOptions 带跨实例事务级终态保护与可选 Revision 乐观锁的持久化写入。
//
// 当 r.db != nil 时，校验直接在 SQLite 事务内对照 DB 最新行执行，
// 防止同进程多 Repository 实例（如 WorkflowService 与 per-bot 引擎）之间用旧快照覆写终态。
func (r *Repository) SaveWithOptions(wf *Workflow, opts SaveOptions) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	origRev := wf.Revision
	origUpdatedAt := wf.UpdatedAt
	now := time.Now()

	if r.db != nil {
		var savedModel *dao.WorkflowModel
		err := r.db.Transaction(func(tx *gorm.DB) error {
			var nextRev int64 = 1
			var existing dao.WorkflowModel
			qerr := tx.First(&existing, "id = ?", wf.ID).Error
			switch {
			case qerr == nil:
				if cur, derr := FromModel(&existing); derr == nil && cur != nil {
					if verr := validateStatusTransition(cur.Status, wf.Status, opts.AllowReopen); verr != nil {
						return verr
					}
					if opts.ExpectedRevision > 0 && cur.Revision != opts.ExpectedRevision {
						return errs.Wrapf(ErrStaleRevision, "workflow %s revision mismatch: expected %d, got %d",
							wf.ID, opts.ExpectedRevision, cur.Revision)
					}
					nextRev = cur.Revision + 1
				}
			case errors.Is(qerr, gorm.ErrRecordNotFound):
				if opts.ExpectedRevision > 0 {
					return errs.Wrapf(ErrStaleRevision, "workflow %s does not exist (expected revision %d)",
						wf.ID, opts.ExpectedRevision)
				}
			default:
				return errs.Wrapf(qerr, "failed to load workflow %s before save", wf.ID)
			}

			wf.Revision = nextRev
			wf.UpdatedAt = now
			model, merr := ToModel(wf)
			if merr != nil {
				return errs.Wrapf(merr, "failed to serialize workflow %s", wf.ID)
			}
			if serr := tx.Save(model).Error; serr != nil {
				return errs.Wrapf(serr, "failed to save workflow %s to DB", wf.ID)
			}
			savedModel = model
			return nil
		})
		if err != nil {
			wf.Revision = origRev
			wf.UpdatedAt = origUpdatedAt
			if !errors.Is(err, ErrTerminalOverwrite) && !errors.Is(err, ErrStaleRevision) {
				r.logger.Errorw("failed to persist workflow to DB",
					"workflow_id", wf.ID, "error", err)
			}
			return err
		}

		// 用 DB 实际写入的时间戳校准缓存快照。
		//
		// WorkflowModel.UpdatedAt 命中 gorm 的 autoUpdateTime 约定，保存时会被 gorm
		// 用自己的 time.Now() 覆盖，比上面赋的值略晚。若不校准，Get 的新鲜度比对会
		// 认为「自己刚写的缓存已过期」，每次读都白白重新从 DB 反序列化一遍。
		if savedModel != nil && !savedModel.UpdatedAt.IsZero() {
			wf.UpdatedAt = savedModel.UpdatedAt
		}
		snapshot := cloneWorkflow(wf)
		r.cache[wf.ID] = snapshot
		if len(r.cache) > maxCacheSize {
			r.evictTerminal()
		}
		return nil
	}

	// 纯内存模式（db == nil）：对本地缓存执行完全一致的状态转移与 Revision 校验。
	var nextRev int64 = 1
	if cur, exists := r.cache[wf.ID]; exists && cur != nil {
		if verr := validateStatusTransition(cur.Status, wf.Status, opts.AllowReopen); verr != nil {
			return verr
		}
		if opts.ExpectedRevision > 0 && cur.Revision != opts.ExpectedRevision {
			return errs.Wrapf(ErrStaleRevision, "workflow %s revision mismatch: expected %d, got %d",
				wf.ID, opts.ExpectedRevision, cur.Revision)
		}
		nextRev = cur.Revision + 1
	} else if opts.ExpectedRevision > 0 {
		return errs.Wrapf(ErrStaleRevision, "workflow %s does not exist (expected revision %d)",
			wf.ID, opts.ExpectedRevision)
	}

	wf.Revision = nextRev
	wf.UpdatedAt = now
	r.cache[wf.ID] = cloneWorkflow(wf)
	if len(r.cache) > maxCacheSize {
		r.evictTerminal()
	}
	return nil
}

// evictTerminal 从缓存中淘汰最早的终态工作流，直到缓存大小降到 maxCacheSize 以下。
// 调用方必须持有 r.mu 写锁。
func (r *Repository) evictTerminal() {
	type entry struct {
		id        string
		createdAt time.Time
	}
	var terminal []entry
	for id, wf := range r.cache {
		if wf.Status.IsTerminal() {
			terminal = append(terminal, entry{id, wf.CreatedAt})
		}
	}
	// 按 createdAt 升序（最旧优先淘汰）
	sort.Slice(terminal, func(i, j int) bool {
		return terminal[i].createdAt.Before(terminal[j].createdAt)
	})
	for _, e := range terminal {
		if len(r.cache) <= maxCacheSize {
			break
		}
		delete(r.cache, e.id)
	}
}

// Get 获取工作流。
//
// 内存缓存只作为「本实例写过的快照」的快速通道，命中后仍需与 DB 的 updated_at 比对，
// 因为**同一进程里存在多个 Repository 实例**：
//   - api/botservice.go 为每个 bot 建一个引擎（带工作空间工具），它才是真正执行工作流、写 DB 的那个
//   - api/workflow_service.go 另建一个引擎，专门服务 HTTP 查询
//
// 两者各有独立缓存。若无条件信任缓存，API 侧会永远返回自己创建工作流那一刻的快照
// （status=analyzing、nodeCount=0），而实际执行进度只存在于 bot 侧缓存与 DB 中——
// 表现为「后端在跑、UI 永远显示分析中」，且刷新、清缓存都无效。
func (r *Repository) Get(id string) (*Workflow, error) {
	r.mu.RLock()
	cached, hit := r.cache[id]
	var cachedAt time.Time
	if hit {
		cachedAt = cached.UpdatedAt
	}
	r.mu.RUnlock()

	// 纯内存模式（db == nil）：缓存即唯一数据源。
	if r.db == nil {
		if hit {
			r.mu.RLock()
			clone := cloneWorkflow(cached)
			r.mu.RUnlock()
			return clone, nil
		}
		return nil, errs.Newf("workflow %s not found", id)
	}

	if hit {
		// 只取 updated_at 做新鲜度判断，避免每次都反序列化整个 Data。
		var head dao.WorkflowModel
		err := r.db.Model(&dao.WorkflowModel{}).
			Select("id", "updated_at").
			First(&head, "id = ?", id).Error
		if err != nil {
			// DB 不可用时退回缓存，保证可用性（宁可旧也不要报错）。
			r.mu.RLock()
			clone := cloneWorkflow(cached)
			r.mu.RUnlock()
			return clone, nil
		}
		// 缓存不比 DB 旧 → 直接用缓存。
		if !head.UpdatedAt.After(cachedAt) {
			r.mu.RLock()
			clone := cloneWorkflow(cached)
			r.mu.RUnlock()
			return clone, nil
		}
		// 否则落到下面重新从 DB 载入。
	}

	var model dao.WorkflowModel
	if err := r.db.First(&model, "id = ?", id).Error; err != nil {
		return nil, errs.Wrapf(err, "workflow %s not found", id)
	}
	wf, err := FromModel(&model)
	if err != nil {
		return nil, errs.Wrapf(err, "failed to deserialize workflow %s", id)
	}
	// 填充缓存（存入 clone），FromModel 返回的 wf 已是独立对象，可直接返回
	r.mu.Lock()
	r.cache[id] = cloneWorkflow(wf)
	r.mu.Unlock()
	return wf, nil
}

// FindNonTerminal 从 DB 中查找所有非终态工作流（analyzing/running/interrupted）。
// 纯内存模式下扫描缓存。
// 用于启动时崩溃恢复。
func (r *Repository) FindNonTerminal() ([]*Workflow, error) {
	if r.db != nil {
		var models []dao.WorkflowModel
		// GORM 无法在 JSON 内查询，所以取出全部然后内存过滤
		if err := r.db.Find(&models).Error; err != nil {
			return nil, errs.Wrap(err, "failed to query workflows from DB")
		}

		var result []*Workflow
		for i := range models {
			wf, err := FromModel(&models[i])
			if err != nil {
				r.logger.Warnw("failed to deserialize workflow during recovery scan",
					"workflow_id", models[i].ID, "error", err)
				continue
			}
			if wf.Status.IsRecoverable() {
				result = append(result, wf)
			}
		}
		return result, nil
	}

	// 纯内存模式
	r.mu.RLock()
	defer r.mu.RUnlock()
	var result []*Workflow
	for _, wf := range r.cache {
		if wf.Status.IsRecoverable() {
			result = append(result, cloneWorkflow(wf))
		}
	}
	return result, nil
}

// FindByStatus 查找处于指定状态集合中的所有工作流（支持 DB 与纯内存模式）。
func (r *Repository) FindByStatus(statuses ...WorkflowStatus) ([]*Workflow, error) {
	if len(statuses) == 0 {
		return nil, nil
	}
	want := make(map[WorkflowStatus]struct{}, len(statuses))
	for _, st := range statuses {
		want[st] = struct{}{}
	}

	if r.db != nil {
		var models []dao.WorkflowModel
		if err := r.db.Find(&models).Error; err != nil {
			return nil, errs.Wrap(err, "failed to query workflows from DB")
		}
		var result []*Workflow
		for i := range models {
			wf, err := FromModel(&models[i])
			if err != nil {
				r.logger.Warnw("failed to deserialize workflow during status scan",
					"workflow_id", models[i].ID, "error", err)
				continue
			}
			if _, ok := want[wf.Status]; ok {
				result = append(result, wf)
			}
		}
		return result, nil
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	var result []*Workflow
	for _, wf := range r.cache {
		if _, ok := want[wf.Status]; ok {
			result = append(result, cloneWorkflow(wf))
		}
	}
	return result, nil
}

// FindNeedingContinuation 从 DB 扫描终态且 NeedsContinuation==true 的工作流。
// 纯内存模式扫描缓存。用于启动续跑恢复：识别「工作流已完成但续跑回复因重启丢失」的
// 工作流，重新注入续跑消息唤醒 agent（仅一次）。
func (r *Repository) FindNeedingContinuation() ([]*Workflow, error) {
	if r.db != nil {
		var models []dao.WorkflowModel
		// GORM 无法在 JSON 内查询，所以取出全部然后内存过滤。
		if err := r.db.Find(&models).Error; err != nil {
			return nil, errs.Wrap(err, "failed to query workflows from DB")
		}
		var result []*Workflow
		for i := range models {
			wf, err := FromModel(&models[i])
			if err != nil {
				r.logger.Warnw("failed to deserialize workflow during continuation scan",
					"workflow_id", models[i].ID, "error", err)
				continue
			}
			if wf.Status.IsTerminal() && wf.NeedsContinuation {
				result = append(result, wf)
			}
		}
		return result, nil
	}

	// 纯内存模式
	r.mu.RLock()
	defer r.mu.RUnlock()
	var result []*Workflow
	for _, wf := range r.cache {
		if wf.Status.IsTerminal() && wf.NeedsContinuation {
			result = append(result, cloneWorkflow(wf))
		}
	}
	return result, nil
}

// List 列出最近的工作流（按创建时间降序，最多 limit 条）。
func (r *Repository) List(limit int) ([]*Workflow, error) {
	if limit <= 0 {
		limit = 20
	}

	if r.db != nil {
		var models []dao.WorkflowModel
		if err := r.db.Order("created_at DESC").Limit(limit).Find(&models).Error; err != nil {
			return nil, errs.Wrap(err, "failed to list workflows from DB")
		}
		result := make([]*Workflow, 0, len(models))
		for i := range models {
			wf, err := FromModel(&models[i])
			if err != nil {
				continue
			}
			result = append(result, wf)
		}
		return result, nil
	}

	// 纯内存模式
	r.mu.RLock()
	result := make([]*Workflow, 0, len(r.cache))
	for _, wf := range r.cache {
		result = append(result, cloneWorkflow(wf))
	}
	r.mu.RUnlock()
	// 按 CreatedAt 降序排序，与 DB 模式的 ORDER BY created_at DESC 保持一致
	sort.Slice(result, func(i, j int) bool {
		return result[i].CreatedAt.After(result[j].CreatedAt)
	})
	if len(result) > limit {
		result = result[:limit]
	}
	return result, nil
}
