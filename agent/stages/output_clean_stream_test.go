package stages

import (
	"context"
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kasuganosora/thinkbot/agent/core"
	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/secret"
)

// streamClean 按 processStream 的组合方式（reply-control 过滤 → 标签清洗）处理切片。
func streamClean(chunks []string, replyTags bool) (string, []string) {
	var rc ReplyControlStreamFilter
	oc := NewOutputCleanStreamFilter(replyTags)
	var outs []string
	pub := func(s string) {
		if s != "" {
			outs = append(outs, s)
		}
	}
	for _, c := range chunks {
		pub(oc.Feed(rc.Feed(c)))
	}
	pub(oc.Feed(rc.Flush()))
	pub(oc.Flush())
	return strings.Join(outs, ""), outs
}

// sharedClean 是其他渠道 send:true 时的出站内容（与 LLMStage.Process 门控同一条链）。
func sharedClean(raw string) string {
	text := CleanOutboundText(raw)
	if _, clean, ok := parseReplyControl(text); ok {
		text = clean
	}
	return extractPublicReply(text)
}

// runeSplits 返回在 rune 边界上的全部二分切法（真实供应商按完整字符下发增量）。
func runeSplits(s string) [][]string {
	var out [][]string
	for i := range s {
		if i == 0 {
			continue
		}
		out = append(out, []string{s[:i], s[i:]})
	}
	return append(out, []string{s})
}

func perRune(s string) []string {
	var out []string
	for len(s) > 0 {
		_, n := utf8.DecodeRuneInString(s)
		out = append(out, s[:n])
		s = s[n:]
	}
	return out
}

func randomChunks(s string, r *rand.Rand) []string {
	var out []string
	runes := perRune(s)
	for len(runes) > 0 {
		n := 1 + r.Intn(6)
		if n > len(runes) {
			n = len(runes)
		}
		out = append(out, strings.Join(runes[:n], ""))
		runes = runes[n:]
	}
	return out
}

// allChunkings 覆盖：整段、所有二分切点、逐字符、若干随机切法。
func allChunkings(s string) [][]string {
	out := runeSplits(s)
	out = append(out, perRune(s))
	r := rand.New(rand.NewSource(int64(len(s))))
	for i := 0; i < 30; i++ {
		out = append(out, randomChunks(s, r))
	}
	return out
}

// parityCases：流式清洗后的拼接结果必须与其他渠道最终发送的内容逐字相同。
var parityCases = []struct {
	name string
	raw  string
}{
	{"internal then public + control", "<internal>用户在打招呼，回一句</internal>\n<public>你好呀～今天想聊什么？</public>\n@@REPLY_CONTROL@@{\"send\": true}"},
	{"public only multi paragraph", "<public>第一段\n\n第二段：\n```go\nfunc a() {\n    return\n}\n```</public>\n@@REPLY_CONTROL@@{\"send\": true}"},
	{"plain text + control", "部署测试收到，一切正常 ✅\n\n@@REPLY_CONTROL@@{\"send\": true}"},
	{"nested internal", "<internal>a<internal>b</internal>c</internal><public>ok</public>"},
	{"nested public", "<public>a<public>b</public>c</public>"},
	{"internal inside public", "<public>hi <internal>secret</internal> there</public>"},
	{"unclosed internal inside public", "<public>hi <internal>secret</public> tail"},
	{"unclosed internal after public", "<public>hi</public><internal>never closed"},
	{"internal only unclosed", "<internal>never closed and more text"},
	{"internal only closed", "<internal>只有心里话</internal>"},
	{"bare text around closed internal", "前言 <internal>心里话</internal> 后记"},
	{"trailing bare after closed internal", "<internal>心里话</internal>可见答复"},
	{"text after public kept as trailing", "<public>hi</public> trailing <b>text</b>"},
	{"empty public then real", "<public>  </public><public>real one</public><public>dup</public>"},
	{"distinct blocks across steps", "<public>稍等，我查一下</public><public>查到了：答案是 42。</public>\n@@REPLY_CONTROL@@{\"send\": true}"},
	{"near duplicate blocks", "<public>好的，收到！</public><public>好的,收到!</public>"},
	{"internal between blocks", "<public>a</public><internal>x</internal> bare <public>b</public>"},
	{"think then public", "<think>plan step 1\nstep 2</think>\n<public>答</public>"},
	{"think inside public", "<public>a<think>x</public>y</think>b</public>"},
	{"unclosed think", "ok<think>never closed"},
	{"mixed case tags", "<INTERNAL>x</Internal><Public>Hi</PUBLIC>"},
	{"stray html plain", "Hello <b>world</b>!\n<p>para</p>"},
	{"malformed public close", "答案在这/public>"},
	{"malformed internal", "<public>x/internal> y</public>"},
	{"lt not a tag", "1 < 2 and 3<4, a<b"},
	{"url slashes", "see https://example.com/path/index.html and a/b/c"},
	{"leading and trailing whitespace", "  \n <public>\n  spaced  \n</public>\n  "},
	{"attributes tag", "<public>see <a href=\"x\">link</a></public>"},
}

