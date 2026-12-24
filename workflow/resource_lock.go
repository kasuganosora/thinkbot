package workflow

import (
	"path"
	"sort"
	"strings"
)

// nodeResourceClaim 描述单个节点对共享工作区资源的读写声明。
//
// 只读 / 分析节点申请共享读锁（可彼此并行，但与活跃写锁互斥）；
// 写节点（edit / full / 未声明档位 / 显式声明 WriteScope）申请写锁：
// 若未限定或存在逃逸路径则退化为全局排他锁（global=true），
// 否则按规范化目录前缀列表与其他写锁做前缀重叠检测。
type nodeResourceClaim struct {
	isWrite  bool
	global   bool
	prefixes []string
}

// normalizeWriteScopes 规范化节点声明的写入作用域列表。
//
// 任何清洗后为空、"."、"*"、"/" 或以 ".." 开头的条目都无法安全归约为子目录前缀，
// 一律折叠为全局排他锁（global=true），防止通过相对路径逃逸绕过冲突判定。
func normalizeWriteScopes(scopes []string) (global bool, prefixes []string) {
	if len(scopes) == 0 {
		return true, nil
	}
	seen := make(map[string]struct{}, len(scopes))
	cleaned := make([]string, 0, len(scopes))
	for _, raw := range scopes {
		p := strings.TrimSpace(raw)
		if p == "" {
			return true, nil
		}
		p = strings.ReplaceAll(p, "\\", "/")
		if p == "*" || p == "/*" || strings.HasPrefix(p, "*") {
			return true, nil
		}
		p = strings.TrimLeft(p, "/")
		p = path.Clean(p)
		p = strings.Trim(p, "/")
		if p == "" || p == "." || p == "*" || p == ".." || strings.HasPrefix(p, "../") {
			return true, nil
		}
		// 若路径段含 glob 通配符（如 "api/*.go" 或 "pkg/**/gen"），回退到最深无通配符父目录前缀，
		// 避免把字面量 "api/*.go" 与 "api/foo.go" 误判为不重叠兄弟目录；顶层通配符退化为全局写锁。
		if strings.ContainsAny(p, "*?[") {
			segs := strings.Split(p, "/")
			keep := 0
			for _, seg := range segs {
				if strings.ContainsAny(seg, "*?[") {
					break
				}
				keep++
			}
			if keep == 0 {
				return true, nil
			}
			p = strings.Join(segs[:keep], "/")
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		cleaned = append(cleaned, p)
	}
	if len(cleaned) == 0 {
		return true, nil
	}
	sort.Strings(cleaned)
	// 去除被父目录前缀已覆盖的冗余子前缀（如 ["api", "api/v2"] -> ["api"]）。
	pruned := cleaned[:0]
	for _, p := range cleaned {
		if len(pruned) > 0 && scopesOverlap(pruned[len(pruned)-1], p) {
			continue
		}
		pruned = append(pruned, p)
	}
	return false, pruned
}

// classifyNodeResources 根据节点的 ToolProfile 与 WriteScope 推导资源锁声明。
func classifyNodeResources(node *DAGNode) nodeResourceClaim {
	if node == nil {
		return nodeResourceClaim{isWrite: true, global: true}
	}
	if len(node.WriteScope) > 0 {
		global, prefixes := normalizeWriteScopes(node.WriteScope)
		return nodeResourceClaim{
			isWrite:  true,
			global:   global,
			prefixes: prefixes,
		}
	}
	switch node.ToolProfile {
	case ProfileReadOnly, ProfileAnalysis:
		return nodeResourceClaim{isWrite: false}
	default:
		// ProfileEdit / ProfileFull / 空值均具备写入能力，缺省申请全局写锁。
		return nodeResourceClaim{isWrite: true, global: true}
	}
}

// scopesOverlap 判断两个已规范化的相对目录前缀是否相同或互为父子包含关系。
func scopesOverlap(a, b string) bool {
	if a == b {
		return true
	}
	return strings.HasPrefix(a+"/", b+"/") || strings.HasPrefix(b+"/", a+"/")
}

// claimsConflict 判断两个资源声明是否互斥。
//   - 读 vs 读：兼容（可并发）
//   - 读 vs 写：互斥（避免读到写了一半的工作区文件）
//   - 写 vs 写：任一为全局写锁则互斥；否则存在任意一对目录前缀重叠即互斥
func claimsConflict(a, b nodeResourceClaim) bool {
	if !a.isWrite && !b.isWrite {
		return false
	}
	if a.isWrite != b.isWrite {
		return true
	}
	if a.global || b.global {
		return true
	}
	for _, pa := range a.prefixes {
		for _, pb := range b.prefixes {
			if scopesOverlap(pa, pb) {
				return true
			}
		}
	}
	return false
}

// resourceLedger 追踪当前正在运行的节点持有的工作区读写锁。
//
// 零值可用（非并发安全，由 Scheduler.mu 统一保护）。
type resourceLedger struct {
	active map[string]nodeResourceClaim
}

// canAcquire 判断 nodeID 是否可以在不与在途节点冲突的前提下获取 claim。
func (l *resourceLedger) canAcquire(nodeID string, claim nodeResourceClaim) bool {
	if len(l.active) == 0 {
		return true
	}
	if _, already := l.active[nodeID]; already {
		return false
	}
	for _, held := range l.active {
		if claimsConflict(claim, held) {
			return false
		}
	}
	return true
}

// acquire 登记 nodeID 持有的资源锁（调用前应由 canAcquire 确认无冲突）。
func (l *resourceLedger) acquire(nodeID string, claim nodeResourceClaim) {
	if l.active == nil {
		l.active = make(map[string]nodeResourceClaim)
	}
	l.active[nodeID] = claim
}

// release 释放 nodeID 持有的资源锁。
func (l *resourceLedger) release(nodeID string) {
	delete(l.active, nodeID)
}

// activeCount 返回当前活跃锁数量。
func (l *resourceLedger) activeCount() int {
	return len(l.active)
}
