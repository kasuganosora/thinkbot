package stages

import (
	"strings"
	"unicode"

	"github.com/kasuganosora/thinkbot/agent/memory"
	"github.com/kasuganosora/thinkbot/secret"
)

// 多段 <public> 的合并与近重复去重。
//
// 一轮回复可以跨多个工具步骤：processStream 把所有步骤的文本拼进 result.Text，所以模型在
// 第 1 步写的过场话（"容栞娜翻翻资料…"）和最后一步的真正答复会是两个不同的 <public> 区块。
// 5fb36fa 为了避免「同一段话发两遍」改成只取第一个区块，结果把真正的答复丢了
// （2026-10-06 21:49 TG 私聊只发出了过场话）。
//
// 现在的规则（extractPublicReply 与 OutputCleanStreamFilter 共用，保证渠道发送 / 落库 /
// Web 流式三处一致）：
//   - 按出现顺序保留每个清洗后非空的区块，用空行（"\n\n"）连接；
//   - 与任一已保留区块「近乎相同」的区块丢弃（保留先出现的那份——流式已经推出去的文字收不回来）。
//
// 「近乎相同」= 归一化（全角折半角、转小写、去掉标点/空白/符号/emoji）后：
//   - 前 publicDupPrefixRunes 个字的相似度 ≥ publicDupPrefixSim（短区块 ≥ publicDupShortSim），且
//   - 全文相似度 ≥ publicDupFullSim（相似度 = 1 - 编辑距离/较长者长度）。
//
// 阈值依据线上历史多区块样本：真重复（全半角/错别字差异 0.98+、改写 前缀0.83/全文0.58）
// 都能命中；不同内容（过场话+答复、错误结论+更正）前缀相似度都在 0.15 以下，不会被误判。
const (
	publicDupPrefixRunes = 48
	publicDupPrefixSim   = 0.8
	publicDupFullSim     = 0.5
	// publicDupShortSim 用于不足 publicDupPrefixRunes 字的短区块（此时前缀即全文）。
	publicDupShortSim = 0.9
	// publicDupMaxRunes 限制参与编辑距离计算的长度（O(n²)），超长区块只比较前这么多字。
	publicDupMaxRunes = 2000
)

// publicOpenLiteral 是大小写不敏感扫描用的 <public> 开标签（比较前先做 ASCII 小写）。
const publicOpenLiteral = "<public>"

// hasUnclosedInternal 报告 s 里是否存在未闭合的宽松 `<internal` 区域（`>` 可缺）。
// 未闭合时心里话边界不明，出站必须整段 fail-closed，不能把标签外的半句放出去。
func hasUnclosedInternal(s string) bool {
	rest := s
	for len(rest) > 0 {
		rel := memory.IndexLooseInternalOpen(rest)
		if rel < 0 {
			return false
		}
		seg := rest[rel:]
		end, closed, ok := memory.ConsumeLooseInternal(seg)
		if !ok {
			return false
		}
		if !closed || end <= 0 || end > len(seg) {
			return true
		}
		rest = seg[end:]
	}
	return false
}

// bareSegmentsOutsideInternal 按出现顺序返回所有闭合 `<internal>` 区块之外的原文片段。
// 调用方须先确认没有未闭合 internal；本函数在遇到未闭合区域时停止，其后内容不取。
func bareSegmentsOutsideInternal(clean string) []string {
	var segs []string
	i := 0
	for i < len(clean) {
		rel := memory.IndexLooseInternalOpen(clean[i:])
		if rel < 0 {
			segs = append(segs, clean[i:])
			break
		}
		if rel > 0 {
			segs = append(segs, clean[i:i+rel])
		}
		end, closed, ok := memory.ConsumeLooseInternal(clean[i+rel:])
		if !ok || !closed || end <= 0 {
			break
		}
		i += rel + end
	}
	return segs
}

// publicBlockContents 按顺序返回 clean 中所有成对 <public> 区块的原始内文，跳过位于顶层
// <internal> 区块内的 <public>（那是心里话的一部分，与流式过滤器的处理一致）。
// 未闭合的 <public> / <internal> 之后的内容一律不取。
func publicBlockContents(clean string) []string {
	blocks, _ := publicBlockContentsAndTail(clean)
	return blocks
}