func TestOutputCleanStream_ParityWithSharedCleaning(t *testing.T) {
	for _, c := range parityCases {
		want := sharedClean(c.raw)
		for _, chunks := range allChunkings(c.raw) {
			got, _ := streamClean(chunks, true)
			if got != want {
				t.Fatalf("%s: chunks=%q\n got %q\nwant %q", c.name, chunks, got, want)
			}
		}
	}
}

// TestOutputCleanStream_InternalNeverStreamed：无论怎么切，<internal>/<think> 里的内容、
// 标签文本本身都不会出现在任何一段推送的 delta 里（包括闭合标签在后续 chunk 才到的情况）。
func TestOutputCleanStream_InternalNeverStreamed(t *testing.T) {
	raws := []string{
		"<internal>SECRET1</internal><public>ok</public>",
		"前言 <internal>SECRET1 跨\n多行</internal> 后记",
		"<public>a<internal>SECRET1</internal>b</public>",
		"<internal>SECRET1 <public>SECRET2</public> still</internal><public>ok</public>",
		"<think>SECRET1</think>ok<internal>SECRET2",
		"<internal>SECRET1</INTERNAL>tail",
	}
	for _, raw := range raws {
		for _, chunks := range allChunkings(raw) {
			got, outs := streamClean(chunks, true)
			if strings.Contains(got, "SECRET") {
				t.Fatalf("secret leaked: raw=%q chunks=%q got=%q", raw, chunks, got)
			}
			for _, o := range outs {
				if strings.ContainsAny(o, "<>") {
					t.Fatalf("tag text leaked in delta %q (raw=%q chunks=%q)", o, raw, chunks)
				}
			}
		}
	}
}

// TestOutputCleanStream_HoldBackOnlyPartialTag：普通文本立即放行，只扣住可能的半截标签。
func TestOutputCleanStream_HoldBackOnlyPartialTag(t *testing.T) {
	f := NewOutputCleanStreamFilter(true)
	if got := f.Feed("你好，这是正文"); got != "你好，这是正文" {
		t.Fatalf("plain text should pass through immediately, got %q", got)
	}
	if got := f.Feed("继续<inter"); got != "继续" {
		t.Fatalf("partial tag should be held back, got %q", got)
	}
	if got := f.Feed("nal>秘密"); got != "" {
		t.Fatalf("internal content must be suppressed, got %q", got)
	}
	if got := f.Feed("还是秘密</inte"); got != "" {
		t.Fatalf("still inside internal, got %q", got)
	}
	if got := f.Feed("rnal>"); got != "" {
		t.Fatalf("closing tag must be dropped, got %q", got)
	}
	// 出现过 <internal> 后，区块外裸文本不再放行（最终出站也不会包含它）。
	if got := f.Feed("外面的字<pub"); got != "" {
		t.Fatalf("outside text after internal should be suppressed, got %q", got)
	}
	if got := f.Feed("lic>公开"); got != "公开" {
		t.Fatalf("public content should stream, got %q", got)
	}
	if got := f.Feed("内容 "); got != "内容" {
		t.Fatalf("trailing whitespace held back, got %q", got)
	}
	if got := f.Feed("</public>之后"); got != "" {
		t.Fatalf("bare text after a public block is held until flush, got %q", got)
	}
	if got := f.Flush(); got != "\n\n之后" {
		t.Fatalf("flush should emit trailing bare answer, got %q", got)
	}

	// 非标签的 '<' 立即放行；半截 "<b" 在流尾原样放行（门控同样保留）。
	g := NewOutputCleanStreamFilter(true)
	if got := g.Feed("1 < 2"); got != "1 < 2" {
		t.Fatalf("got %q", got)
	}
	if got := g.Feed(" a<b"); got != " a" {
		t.Fatalf("got %q", got)
	}
	if got := g.Flush(); got != "<b" {
		t.Fatalf("flush got %q", got)
	}

	// 超过 maxStreamTagLen 仍无 '>'：不再扣住。
	h := NewOutputCleanStreamFilter(true)
	long := "<x" + strings.Repeat("y", maxStreamTagLen)
	if got := h.Feed(long); got != long {
		t.Fatalf("over-long pseudo tag should be released, got %q", got)
	}
}

