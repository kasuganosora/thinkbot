package http

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kasuganosora/thinkbot/util/errs"
	"github.com/kasuganosora/thinkbot/util/log"
	"github.com/kasuganosora/thinkbot/util/watchdog"
)

// streamErrorBodyLimit 限制错误响应体读取的最大字节数。
const streamErrorBodyLimit = 64 * 1024 // 64KB

// StreamHTTPError 表示流式连接在建立阶段遇到的 HTTP 错误（非 200）。
//
// 与普通的 errs.Error 不同，此类型保留了错误响应体的原始字节，
// 便于上层 SDK 解析为具体的 API 错误（如 Anthropic APIError）。
//
// 可通过 errors.As(err, &streamErr) 提取。
type StreamHTTPError struct {
	StatusCode int
	Body       []byte
	Headers    http.Header
	URL        string
}

func (e *StreamHTTPError) Error() string {
	// Body 只留给调用方在内存里分类，不能出现在 Error()、日志或事件里。
	return fmt.Sprintf("stream HTTP error %d on %s", e.StatusCode, e.URL)
}

// streamConnResult 封装流式连接建立后的结果。
type streamConnResult struct {
	resp    *http.Response
	reqURL  string
	wd      *watchdog.Watchdog
	wdOwned bool
	origCtx context.Context
	start   time.Time
}

// streamConnect 是 SSE 和 Stream 共用的连接建立逻辑。
//
// 职责：
//   - 看门狗创建/管理
//   - 构建 HTTP 请求
//   - 发送请求（使用零超时客户端）
//   - 连接错误分类（watchdog timeout / user cancel / network error）
//   - HTTP 状态码检查
//
// 参数：
//   - kind: "SSE" 或 "Stream"，用于日志
//   - wd: 外部看门狗（可为 nil）
//   - wdTimeout: 看门狗超时（wd 为 nil 且此值 > 0 时自动创建）
//   - requireOK: 是否要求状态码严格为 200（SSE=true, Stream=false 则允许 2xx）
//   - onError: 连接失败时的回调（可为 nil）
//
// 调用方负责在读取完成后调用 resp.Body.Close() 和（如果 wdOwned）wd.Stop(true)。
func (r *Request) streamConnect(
	kind string,
	wd *watchdog.Watchdog,
	wdTimeout time.Duration,
	requireOK bool,
	onError func(error),
) (*streamConnResult, error) {
	origCtx := r.ctx

	// --- 看门狗管理 ---
	var wdOwned bool
	if wd == nil && wdTimeout > 0 {
		wd = watchdog.NewWithName(origCtx, wdTimeout, kind+"-watchdog")
		wdOwned = true
	} else if wd == nil && wdTimeout <= 0 {
		// 防挂起保护：没有任何看门狗/超时、且原始 context 自身也没有 deadline 时，
		// 创建一个默认看门狗，避免 DoSSE/DoStream 在对端连上后长期不发数据的情况下无限挂起（DoS）。
		// 读取过程中每收到数据都会 Feed，因此正常的持续数据流不会触发；
		// 若调用方显式设置了 WatchdogTimeout / Watchdog 或 context deadline，本默认值不生效。
		if _, hasDeadline := origCtx.Deadline(); !hasDeadline {
			wd = watchdog.NewWithName(origCtx, defaultStreamWatchdogTimeout, kind+"-watchdog")
			wdOwned = true
		}
	}

	// 关键：使用看门狗的 context 作为 HTTP 请求的 context。
	if wd != nil {
		r.ctx = wd.Context()
	}

	// --- 构建请求 ---
	req, err := r.buildHTTPRequest()
	if err != nil {
		r.ctx = origCtx
		if wdOwned {
			wd.Stop(true)
		}
		return nil, errs.Wrapf(SanitizeError(err), "failed to build %s request", kind)
	}

	// Only used for logs/errors: never expose credentials (query tokens,
	// /bot<token> path segments).
	reqURL := SanitizeURL(req.URL.String())

	// --- 发送请求（使用零超时客户端）---
	start := time.Now()
	streamClient := r.client.newStreamClient()

	log.Logger.Debugw(kind+" connecting", "method", r.method, "url", reqURL)

	resp, err := streamClient.Do(req)
	if err != nil {
		err = SanitizeError(err)
		r.ctx = origCtx
		if wdOwned {
			wd.Stop(true)
		}

		// 看门狗可能在连接建立阶段就超时了
		if wd != nil && wd.TimedOut() {
			log.Logger.Warnw(kind+" ended (watchdog timeout during connection)",
				"url", reqURL, "elapsed", time.Since(start))
			return nil, &WatchdogTimeoutError{
				URL:          reqURL,
				Elapsed:      time.Since(start),
				WatchdogName: wd.Name(),
			}
		}
		// 调用方上下文已取消或超时（保留 DeadlineExceeded 与 Canceled 的原始区分）
		if ctxErr := origCtx.Err(); ctxErr != nil {
			log.Logger.Debugw(kind+" ended (caller context done during connection)",
				"url", reqURL, "err", ctxErr)
			return nil, ctxErr
		}
		log.Logger.Warnw(kind+" connection failed",
			"method", r.method, "url", reqURL, "err", err, "elapsed", time.Since(start))
		if onError != nil {
			onError(err)
		}
		return nil, errs.Wrapf(err, "%s connection failed", strings.ToLower(kind))
	}

	// --- 状态码检查 ---
	statusOK := requireOK && resp.StatusCode == http.StatusOK ||
		!requireOK && resp.StatusCode >= 200 && resp.StatusCode < 300
	if !statusOK {
		body := readErrorBody(resp)
		_ = resp.Body.Close()
		r.ctx = origCtx
		if wdOwned {
			wd.Stop(true)
		}
		log.Logger.Warnw(kind+" unexpected status",
			"method", r.method, "url", reqURL,
			"status", resp.StatusCode, "elapsed", time.Since(start))
		return nil, &StreamHTTPError{
			StatusCode: resp.StatusCode,
			Body:       body,
			Headers:    resp.Header,
			URL:        reqURL,
		}
	}

	log.Logger.Debugw(kind+" connected",
		"method", r.method, "url", reqURL,
		"status", resp.StatusCode, "elapsed", time.Since(start))

	return &streamConnResult{
		resp:    resp,
		reqURL:  reqURL,
		wd:      wd,
		wdOwned: wdOwned,
		origCtx: origCtx,
		start:   start,
	}, nil
}