// publicBlockContentsAndTail 与 publicBlockContents 相同，并额外返回最后一个成对
// </public> 之后的原文（可含后续 <internal> 区块与裸文本）。未闭合的 <public> /
// <internal> 会截断扫描：其后不取，但其前、位于末个 </public> 之后的文本仍作为
// trailing 返回（供 extractPublicReply 把「标签外正文」并入公开回复）。
func publicBlockContentsAndTail(clean string) (blocks []string, trailing string) {
	pos := 0
	lastPublicEnd := -1
	for pos < len(clean) {
		pubRel := strings.Index(asciiLower(clean[pos:]), publicOpenLiteral)
		intRel := memory.IndexLooseInternalOpen(clean[pos:])
		if pubRel < 0 && intRel < 0 {
			break
		}
		// 宽松 `<internal`（`>` 可缺）优先于里面的 <public>：那段是心里话，不能被当成公开区挖出来。
		// 闭合认 `</internal>` / `/internal`（`>` 都可缺）；没有闭合则截断，与旧的未闭合 internal 一样。
		if intRel >= 0 && (pubRel < 0 || intRel < pubRel) {
			start := pos + intRel
			end, closed, ok := memory.ConsumeLooseInternal(clean[start:])
			if !ok || !closed {
				if lastPublicEnd >= 0 {
					// 缺 '>' 的未闭合开标签要留在 trailing 里，让闸门整段拒收
					// （残片本身不能外发，残片前面的半句也不能借清洗后的空档漏出去）。
					// 带 '>' 的未闭合 <internal> 仍按旧规则截断：心里话不进 trailing。
					if memory.MalformedInternalOpen(clean[start:]) {
						trailing = clean[lastPublicEnd:]
					} else {
						trailing = clean[lastPublicEnd:start]
					}
				}
				return blocks, trailing
			}
			pos = start + end
			continue
		}
		start := pos + pubRel
		m := publicTagRe.FindStringSubmatchIndex(clean[start:])
		if m == nil || m[0] != 0 {
			// 未闭合的 <public>（流式截断的半句话）不取；此前 trailing 仍可保留。
			if lastPublicEnd >= 0 {
				trailing = clean[lastPublicEnd:start]
			}
			return blocks, trailing
		}
		blocks = append(blocks, clean[start+m[2]:start+m[3]])
		pos = start + m[1]
		lastPublicEnd = pos
	}
	if lastPublicEnd >= 0 {
		trailing = clean[lastPublicEnd:]
	}
	return blocks, trailing
}

// stripReplyControlSuffix 去掉正文末尾的 @@REPLY_CONTROL@@ 及其后 JSON（若有）。
// trailing 提取时控制块可能仍粘在 </public> 之后（explicitPublicReply 在 parse 失败路径上
// 会拿到未剥离的原文），必须先去掉再判「是否实质答复」，否则会被 looksLikeInternalThinking
// 当成协议泄漏整段丢弃。
func stripReplyControlSuffix(s string) string {
	if idx := strings.Index(s, "@@REPLY_CONTROL@@"); idx >= 0 {
		return strings.TrimRight(s[:idx], " \t\n\r")
	}
	return s
}

// significantTrailingPublic 判断 </public> 后的裸文本是否值得并入公开回复。
// 纯空白、纯标点/符号碎片（如残留的「（」）、以及疑似裸思考泄漏的文本一律丢弃。
//
// 泄漏判定用 looksLikePrivateTrailing（比 looksLikeInternalThinking 多中文独白元话语、
// 私有标签残片、通用协议标记）：3987099 把「标签外文本并入公开回复」这条路径从
// fail-closed 放宽了，闸门必须比路径 3 更严，否则中文 bot 的心里话会原样发到频道。
func significantTrailingPublic(s string) bool {
	s = strings.TrimSpace(stripReplyControlSuffix(s))
	if s == "" || looksLikePrivateTrailing(s) {
		return false
	}
	return len(normalizeForDedup(s)) > 0
}