// TestOutputCleanStream_ReplyTagsDisabled：门控未开启（其他渠道不剥 public/internal）时，
// 流式也只剥 think 块，其余标签原样保留，与出站内容一致。
func TestOutputCleanStream_ReplyTagsDisabled(t *testing.T) {
	raws := []string{
		"<think>plan</think>Hello <b>world</b> <public>x</public>",
		"a<thinking>x</thinking>b<internal>y</internal>",
		"ok<think>unclosed",
		"1 < 2 <thin",
	}
	for _, raw := range raws {
		want := CleanOutboundText(raw)
		for _, chunks := range allChunkings(raw) {
			got, _ := streamClean(chunks, false)
			if got != want {
				t.Fatalf("raw=%q chunks=%q got %q want %q", raw, chunks, got, want)
			}
		}
	}
}

// TestOutputCleanStream_BareTextAroundInternalParity：已闭合 <internal> 两侧的裸文本
// 必须同时出现在流式拼接和最终出站结果里，且心里话本身绝不推送。
func TestOutputCleanStream_BareTextAroundInternalParity(t *testing.T) {
	raw := "前言 <internal>x</internal> 后记"
	want := "前言\n\n后记"
	if got := sharedClean(raw); got != want {
		t.Fatalf("sharedClean = %q, want %q", got, want)
	}
	got, outs := streamClean([]string{"前言 ", "<internal>x</internal>", " 后记"}, true)
	if got != want {
		t.Fatalf("stream = %q, want %q", got, want)
	}
	for _, o := range outs {
		if strings.Contains(o, "x") && o != "前言" && !strings.Contains(o, "后记") {
			t.Fatalf("internal content leaked in %q", o)
		}
	}
}