// defaultStreamWatchdogTimeout 是流式连接在"无任何其他超时保护"时的看门狗超时安全网。
// 仅当调用方未设置 Watchdog/WatchdogTimeout 且原始 context 无 deadline 时生效，
// 用于防止对端连上后长期不发数据导致 DoSSE/DoStream 无限挂起（DoS）。
// 读取过程中每收到数据都会 Feed 看门狗，因此正常的持续数据流不会触发。
const defaultStreamWatchdogTimeout = 5 * time.Minute

// newStreamClient 创建一个零超时的 HTTP 客户端副本（用于流式长连接）。
func (c *Client) newStreamClient() *http.Client {
	sc := &http.Client{}
	if c.httpClient != nil {
		*sc = *c.httpClient
	}
	sc.Timeout = 0
	return sc
}

// readErrorBody 读取错误响应体（限制大小），用于解析 API 错误。
func readErrorBody(resp *http.Response) []byte {
	body, err := io.ReadAll(io.LimitReader(resp.Body, streamErrorBodyLimit))
	if err != nil {
		log.Logger.Warnw("failed to read stream error body", "url", SanitizeURL(resp.Request.URL.String()), "err", err)
		return nil
	}
	return body
}

// classifyStreamError 在流读取遇到错误时，判断具体原因。
//
// 返回值：
//   - nil: 正常结束（EOF）
//   - origCtx.Err(): 调用方 context 已结束（Canceled 与 DeadlineExceeded 必须分开）
//   - *WatchdogTimeoutError: 看门狗超时
//   - 其他 error: 读取错误
func classifyStreamError(
	err error,
	origCtx context.Context,
	wd *watchdog.Watchdog,
	reqURL string,
	start time.Time,
	itemsReceived, bytesReceived int,
	kind string,
) error {
	// EOF → 正常结束
	if err == nil {
		log.Logger.Debugw(kind+" stream ended normally",
			"url", reqURL, "items", itemsReceived, "bytes", bytesReceived,
			"elapsed", time.Since(start))
		return nil
	}

	// 调用方 context 已结束。交还原错误，不要一律折成 context.Canceled。
	//
	// 审查超时是 DeadlineExceeded。各 LLM 适配器用
	// `streamErr != context.Canceled` 决定要不要发 ErrorPart：折成 Canceled
	// 会被当成用户主动停止，半截输出再配一个 FinishReasonStop 送出去。
	// 审查文本里若含「全部通过」，heuristic 会把这次截止判成通过。
	if err := origCtx.Err(); err != nil {
		log.Logger.Debugw(kind+" stream ended (caller context done)",
			"url", reqURL, "items", itemsReceived, "bytes", bytesReceived, "err", err)
		return err
	}

	// 看门狗超时
	if wd != nil && wd.TimedOut() {
		log.Logger.Warnw(kind+" stream ended (watchdog timeout)",
			"url", reqURL, "items", itemsReceived,
			"bytes", bytesReceived, "elapsed", time.Since(start))
		return &WatchdogTimeoutError{
			URL:           reqURL,
			ItemsReceived: itemsReceived,
			BytesReceived: bytesReceived,
			Elapsed:       time.Since(start),
			WatchdogName:  wd.Name(),
		}
	}

	// 其他读取错误
	log.Logger.Warnw(kind+" stream read error",
		"url", reqURL, "err", err, "items", itemsReceived, "bytes", bytesReceived)
	return errs.Wrap(err, kind+" stream read error")
}