// cleanPublicBlock 对单个 <public> 区块内文做出站清洗：剥离夹带的 <internal>、
// 被整段复述的召回记忆块，以及残留标签。
//
// 顺序不能反：召回块必须**先**整块剥掉（连内容一起），否则下一步的 strayTagRe
// 只把 <recalled_memory> 标签本身去掉、正文原样留下——那正好是跨会话召回
// 最怕的结果（私聊记忆被复述进群聊）。
func cleanPublicBlock(content string) string {
	// 工具调用 DSL 残片必须最先整块剥掉：它的标签以全角竖线开头，strayTagRe
	// 匹配不到，留到后面就会连参数值一起被当成公开回复发出。
	out := memory.StripDSMLBlocks(strings.TrimSpace(content))
	out = memory.StripExecutionRecords(out)
	out = memory.StripRecallBlocks(out)
	out = memory.StripInternalTags(out)
	out = strings.TrimSpace(strayTagRe.ReplaceAllString(out, ""))
	// 纵深防御：万一票据明文经记忆/幻觉混入出站正文，最后一道遮蔽成占位符。
	// 保险库为空时 Redact 是 no-op，不改变既有行为；流式实时推送（emit 路径）
	// 不走这里，其跨 chunk 遮蔽属后续加固项。
	return secret.Default().Redact(out)
}

// publicBlockSet 记录已决定发送的区块（及其归一化形式）。
type publicBlockSet struct {
	raw  []string
	norm [][]rune
}

func (s *publicBlockSet) add(block string) {
	s.raw = append(s.raw, block)
	s.norm = append(s.norm, normalizeForDedup(block))
}

func (s *publicBlockSet) len() int { return len(s.raw) }

func (s *publicBlockSet) join() string { return strings.Join(s.raw, "\n\n") }

// isDuplicate 报告 block 是否与任一已保留区块近乎相同。
func (s *publicBlockSet) isDuplicate(block string) bool {
	nb := normalizeForDedup(block)
	for i, nk := range s.norm {
		if len(nb) == 0 || len(nk) == 0 {
			// 纯符号/emoji 区块：只有完全相同才算重复。
			if strings.TrimSpace(block) == strings.TrimSpace(s.raw[i]) {
				return true
			}
			continue
		}
		if prefixSimilar(nk, nb) && runeSimilarity(capRunes(nk, publicDupMaxRunes), capRunes(nb, publicDupMaxRunes)) >= publicDupFullSim {
			return true
		}
	}
	return false
}

// prefixVerdict 供流式过滤器在区块闭合前提前裁决。block 的归一化前缀不足
// publicDupPrefixRunes 个字时 decided=false（还不能判断）；满了之后前缀就不会再变：
//   - distinct=true：与所有已保留区块的前缀都不相似 —— isDuplicate 必然为 false
//     （它要求前缀相似），可以不等闭合就开始推送；
//   - distinct=false：前缀与某个已保留区块相似，是重复候选，须等闭合后用 isDuplicate 裁决。
func (s *publicBlockSet) prefixVerdict(block string) (decided, distinct bool) {
	nb := normalizeForDedup(block)
	if len(nb) < publicDupPrefixRunes {
		return false, false
	}
	for _, nk := range s.norm {
		if len(nk) > 0 && prefixSimilar(nk, nb) {
			return true, false
		}
	}
	return true, true
}

// prefixSimilar 比较两者归一化后的前 publicDupPrefixRunes 个字。短文本的编辑距离比例太粗
// （"第一段" vs "第二段" 只差一字就有 0.67），所以比较长度不足时要求更高的
// publicDupShortSim。阈值只取决于截断后的长度：流式提前裁决时 block 前缀已满，
// 与闭合后 isDuplicate 的判断完全一致。
func prefixSimilar(a, b []rune) bool {
	a, b = capRunes(a, publicDupPrefixRunes), capRunes(b, publicDupPrefixRunes)
	th := publicDupPrefixSim
	if max(len(a), len(b)) < publicDupPrefixRunes {
		th = publicDupShortSim
	}
	return runeSimilarity(a, b) >= th
}

func capRunes(r []rune, n int) []rune {
	if len(r) > n {
		return r[:n]
	}
	return r
}

// normalizeForDedup 全角 ASCII 折成半角、转小写，只保留字母/数字/组合附加符号。
func normalizeForDedup(s string) []rune {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r >= 0xFF01 && r <= 0xFF5E {
			r -= 0xFEE0
		}
		if unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r) {
			out = append(out, unicode.ToLower(r))
		}
	}
	return out
}

// runeSimilarity = 1 - Levenshtein(a,b)/max(len)；两者皆空视为相同。
func runeSimilarity(a, b []rune) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 1
	}
	maxLen := len(a)
	if len(b) > maxLen {
		maxLen = len(b)
	}
	return 1 - float64(levenshtein(a, b))/float64(maxLen)
}

func levenshtein(a, b []rune) int {
	if len(a) < len(b) {
		a, b = b, a
	}
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}