// TestProcess_WebStreamMatchesReplyPayload 端到端：开启回复控制门控的 Web 私聊，
// 推给 EventBus 的增量拼接结果 == 门控产出的 ActionReply payload（即其他渠道会发送的内容），
// 且 send:false 的私聊 fail-open 语义不变。
func TestProcess_WebStreamMatchesReplyPayload(t *testing.T) {
	cases := []struct {
		name   string
		chunks []string
		want   string
	}{
		{
			name:   "internal + public + control split everywhere",
			chunks: []string{"<inte", "rnal>用户问", "候，简短回应</in", "ternal>\n<pu", "blic>晚上好", "！要不要", "聊聊今天？</pub", "lic>\n@@REPLY", "_CONTROL@@{\"se", "nd\": true}"},
			want:   "晚上好！要不要聊聊今天？",
		},
		{
			name:   "send false in private chat still replies with public text",
			chunks: []string{"<internal>其实不太想回</internal>", "<public>好的，", "收到。</public>", "\n@@REPLY_CONTROL@@", "{\"send\": false}"},
			want:   "好的，收到。",
		},
		{
			name:   "missing control falls back to explicit public",
			chunks: []string{"<internal>想法</internal><public>", "只发这句", "</public>"},
			want:   "只发这句",
		},
		{
			name:   "multi paragraph markdown keeps formatting",
			chunks: []string{"<public>第一段\n", "\n第二段\n```go\n", "    x := 1\n```", "</public>\n@@REPLY_CONTROL@@{\"send\": true}"},
			want:   "第一段\n\n第二段\n```go\n    x := 1\n```",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pub := &recordingPublisher{}
			stage := NewLLMStage("llm", &chunkStreamProvider{chunks: c.chunks}, LLMConfig{
				RequireReplyControl: true,
				StreamPublisher:     pub,
				MessageBuilder: func(msg core.Message) []llm.Message {
					return []llm.Message{llm.UserMessage(msg.Text)}
				},
			}, nil, nil)
			env := core.NewEnvelope(core.Message{
				ID: "web-1", TraceID: "t-web-1", BotID: "b1", Text: "hi", Source: "web",
				Channel: "web", UserID: "1", ChatType: core.ChatPrivate,
			})
			out, err := stage.Process(context.Background(), env)
			if err != nil {
				t.Fatalf("Process: %v", err)
			}
			replies := replyActions(out)
			if len(replies) != 1 {
				t.Fatalf("want 1 reply action, got %d", len(replies))
			}
			payload, _ := replies[0].Payload.(string)
			streamed := strings.Join(pub.deltas, "")
			if payload != c.want {
				t.Fatalf("payload = %q, want %q", payload, c.want)
			}
			if streamed != payload {
				t.Fatalf("streamed %q != payload %q (deltas=%q)", streamed, payload, pub.deltas)
			}
		})
	}
}

// withStreamSecretVault 把全局保险库换成内存库并登记一条真实值，供流式遮蔽测试用。
func withStreamSecretVault(t *testing.T, name, value string) {
	t.Helper()
	v, err := secret.New("")
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Register("", name, value, "流式遮蔽测试"); err != nil {
		t.Fatal(err)
	}
	prev := secret.Default()
	secret.SetDefault(v)
	t.Cleanup(func() { secret.SetDefault(prev) })
}

// TestOutputCleanStream_SecretRedactedAcrossChunks：无论增量怎么切（逐字符/二分/随机），
// 任何一段推送出去的 delta 都不含真实值甚至其前缀；拼接结果 == 出站 payload（parity），
// 且值被遮蔽成占位符。覆盖出站路径 1（<public>）与路径 3（纯文本，本次补齐 Redact）。
func TestOutputCleanStream_SecretRedactedAcrossChunks(t *testing.T) {
	const realValue = "REAL_SECRET_VALUE_abcdefgh"
	withStreamSecretVault(t, "svc.token", realValue)
	ph := secret.Placeholder("svc.token")

	raws := []string{
		"<public>调用内部接口完成，令牌 " + realValue + " 已使用。</public>\n@@REPLY_CONTROL@@{\"send\": true}",
		"部署完成，票据 " + realValue + " 已归档。\n@@REPLY_CONTROL@@{\"send\": true}",
	}
	for _, raw := range raws {
		want := sharedClean(raw)
		if strings.Contains(want, realValue) {
			t.Fatalf("outbound payload still contains raw secret: %q", want)
		}
		for _, chunks := range allChunkings(raw) {
			got, outs := streamClean(chunks, true)
			// 逐段 delta：既不能泄露完整值，也不能泄露其前缀（前缀靠 secHold 扣住）。
			for _, o := range outs {
				if strings.Contains(o, realValue) || strings.Contains(o, realValue[:8]) {
					t.Fatalf("secret leaked in a delta %q (chunks=%q)", o, chunks)
				}
			}
			if strings.Contains(got, realValue) {
				t.Fatalf("raw secret leaked in stream result %q (chunks=%q)", got, chunks)
			}
			if !strings.Contains(got, ph) {
				t.Fatalf("placeholder missing in stream %q (chunks=%q)", got, chunks)
			}
			if got != want {
				t.Fatalf("stream %q != outbound %q (chunks=%q)", got, want, chunks)
			}
		}
	}
}

// TestOutputCleanStream_SecretHoldThenRelease：精确验证跨 chunk 的值被扣住、拼完整后
// 才 Redact 放行；完整值在单 chunk 内直接遮蔽；流尾残缺前缀在 Flush 放行且不丢正文。
func TestOutputCleanStream_SecretHoldThenRelease(t *testing.T) {
	const val = "abcdefghijklmnop"
	withStreamSecretVault(t, "tok", val)
	ph := secret.Placeholder("tok")

	// 值被切成两段：前半扣住，一点前缀都不吐。
	f := NewOutputCleanStreamFilter(false)
	if got := f.Feed("token=" + val[:8]); !strings.HasPrefix(got, "token=") || strings.Contains(got, val[:4]) {
		t.Fatalf("partial value prefix should be held, got %q", got)
	}
	// 后半到达，与扣住的前半拼成完整值 → 遮蔽成占位符。
	if got := f.Feed(val[8:] + " ok"); got != ph+" ok" {
		t.Fatalf("joined value should be redacted, got %q", got)
	}

	// 完整值落在单个 chunk 内：直接遮蔽。
	g := NewOutputCleanStreamFilter(false)
	if got := g.Feed("x " + val + " y"); got != "x "+ph+" y" {
		t.Fatalf("complete value in one chunk should be redacted, got %q", got)
	}

	// 流尾只有残缺前缀（值从未完整出现）：Feed 扣住，Flush 放行该前缀（非完整票据，安全）。
	h := NewOutputCleanStreamFilter(false)
	if got := h.Feed("tail " + val[:5]); strings.Contains(got, val[:3]) {
		t.Fatalf("trailing prefix should stay held until flush, got %q", got)
	}
	if got := h.Flush(); got != val[:5] {
		t.Fatalf("flush should release only the held trailing prefix, got %q", got)
	}
}

// TestProcess_NoReplyControl_RedactsSecret：门控未开启（RequireReplyControl=false，
// 即 replyTags=false）时，出站不经过 publicReplyWithAudit，原本会绕过 Redact。
// 端到端验证最终 ActionReply payload 与 Web 流式拼接都已跨 chunk 遮蔽票据。
func TestProcess_NoReplyControl_RedactsSecret(t *testing.T) {
	const realValue = "RAW_CREDENTIAL_VALUE_abcdefgh"
	withStreamSecretVault(t, "svc.token", realValue)
	ph := secret.Placeholder("svc.token")

	pub := &recordingPublisher{}
	stage := NewLLMStage("llm", &chunkStreamProvider{
		chunks: []string{
			"部署完成，票据 " + realValue[:18],
			realValue[18:] + " 已归档。",
		},
	}, LLMConfig{
		RequireReplyControl: false,
		StreamPublisher:     pub,
		MessageBuilder: func(msg core.Message) []llm.Message {
			return []llm.Message{llm.UserMessage(msg.Text)}
		},
	}, nil, nil)
	env := core.NewEnvelope(core.Message{
		ID: "web-3", TraceID: "t-web-3", BotID: "b1", Text: "hi", Source: "web",
		Channel: "web", UserID: "1", ChatType: core.ChatPrivate,
	})
	out, err := stage.Process(context.Background(), env)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	replies := replyActions(out)
	if len(replies) != 1 {
		t.Fatalf("want 1 reply, got %d", len(replies))
	}
	payload, _ := replies[0].Payload.(string)
	if strings.Contains(payload, realValue) {
		t.Fatalf("raw secret leaked into outbound payload: %q", payload)
	}
	if !strings.Contains(payload, ph) {
		t.Fatalf("placeholder missing in payload: %q", payload)
	}
	streamed := strings.Join(pub.deltas, "")
	if strings.Contains(streamed, realValue) {
		t.Fatalf("raw secret leaked into stream: %q", streamed)
	}
	if !strings.Contains(streamed, ph) {
		t.Fatalf("placeholder missing in stream: %q", streamed)
	}
	if streamed != payload {
		t.Fatalf("streamed %q != payload %q (deltas=%q)", streamed, payload, pub.deltas)
	}
}
