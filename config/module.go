package config

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/util/errs"
	"go.uber.org/fx"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// ============================================================================
// fx Module — config 依赖注入
// ============================================================================

// ConfigParams 是创建 Store 所需的依赖。
type ConfigParams struct {
	fx.In

	DB     *gorm.DB `optional:"true"`
	Logger *zap.SugaredLogger
}

// Module 是 config 的 fx 模块。
//
// 使用方式：
//
//	app := fx.New(
//	    config.Module,
//	    // ...其他模块
//	)
//
// 配置加载顺序（在 OnStart 钩子中执行）：
//  1. 创建 Store，加载 .env 文件（默认 ".env"，可通过 ENV CONFIG_FILE 覆盖）
//  2. AutoMigrate 配置表
//  3. 从数据库加载缓存
var Module = fx.Module("config",
	fx.Provide(NewStoreFromParams),
	fx.Invoke(registerConfigLifecycle),
)

// NewStoreFromParams 是 fx 可注入的 Store 构造函数。
func NewStoreFromParams(p ConfigParams) (*Store, error) {
	store := NewStore(p.DB)

	// .env 文件路径：优先环境变量 CONFIG_FILE，默认 ".env"
	envFile := ".env"
	if v, ok := os.LookupEnv("CONFIG_FILE"); ok && v != "" {
		envFile = v
	}

	if err := store.LoadEnvFile(envFile); err != nil {
		p.Logger.Warnw("config: failed to load .env file",
			"path", envFile, "err", err)
	} else {
		p.Logger.Debugw("config: loaded .env file", "path", envFile)
	}

	return store, nil
}

// registerConfigLifecycle 绑定 Store 的启动生命周期。
func registerConfigLifecycle(lc fx.Lifecycle, store *Store, logger *zap.SugaredLogger) {
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			if err := store.Migrate(); err != nil {
				return errs.Wrap(err, "config: migrate")
			}
			if err := store.Reload(ctx); err != nil {
				logger.Warnw("config: failed to load from database", "err", err)
			}
			logger.Infow("config store initialized")

			// 全局出口代理：若配置了 system.proxy，则写入 HTTP_PROXY/HTTPS_PROXY
			// 环境变量，使主机侧所有使用默认 Transport 的 HTTP 客户端（LLM、channel 等）
			// 统一走部署侧代理。NO_PROXY 默认放行本地地址，避免自环请求被代理拦截。
			// 须在配置加载完成后、发起任何出站请求前执行一次。
			applyGlobalProxy(store, logger, false)
			if lvl := store.GetString(KeyLogLevel, ""); lvl != "" {
				if err := applyLogLevel(lvl); err != nil {
					logger.Warnw("config: apply log.level failed", "value", lvl, "err", err)
				}
			}
			store.OnChange(func(key, _, newVal string) {
				switch key {
				case KeySystemProxy:
					applyGlobalProxy(store, logger, true)
				case KeyLogLevel:
					if err := applyLogLevel(newVal); err != nil {
						logger.Warnw("config: apply log.level failed", "value", newVal, "err", err)
					} else {
						logger.Infow("config: log.level applied", "log_level", newVal)
					}
				}
			})
			return nil
		},
		OnStop: func(ctx context.Context) error {
			return nil
		},
	})
}

// GlobalProxy 返回生效的全局出口代理 URL。
// 优先取数据库配置 system.proxy；若为空则回退到同名环境变量 SYSTEM_PROXY
// （EnvKeyToConfigKey("SYSTEM_PROXY") == "system.proxy"），兼容 .env 直接注入。
// 两者皆空时返回 ""（表示直连）。
func GlobalProxy(store *Store) string {
	if p := store.GetString(KeySystemProxy, ""); p != "" {
		return p
	}
	return os.Getenv(ConfigKeyToEnvKey(KeySystemProxy))
}

func applyGlobalProxy(store *Store, logger *zap.SugaredLogger, allowClear bool) {
	proxy := GlobalProxy(store)
	if proxy == "" {
		if allowClear {
			_ = os.Unsetenv("HTTP_PROXY")
			_ = os.Unsetenv("HTTPS_PROXY")
			_ = os.Unsetenv("http_proxy")
			_ = os.Unsetenv("https_proxy")
			logger.Infow("global proxy disabled (host side)")
		}
		return
	}
	_ = os.Setenv("HTTP_PROXY", proxy)
	_ = os.Setenv("HTTPS_PROXY", proxy)
	_ = os.Setenv("http_proxy", proxy)
	_ = os.Setenv("https_proxy", proxy)
	if os.Getenv("NO_PROXY") == "" {
		_ = os.Setenv("NO_PROXY", "localhost,127.0.0.1")
		_ = os.Setenv("no_proxy", "localhost,127.0.0.1")
	}
	logger.Infow("global proxy enabled (host side)", "proxy", proxy)
}

// applyLogLevel 由 log 包注入，避免 config → util/log 循环依赖。
// 未注入时 log.level 热更新被忽略（启动时仍从环境变量读取）。
var applyLogLevel = func(string) error { return nil }

// SetLogLevelApplier 注册 log.level 热更新回调（cmd 启动时注入）。
func SetLogLevelApplier(fn func(string) error) {
	if fn != nil {
		applyLogLevel = fn
	}
}

// ============================================================================
// Builder — 帮助其他模块从 Store 构建 typed 配置对象
// ============================================================================

// Builder 提供从 Store 构建 typed 配置对象的便捷方法。
type Builder struct {
	store  *Store
	logger *zap.SugaredLogger
}

// NewBuilder 创建配置构建器。
func NewBuilder(store *Store, logger *zap.SugaredLogger) *Builder {
	return &Builder{store: store, logger: logger}
}

// Store 返回底层 Store。
func (b *Builder) Store() *Store { return b.store }

// --- LLM 配置 ---

// OmitSamplingParam 表示模型配置里的 temperature / top_p 不要写入上游请求。
// 只能是恰好 -1。0 仍表示未设置，空温度仍默认 0.7。
const OmitSamplingParam = -1

// ModelDef 描述一个命名的 LLM 模型配置。
// 在数据库中存储为单行 JSON：键 llm.<id>，值为此结构体的 JSON。
// 由上层模块（如 bot）负责转换为具体的 llm.Provider 实例。
type ModelDef struct {
	// Provider 后端类型：openai|anthropic|google|grok|bigmodel。
	Provider string `json:"provider"`

	// Model 模型名称（如 gpt-4o、claude-sonnet-4-20250514）。
	Model string `json:"model"`

	// APIKey API 密钥。
	APIKey string `json:"api_key"`

	// BaseURL 自定义 API 地址（可选）。
	BaseURL string `json:"base_url,omitempty"`

	// ChatPath Chat Completions 端点路径（可选）。
	// 仅对 OpenAI 兼容的 Chat 模式供应商有意义（如 bigmodel）。
	// 默认为 /v1/chat/completions。Responses 协议留空。
	ChatPath string `json:"chat_path,omitempty"`

	// APIStyle 选择真实上游协议：chat（Chat Completions）或 responses。
	// 空值与 chat 相同。不会把 responses 静默改写成 chat。
	APIStyle string `json:"api_style,omitempty"`

	// TokenParamStyle 选择 Chat Completions 的输出上限字段：
	// auto、max_tokens、max_completion_tokens。空值与 auto 相同：
	// 官方 API 主机用 max_completion_tokens，其它地址用 max_tokens。
	// Responses 协议不使用该字段。
	TokenParamStyle string `json:"token_param_style,omitempty"`

	// ProviderID 是 provider.* 配置键去掉前缀后的 id，供热更新定位依赖。
	ProviderID string `json:"-"`

	// Temperature 采样温度（默认 0.7，nil 表示使用默认值，0 表示确定性输出）。
	// 跟随模型配置（provider.<x>.models[].temperature），不归 bot/全局管。
	Temperature *float64 `json:"temperature,omitempty"`

	// TopP 核采样参数（nucleus sampling）。
	// nil 表示不设置，由 Provider 使用其默认 top_p；>0 时覆盖。
	// 属于模型的采样能力，跟随模型配置（provider.<x>.models[].topP），不归 bot/全局管。
	TopP *float64 `json:"top_p,omitempty"`

	// MaxTokens 最大输出 token 数（默认 4096）。
	// 跟随模型配置（provider.<x>.models[].maxTokens），不归 bot/全局管。
	MaxTokens int `json:"max_tokens,omitempty"`

	// ContextLength 模型上下文窗口大小（token 数），如 GLM-5.2=1M。
	// 用于记忆窗口/上下文预算计算，跟随模型配置（provider.<x>.models[].contextLength），
	// 不归全局 memorywindow.* 管。为 0 时回退到全局 memorywindow.max_context_tokens。
	ContextLength int `json:"context_length,omitempty"`

	// Multimodal 标记此模型是否支持多模态输入（图片/音频/视频）。
	// 为 true 时，MultimodalStage 不会对此 bot 的消息做辅助转写。
	Multimodal bool `json:"multimodal,omitempty"`

	// Reasoning 模型在 provider 配置里勾选了「推理 (reasoning)」能力
	// （models[].capabilities 含 "reasoning"）。内部调用策略据此判断可以发送
	// reasoning_effort（见 llm.InternalPolicy）。
	Reasoning bool `json:"reasoning,omitempty"`

	// ========================================================================
	// 计费单价（token↔金钱换算表，跟随「模型」）。
	// 缺省 0 = 该模型不参与金钱额度计算（不计费、不限额）。
	// 货币统一跟随 Currency（默认 CNY）。
	// ========================================================================

	// PriceInputPer1M 每 1M 输入 token 单价。
	PriceInputPer1M float64 `json:"price_input_per_1m,omitempty"`
	// PriceOutputPer1M 每 1M 输出 token 单价。
	PriceOutputPer1M float64 `json:"price_output_per_1m,omitempty"`
	// PriceCacheReadPer1M 每 1M 缓存读 token 单价（命中提示缓存的 input）。
	PriceCacheReadPer1M float64 `json:"price_cache_read_per_1m,omitempty"`
	// Currency 货币代码（如 CNY、USD），默认 CNY。
	Currency string `json:"currency,omitempty"`
}

// GetLLMModel 从 provider 系统查找 LLM 模型配置。
// 模型由 provider.* 配置定义，每个 provider 包含一个 models 列表。
// 未找到，或同一个模型 ID 同时出现在多个已启用服务商上时，返回 false。
// 重复绑定时不要随机挑一个；调用方用 ResolveLLMModel 拿明确错误。
func (b *Builder) GetLLMModel(llmID string) (ModelDef, bool) {
	md, err := b.ResolveLLMModel(llmID)
	if err != nil {
		return ModelDef{}, false
	}
	return md, true
}

// ResolveLLMModel 按模型 ID 解析唯一的已启用服务商绑定。
// 空 ID、未启用、找不到、或两个及以上已启用服务商声明了同一 ID 都是错误。
func (b *Builder) ResolveLLMModel(modelID string) (ModelDef, error) {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return ModelDef{}, fmt.Errorf("model id is empty")
	}
	return b.resolveProviderModel(modelID)
}

// resolveProviderModel 扫描所有 provider.* 配置，从中查找指定模型 ID。
// 键按字典序扫描，重复绑定时错误信息稳定。
func (b *Builder) resolveProviderModel(modelID string) (ModelDef, error) {
	rawProviders := b.store.GetByPrefix("provider.")
	keys := make([]string, 0, len(rawProviders))
	for k, raw := range rawProviders {
		if raw != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var found []ModelDef
	var owners []string
	for _, pid := range keys {
		raw := rawProviders[pid]
		def, ok := b.modelDefFromProvider(pid, raw, modelID)
		if !ok {
			continue
		}
		found = append(found, def)
		owners = append(owners, pid)
	}
	switch len(found) {
	case 0:
		return ModelDef{}, fmt.Errorf("model %q is not configured on an enabled provider", modelID)
	case 1:
		return found[0], nil
	default:
		return ModelDef{}, fmt.Errorf("model %q is enabled on multiple providers: %s", modelID, strings.Join(owners, ", "))
	}
}

func (b *Builder) modelDefFromProvider(providerID, raw, modelID string) (ModelDef, bool) {
	if raw == "" {
		return ModelDef{}, false
	}
	var prov struct {
		Enabled         bool   `json:"enabled"`
		ClientType      string `json:"clientType"`
		BaseURL         string `json:"baseUrl"`
		APIKey          string `json:"apiKey"`
		TokenParamStyle string `json:"tokenParamStyle"`
		Models          []struct {
			ID            string   `json:"id"`
			Name          string   `json:"name"`
			ContextLength int      `json:"contextLength"`
			Multimodal    bool     `json:"multimodal"`
			Temperature   float64  `json:"temperature"`
			TopP          float64  `json:"topP"`
			MaxTokens     int      `json:"maxTokens"`
			Capabilities  []string `json:"capabilities"`
			// 计费单价（token↔金钱换算表）
			PriceInputPer1M     float64 `json:"priceInputPer1M"`
			PriceOutputPer1M    float64 `json:"priceOutputPer1M"`
			PriceCacheReadPer1M float64 `json:"priceCacheReadPer1M"`
			Currency            string  `json:"currency"`
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(raw), &prov); err != nil || !prov.Enabled {
		return ModelDef{}, false
	}
	for _, m := range prov.Models {
		if m.ID == modelID {
			preset := lookupModelPreset(m.ID)

			// 温度：-1 = 请求中不发送；显式正值 > 预设 > 默认 0.7。
			// 0 仍表示未设置。其它负数由 API 拒绝，不会进到这里。
			temp := 0.7
			if m.Temperature == OmitSamplingParam {
				temp = OmitSamplingParam
			} else if m.Temperature > 0 {
				temp = m.Temperature
			} else if preset != nil {
				temp = preset.Temperature
			}

			// max_tokens：provider 显式值 > 模型官方推荐预设 > 全局默认 4096。
			mt := m.MaxTokens
			if mt == 0 && preset != nil {
				mt = preset.MaxTokens
			}
			if mt == 0 {
				mt = 4096
			}

			// top_p：-1 = 不发送；显式正值 > 预设 > nil（不发送）。0 仍表示未设置。
			var topP *float64
			if m.TopP == OmitSamplingParam {
				omit := float64(OmitSamplingParam)
				topP = &omit
			} else if m.TopP > 0 {
				topP = &m.TopP
			} else if preset != nil {
				topP = &preset.TopP
			}

			// context_length：provider 显式值 > 模型官方推荐预设 > 0（交由全局 memorywindow 兜底）。
			ctx := m.ContextLength
			if ctx == 0 && preset != nil {
				ctx = preset.ContextLength
			}

			// 计费单价：provider 显式值 > 官方单价预设 > 0。
			pin, pout, pcache, pcur := resolveModelPrice(m.ID, m.PriceInputPer1M, m.PriceOutputPer1M, m.PriceCacheReadPer1M, m.Currency)
			style, chatPath := bindAPIStyle(prov.ClientType, prov.BaseURL)

			return fillModelDefaults(ModelDef{
				Provider:        mapClientType(prov.ClientType),
				ProviderID:      providerID,
				Model:           m.ID,
				APIKey:          prov.APIKey,
				BaseURL:         prov.BaseURL,
				ChatPath:        chatPath,
				APIStyle:        style,
				TokenParamStyle: prov.TokenParamStyle,
				Temperature:     &temp,
				TopP:            topP,
				MaxTokens:       mt,
				ContextLength:   ctx,
				Multimodal:      m.Multimodal,
				Reasoning:       hasCapability(m.Capabilities, "reasoning"),
				// 计费单价（换算表）：provider 显式值 > 官方单价预设 > 0（不计入金钱额度）。
				// 官方预设兜底很关键：provider 里漏填单价时，成本墙会因拿不到价格而
				// 直接放行（不计费也不限额），金钱额度形同虚设。
				PriceInputPer1M:     pin,
				PriceOutputPer1M:    pout,
				PriceCacheReadPer1M: pcache,
				Currency:            pcur,
			}), true
		}
	}
	return ModelDef{}, false
}

// bindAPIStyle 把界面上的客户端类型落到真实协议。
// OpenAI Responses 保持 responses，不会改写成 Chat Completions。
func bindAPIStyle(clientType, baseURL string) (style, chatPath string) {
	if strings.EqualFold(strings.TrimSpace(clientType), "OpenAI Responses") {
		return "responses", ""
	}
	return "chat", resolveChatPath(clientType, baseURL)
}

// hasCapability reports whether caps contains c (case-insensitive).
func hasCapability(caps []string, c string) bool {
	for _, x := range caps {
		if strings.EqualFold(strings.TrimSpace(x), c) {
			return true
		}
	}
	return false
}

// PriceResolver 返回一个 llm.ModelPriceResolver，按模型 ID 解析单价
// （token↔金钱换算表的一行）。查不到或单价全为 0 时返回 ok=false。
// stats 记录器与 CostRecordingProvider 共用此解析器。
func (b *Builder) PriceResolver() llm.ModelPriceResolver {
	return func(modelID string) (llm.ModelPrice, bool) {
		md, err := b.resolveProviderModel(modelID)
		if err != nil {
			return llm.ModelPrice{}, false
		}
		return llm.ModelPrice{
			InputPer1M:     md.PriceInputPer1M,
			OutputPer1M:    md.PriceOutputPer1M,
			CacheReadPer1M: md.PriceCacheReadPer1M,
			Currency:       md.Currency,
		}, md.PriceInputPer1M > 0 || md.PriceOutputPer1M > 0 || md.PriceCacheReadPer1M > 0
	}
}

// ModelPriceEntry 是 token↔金钱换算表的一行（单个模型的单价）。
type ModelPriceEntry struct {
	ProviderID          string  `json:"providerId"`
	ProviderName        string  `json:"providerName"`
	ModelID             string  `json:"modelId"`
	ModelName           string  `json:"modelName"`
	PriceInputPer1M     float64 `json:"priceInputPer1M"`
	PriceOutputPer1M    float64 `json:"priceOutputPer1M"`
	PriceCacheReadPer1M float64 `json:"priceCacheReadPer1M"`
	Currency            string  `json:"currency"`
	// PriceSource 标明单价来源：config=provider 显式配置、preset=官方预设兜底、
	// none=无任何单价（该模型不计入金钱额度）。
	PriceSource string `json:"priceSource"`
}

// ModelsWithoutPrice 返回所有已启用 provider 下「拿不到有效单价」的模型 ID。
//
// 这些模型的花费既不计入 stats 的 cost_* 列，也不受金钱额度约束（HasPrice=false
// → 不计费也不限额）。属于**静默失效**，启动时必须打点，否则「额度配了却拦不住」
// 没有任何日志可查。
func (b *Builder) ModelsWithoutPrice() []string {
	resolve := b.PriceResolver()
	var out []string
	for _, e := range b.ModelPriceTable() {
		if p, ok := resolve(e.ModelID); !ok || !p.HasPrice() {
			out = append(out, e.ModelID)
		}
	}
	return out
}

// ModelPriceTable 返回所有已启用 provider 下全部模型的单价表（换算表）。
// 用于计费看板与 /api/billing/models。
func (b *Builder) ModelPriceTable() []ModelPriceEntry {
	rawProviders := b.store.GetByPrefix("provider.")
	out := make([]ModelPriceEntry, 0, len(rawProviders)*4)
	for pid, raw := range rawProviders {
		if raw == "" {
			continue
		}
		var prov struct {
			Name    string `json:"name"`
			Enabled bool   `json:"enabled"`
			Models  []struct {
				ID                  string  `json:"id"`
				Name                string  `json:"name"`
				PriceInputPer1M     float64 `json:"priceInputPer1M"`
				PriceOutputPer1M    float64 `json:"priceOutputPer1M"`
				PriceCacheReadPer1M float64 `json:"priceCacheReadPer1M"`
				Currency            string  `json:"currency"`
			} `json:"models"`
		}
		if err := json.Unmarshal([]byte(raw), &prov); err != nil || !prov.Enabled {
			continue
		}
		for _, m := range prov.Models {
			// 必须展示**生效单价**（含官方预设兜底），而不是 provider 里的原始值。
			// 否则看板会显示「单价 0 / 不计费」，而成本墙其实按预设在扣费——
			// 显示与拦截口径不一致，排查时会被彻底误导。
			in, outp, cache, cur := resolveModelPrice(m.ID, m.PriceInputPer1M, m.PriceOutputPer1M, m.PriceCacheReadPer1M, m.Currency)
			// 标明单价来源，便于判断「为什么是这个价」以及是否需要人工校正。
			src := "preset"
			if m.PriceInputPer1M > 0 || m.PriceOutputPer1M > 0 || m.PriceCacheReadPer1M > 0 {
				src = "config"
			} else if in == 0 && outp == 0 && cache == 0 {
				src = "none"
			}
			out = append(out, ModelPriceEntry{
				ProviderID:          pid,
				ProviderName:        prov.Name,
				ModelID:             m.ID,
				ModelName:           m.Name,
				PriceInputPer1M:     in,
				PriceOutputPer1M:    outp,
				PriceCacheReadPer1M: cache,
				Currency:            cur,
				PriceSource:         src,
			})
		}
	}
	return out
}

// mapClientType 将前端 Provider 的 clientType 映射为 llm.Provider 工厂所需的 provider 字符串。
func mapClientType(clientType string) string {
	switch strings.ToLower(clientType) {
	case "openai compatible", "openai":
		return "openai"
	case "anthropic compatible", "anthropic":
		return "anthropic"
	case "google", "gemini":
		return "google"
	case "grok":
		return "grok"
	default:
		return "openai"
	}
}

// resolveChatPath 根据 provider 类型和 baseUrl 推断对应的 chat API 路径。
//
// 注意：baseURL 可能已经包含版本段（如智谱 GLM 的
// "https://open.bigmodel.cn/api/coding/paas/v4"），此时若再拼 "/v4/..." 会
// 导致路径重复（.../v4/v4/chat/completions → 404）。因此当 baseURL 已含
// 版本段时只返回相对路径 "/chat/completions"。
func resolveChatPath(clientType, baseURL string) string {
	switch strings.ToLower(clientType) {
	case "anthropic compatible", "anthropic":
		return "/v1/messages"
	case "google", "gemini":
		return ""
	default: // OpenAI Compatible
		// baseURL 已自带版本段（/v1、/v4 等）时不再重复前缀
		if hasVersionSegment(baseURL) {
			return "/chat/completions"
		}
		if strings.Contains(baseURL, "bigmodel") {
			return "/v4/chat/completions"
		}
		return "/v1/chat/completions"
	}
}

// hasVersionSegment 判断 baseURL 是否已包含 /vN 形式的版本段。
func hasVersionSegment(baseURL string) bool {
	for _, seg := range []string{"/v1", "/v2", "/v3", "/v4", "/v5"} {
		if strings.Contains(baseURL, seg) {
			return true
		}
	}
	return false
}

// fillModelDefaults 填充 ModelDef 的默认值。
func fillModelDefaults(def ModelDef) ModelDef {
	if def.Temperature == nil {
		def.Temperature = float64Ptr(0.7)
	}
	if def.MaxTokens == 0 {
		def.MaxTokens = 8192
	}
	if def.Currency == "" {
		def.Currency = "CNY"
	}
	return def
}

// float64Ptr 返回 float64 的指针（用于 Temperature 默认值）。
func float64Ptr(v float64) *float64 {
	return &v
}

// ============================================================================
// 模型官方推荐数值配置（预设）
// ============================================================================
// ModelPreset 记录某类模型的官方推荐数值配置（temperature / top_p / max_tokens / 上下文窗口）。
// 当 provider.* 模型配置未显式给出对应字段时，回退到此处的推荐值，
// 实现「用户/Provider 未设置时读取模型预设」的需求。
//
// 数据来源（截至 2026-10）：
//   - 智谱 GLM：docs.z.ai / docs.bigmodel.cn
//   - 百度文心 ERNIE：cloud.baidu.com 文心千帆模型文档
//   - 腾讯混元 Hunyuan：cloud.tencent.com 混元文档
//   - Moonshot / Kimi：platform.kimi.ai（models-overview / K3.1 Pro quickstart）
//   - 阿里通义千问 Qwen：help.aliyun.com 百炼模型文档
//   - DeepSeek：api-docs.deepseek.com
//   - xAI Grok：docs.x.ai（grok-4.7 / pricing / text best practices）
//   - 字节豆包 Doubao：volcengine.com / BytePlus 文档
type ModelPreset struct {
	Temperature   float64 // 采样温度官方推荐值
	TopP          float64 // 核采样 top_p 官方推荐值
	MaxTokens     int     // 未显式设置时的默认最大输出 token 数
	ContextLength int     // 模型上下文窗口（token），用于记忆预算
}

// modelPresetRules 按「最具体在前」的顺序对模型名做前缀匹配，命中即返回。
// 因此更具体的型号（如 glm-4.5）必须排在更宽泛的家族前缀（如 glm-4）之前。
var modelPresetRules = []struct {
	prefixes []string
	preset   ModelPreset
}{
	// ---- 智谱 GLM ----
	// GLM-5 全系：temp 1.0 / top_p 0.95 / 输出 128K(默认 64K) / 上下文 1M。
	// GLM-5.3-Flash / FlashX 共用本采样预设（官方推荐与 GLM-5.3 一致：
	// 默认 max_tokens 65536，架构上限 131072）。不要把默认值抬到上限。
	{[]string{"glm-5", "glm-z1"}, ModelPreset{Temperature: 1.0, TopP: 0.95, MaxTokens: 65536, ContextLength: 1_000_000}},
	// GLM-4.7 / 4.6：与 5 系同推荐（temp 1.0 / top_p 0.95 / 输出 128K）
	{[]string{"glm-4.7", "glm-4.6"}, ModelPreset{Temperature: 1.0, TopP: 0.95, MaxTokens: 65536, ContextLength: 200_000}},
	// GLM-4.5 全系（含 Air/Flash）：temp 0.6 / top_p 0.95 / 输出 96K
	{[]string{"glm-4.5"}, ModelPreset{Temperature: 0.6, TopP: 0.95, MaxTokens: 8192, ContextLength: 200_000}},
	// GLM-4 全系：temp 0.75 / top_p 0.9
	{[]string{"glm-4"}, ModelPreset{Temperature: 0.75, TopP: 0.9, MaxTokens: 4096, ContextLength: 128_000}},

	// ---- 百度文心 ERNIE ----
	// ERNIE 4.5-Turbo-VL / 4.5-VL：temp 0.2 / top_p 0.8（视觉版更确定）
	{[]string{"ernie-4.5-turbo-vl", "ernie-4.5-vl"}, ModelPreset{Temperature: 0.2, TopP: 0.8, MaxTokens: 12288, ContextLength: 128_000}},
	// ERNIE 5.0 / 4.5（非VL）/ 4.0 / 3.5：temp 0.8 / top_p 1.0（文心千帆旗舰默认）
	{[]string{"ernie-5", "ernie-4.5", "ernie-4.0", "ernie-3.5"}, ModelPreset{Temperature: 0.8, TopP: 1.0, MaxTokens: 4096, ContextLength: 128_000}},
	// 其余 ERNIE 系列兜底
	{[]string{"ernie"}, ModelPreset{Temperature: 0.8, TopP: 1.0, MaxTokens: 2048, ContextLength: 128_000}},

	// ---- 腾讯混元 Hunyuan ----
	{[]string{"hunyuan"}, ModelPreset{Temperature: 1.0, TopP: 1.0, MaxTokens: 4096, ContextLength: 128_000}},

	// ---- Moonshot / Kimi ----
	// K3.1（kimi-k3.1-pro / -highspeed）必须排在 kimi-k3 之前，否则前缀 kimi-k3 会先命中。
	// 采样与 K3 相同且被 API 固定为 temp 1.0 / top_p 0.95；上下文 1M。
	// max_completion_tokens 官方默认 131072（可设至 1048576），不用 K3 行里更旧的 32K。
	{[]string{"kimi-k3.1"}, ModelPreset{Temperature: 1.0, TopP: 0.95, MaxTokens: 131072, ContextLength: 1_000_000}},
	{[]string{"kimi-k3"}, ModelPreset{Temperature: 1.0, TopP: 0.95, MaxTokens: 32768, ContextLength: 1_000_000}},
	{[]string{"kimi-k2.7"}, ModelPreset{Temperature: 1.0, TopP: 0.95, MaxTokens: 32768, ContextLength: 256_000}},
	{[]string{"kimi-k2.6"}, ModelPreset{Temperature: 0.6, TopP: 0.95, MaxTokens: 32768, ContextLength: 256_000}},
	{[]string{"kimi-k2.5", "kimi-k2"}, ModelPreset{Temperature: 1.0, TopP: 0.95, MaxTokens: 32768, ContextLength: 256_000}},
	{[]string{"moonshot-v1"}, ModelPreset{Temperature: 0.0, TopP: 1.0, MaxTokens: 4096, ContextLength: 8192}},
	// Kimi / Moonshot 其余兜底
	{[]string{"kimi", "moonshot"}, ModelPreset{Temperature: 1.0, TopP: 0.95, MaxTokens: 32768, ContextLength: 256_000}},

	// ---- 阿里通义千问 Qwen ----
	{[]string{"qwen3.5-omni-realtime"}, ModelPreset{Temperature: 0.7, TopP: 0.8, MaxTokens: 2048, ContextLength: 32_000}},
	{[]string{"qwen3-omni-flash-realtime"}, ModelPreset{Temperature: 0.9, TopP: 1.0, MaxTokens: 2048, ContextLength: 32_000}},
	{[]string{"qwen-omni-turbo-realtime"}, ModelPreset{Temperature: 1.0, TopP: 0.01, MaxTokens: 2048, ContextLength: 32_000}},
	{[]string{"qwen"}, ModelPreset{Temperature: 0.7, TopP: 0.8, MaxTokens: 4096, ContextLength: 128_000}},

	// ---- DeepSeek ----
	// V4 官方 id：deepseek-flash（V4.1-Flash）与 deepseek-v4-pro。上下文 1M，最大输出 384K。
	// 未显式设置时默认 64K。deepseek-v4-flash 是已退役别名，仍由 Flash 承接，须单独前缀，
	// 且两条都要排在通用 deepseek 之前。
	{[]string{"deepseek-v4-flash", "deepseek-flash"}, ModelPreset{Temperature: 1.0, TopP: 1.0, MaxTokens: 65536, ContextLength: 1_000_000}},
	{[]string{"deepseek-v4-pro"}, ModelPreset{Temperature: 1.0, TopP: 1.0, MaxTokens: 65536, ContextLength: 1_000_000}},
	{[]string{"deepseek"}, ModelPreset{Temperature: 1.0, TopP: 1.0, MaxTokens: 8192, ContextLength: 1_000_000}},

	// ---- xAI Grok ----
	// 采样取 docs.x.ai text best practices：temperature 0.7 / top_p 0.95
	// （偏离后质量下降；服务端还会把 temperature 钳到 ≤1、top_p 钳到模型默认 0.95）。
	// max_output_tokens 未设置时官方默认 128000。上下文：4.5/4.6/4.7 为 500k，4.3/4.20 为 1M，
	// grok-build-0.1 为 256k。更具体的前缀必须排在兜底 grok 之前。
	{[]string{"grok-4.3", "grok-4.20"}, ModelPreset{Temperature: 0.7, TopP: 0.95, MaxTokens: 128000, ContextLength: 1_000_000}},
	{[]string{"grok-4.7", "grok-4.6", "grok-4.5"}, ModelPreset{Temperature: 0.7, TopP: 0.95, MaxTokens: 128000, ContextLength: 500_000}},
	{[]string{"grok-build"}, ModelPreset{Temperature: 0.7, TopP: 0.95, MaxTokens: 128000, ContextLength: 256_000}},
	{[]string{"grok"}, ModelPreset{Temperature: 0.7, TopP: 0.95, MaxTokens: 128000, ContextLength: 500_000}},

	// ---- 字节豆包 Doubao（官方默认值在不同文档间有分歧，此处取 OpenAI 兼容层常见默认） ----
	{[]string{"doubao-seed-2.0"}, ModelPreset{Temperature: 1.0, TopP: 0.5, MaxTokens: 4096, ContextLength: 256_000}},
	{[]string{"doubao"}, ModelPreset{Temperature: 1.0, TopP: 0.7, MaxTokens: 4096, ContextLength: 256_000}},
}

// lookupModelPreset 根据模型名查找官方推荐配置，未命中返回 nil。
// 匹配按 modelPresetRules 顺序对模型名做大小写无关的前缀匹配。
func lookupModelPreset(model string) *ModelPreset {
	m := strings.ToLower(strings.TrimSpace(model))
	for i := range modelPresetRules {
		for _, p := range modelPresetRules[i].prefixes {
			if strings.HasPrefix(m, strings.ToLower(p)) {
				preset := modelPresetRules[i].preset
				return &preset
			}
		}
	}
	return nil
}

// GetModelPreset 导出给 API 层使用的官方推荐配置查询入口。
// 未命中（未知模型）返回 nil。
func GetModelPreset(model string) *ModelPreset {
	return lookupModelPreset(model)
}

// ============================================================================
// 模型官方单价预设（token↔金钱换算表兜底）
// ============================================================================
// ModelPricePreset 记录某类模型的官方单价（元 / 百万 tokens）。
//
// 为什么必须有这层兜底：CostRecordingProvider / stats 记录器在 priceFor 拿不到
// 有效单价时是「不计费、也不限额」（见 llm/cost_provider.go 与 stats/recorder.go），
// 也就是说 provider 配置里没填单价 == 金钱额度整条链路静默失效。单价属于易漏配的
// 字段，因此把官方价目表里已公开的型号固化在这里兜底。
//
// 优先级：provider 显式单价 > 此处官方预设 > 0（不计入金钱额度）。
//
// 数据来源：
//   - 智谱：docs.bigmodel.cn/cn/guide/start/pricing（2026-09-24，CNY）。
//     按输入/输出长度分档，此处统一取【低档】——thinkbot 绝大多数调用的输入
//     在 32K 以内、输出在 0.2K 以上；长上下文调用的实际花费会略高于本表估算，
//     即估算偏保守（少算），如需绝对兜住上限请改用高档数值。
//   - xAI：docs.x.ai/developers/pricing（2026-10-10，USD）。长上下文（≥200k）另有高档，
//     此处取 <200k 低档，与智谱「优先低档 / 偏保守」一致。
//   - DeepSeek：api-docs.deepseek.com/quick_start/pricing（2026-10，USD）。
//     高峰价约为空闲价的 2 倍，此处取高峰价（偏保守）。
//   - Kimi：platform.kimi.ai 公开标价（2026-10-24，USD，按上下文不分档）。
//     CacheRead 取缓存命中价；cache write 不在本表字段内，不计入。
//
// Currency 为空时 lookupModelPrice 回退 CNY，因此非人民币价目必须显式写币种。
type ModelPricePreset struct {
	InputPer1M     float64 // 输入单价（每百万 tokens）
	OutputPer1M    float64 // 输出单价
	CacheReadPer1M float64 // 缓存命中单价
	Currency       string  // 币种，默认 CNY
}

// modelPriceRules 按「最具体在前」的顺序对模型名做前缀匹配，命中即返回。
// 同族里存在免费 / 廉价变体（如 glm-5.3-flash、glm-4.7-flash），必须排在
// 更宽泛的家族前缀之前，否则会被旗舰价错误命中（Flash 只有旗舰的 1/10）。
var modelPriceRules = []struct {
	prefixes []string
	price    ModelPricePreset
}{
	// ---- 智谱 GLM 5 系 ----
	{[]string{"glm-5.3-flashx"}, ModelPricePreset{InputPer1M: 2, OutputPer1M: 7, CacheReadPer1M: 0.57}},
	{[]string{"glm-5.3-flash"}, ModelPricePreset{InputPer1M: 0.8, OutputPer1M: 2.8, CacheReadPer1M: 0.23}},
	{[]string{"glm-5.3"}, ModelPricePreset{InputPer1M: 8, OutputPer1M: 28, CacheReadPer1M: 2}},
	{[]string{"glm-5.2"}, ModelPricePreset{InputPer1M: 8, OutputPer1M: 28, CacheReadPer1M: 2}},
	{[]string{"glm-5.1"}, ModelPricePreset{InputPer1M: 6, OutputPer1M: 24, CacheReadPer1M: 1.3}},
	{[]string{"glm-5-turbo"}, ModelPricePreset{InputPer1M: 5, OutputPer1M: 22, CacheReadPer1M: 1.2}},
	{[]string{"glm-5"}, ModelPricePreset{InputPer1M: 4, OutputPer1M: 18, CacheReadPer1M: 1}},

	// ---- 智谱 GLM 4 系 ----
	// 4.5 / 4.6 / 4.7 同档（输入 [0,32K) 且输出 ≥0.2K）：3 / 14 / 0.6
	{[]string{"glm-4.7-flashx"}, ModelPricePreset{InputPer1M: 0.5, OutputPer1M: 3, CacheReadPer1M: 0.1}},
	{[]string{"glm-4.7-flash"}, ModelPricePreset{}}, // 官方免费，保持全 0 → 不计入金钱额度
	{[]string{"glm-4.7", "glm-4.6"}, ModelPricePreset{InputPer1M: 3, OutputPer1M: 14, CacheReadPer1M: 0.6}},
	{[]string{"glm-4.5-air"}, ModelPricePreset{InputPer1M: 0.8, OutputPer1M: 6, CacheReadPer1M: 0.16}},
	{[]string{"glm-4.5"}, ModelPricePreset{InputPer1M: 3, OutputPer1M: 14, CacheReadPer1M: 0.6}},
	// glm-4-plus / glm-4-air / glm-4-flash 等存量型号价差极大（5/5 ~ 免费），
	// 不做家族级兜底，避免给错价；未命中即不计入金钱额度。

	// ---- xAI Grok（USD / 1M tokens，<200k 低档）----
	// grok-4.20 覆盖 multi-agent / reasoning / non-reasoning 等同价变体。
	{[]string{"grok-4.7", "grok-4.6"}, ModelPricePreset{InputPer1M: 2, OutputPer1M: 6, CacheReadPer1M: 0.5, Currency: "USD"}},
	{[]string{"grok-4.5"}, ModelPricePreset{InputPer1M: 2, OutputPer1M: 6, CacheReadPer1M: 0.3, Currency: "USD"}},
	{[]string{"grok-4.3", "grok-4.20"}, ModelPricePreset{InputPer1M: 1.25, OutputPer1M: 2.5, CacheReadPer1M: 0.2, Currency: "USD"}},
	{[]string{"grok-build"}, ModelPricePreset{InputPer1M: 1, OutputPer1M: 2, CacheReadPer1M: 0.2, Currency: "USD"}},

	// ---- DeepSeek（USD / 1M tokens，高峰价）----
	// deepseek-v4-flash 须在 deepseek-v4-pro 与通用前缀之外单独列出；
	// 它不是 deepseek-flash 的前缀匹配（中间有 -v4-）。
	{[]string{"deepseek-v4-flash", "deepseek-flash"}, ModelPricePreset{InputPer1M: 0.3, OutputPer1M: 1.2, CacheReadPer1M: 0.006, Currency: "USD"}},
	{[]string{"deepseek-v4-pro"}, ModelPricePreset{InputPer1M: 1.32, OutputPer1M: 3.96, CacheReadPer1M: 0.044, Currency: "USD"}},

	// ---- Moonshot / Kimi（USD / 1M tokens，缓存命中价）----
	// highspeed 必须排在 kimi-k3.1-pro 之前，kimi-k3.1-pro 必须排在 kimi-k3 之前。
	{[]string{"kimi-k3.1-pro-highspeed"}, ModelPricePreset{InputPer1M: 4, OutputPer1M: 20, CacheReadPer1M: 0.2, Currency: "USD"}},
	{[]string{"kimi-k3.1-pro"}, ModelPricePreset{InputPer1M: 2, OutputPer1M: 10, CacheReadPer1M: 0.2, Currency: "USD"}},
	{[]string{"kimi-k3"}, ModelPricePreset{InputPer1M: 3, OutputPer1M: 15, CacheReadPer1M: 0.3, Currency: "USD"}},
}

// lookupModelPrice 根据模型名查找官方单价预设，未命中返回 nil。
func lookupModelPrice(model string) *ModelPricePreset {
	m := strings.ToLower(strings.TrimSpace(model))
	for i := range modelPriceRules {
		for _, p := range modelPriceRules[i].prefixes {
			if strings.HasPrefix(m, strings.ToLower(p)) {
				price := modelPriceRules[i].price
				if price.Currency == "" {
					price.Currency = "CNY"
				}
				return &price
			}
		}
	}
	return nil
}

// GetModelPricePreset 导出给 API 层使用的官方单价查询入口。
// 未命中（未知模型 / 未收录厂商）返回 nil —— 该模型不计入金钱额度。
func GetModelPricePreset(model string) *ModelPricePreset {
	return lookupModelPrice(model)
}

// resolveModelPrice 解析模型的计费单价：provider 显式值 > 官方单价预设 > 0。
// 逐维独立回退（输入配了、输出没配时只回退输出），避免覆盖用户已填的一半。
// 全部为 0 时 llm.ModelPrice.HasPrice()==false → 该模型不计入金钱额度。
func resolveModelPrice(modelID string, cfgIn, cfgOut, cfgCache float64, cfgCurrency string) (in, out, cache float64, currency string) {
	in, out, cache, currency = cfgIn, cfgOut, cfgCache, cfgCurrency
	preset := lookupModelPrice(modelID)
	if preset != nil {
		if in <= 0 {
			in = preset.InputPer1M
		}
		if out <= 0 {
			out = preset.OutputPer1M
		}
		if cache <= 0 {
			cache = preset.CacheReadPer1M
		}
	}
	if currency == "" {
		if preset != nil && preset.Currency != "" {
			currency = preset.Currency
		} else {
			currency = "CNY"
		}
	}
	return in, out, cache, currency
}

// BotLLMAssignment 描述一个 Bot 的 LLM 角色分配。
type BotLLMAssignment struct {
	// Main 主力 LLM ID（深度对话、工具调用）。
	Main string `json:"main"`

	// Light 低成本 LLM ID（标题提取、简单分类）。
	// 为空时回退到 Main。
	Light string `json:"light"`

	// Vision 多模态辅助 LLM ID。
	// 当 Main 模型不支持多模态时，用此模型将图片/音频/视频转为文字描述。
	// 为空时表示不启用多模态转写。
	Vision string `json:"vision"`
}

// GetBotLLMAssignment 读取指定 Bot 的 LLM 角色分配。
// 键格式：bot.<bot_id>.main、bot.<bot_id>.light
func (b *Builder) GetBotLLMAssignment(botID string) BotLLMAssignment {
	a := BotLLMAssignment{
		Main:   b.store.GetString(BotLLMKey(botID, "main"), ""),
		Light:  b.store.GetString(BotLLMKey(botID, "light"), ""),
		Vision: b.store.GetString(BotLLMKey(botID, "vision"), ""),
	}
	if a.Light == "" {
		a.Light = a.Main
	}
	return a
}

// GetBotTimezone 返回指定 Bot 的时区标识符。
// 优先级：bot.<bot_id>.timezone → system.timezone → $TZ 环境变量 → 服务器本地时区。
// 即每个 Bot 可独立设置时区，未设置时继承全局 system.timezone。
func (b *Builder) GetBotTimezone(botID string) string {
	// 1. per-bot 覆盖
	if tz := b.store.GetString(BotTimezoneKey(botID), ""); tz != "" {
		return tz
	}
	// 2. 全局 system.timezone（含 $TZ / 本地降级）
	return b.GetTimezone()
}

// GetBotTimezoneLocation 返回指定 Bot 的时区 *time.Location。
// 如果配置的时区无效，降级到 time.Local。
func (b *Builder) GetBotTimezoneLocation(botID string) *time.Location {
	tz := b.GetBotTimezone(botID)
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.Local
	}
	return loc
}

// --- Channel 配置 ---

// --- Channel 配置 ---

// ChannelConfig 描述一个通用的 Channel 配置。
type ChannelConfig struct {
	Name  string
	Type  string // misskey, telegram
	Token string
	Host  string // misskey
	Extra map[string]string
}

// GetChannelConfigs 读取所有已配置的 Channel。
// Channel 通过 channel.{name}.* 前缀配置。
func (b *Builder) GetChannelConfigs() []ChannelConfig {
	all := b.store.GetByPrefix("channel.")

	channels := make(map[string]map[string]string)
	for key, val := range all {
		parts := splitFirst(key, ".")
		if len(parts) != 2 {
			continue
		}
		name := parts[0]
		if channels[name] == nil {
			channels[name] = make(map[string]string)
		}
		channels[name][parts[1]] = val
	}

	result := make([]ChannelConfig, 0, len(channels))
	for name, props := range channels {
		result = append(result, ChannelConfig{
			Name:  name,
			Type:  props["type"],
			Token: props["token"],
			Host:  props["host"],
			Extra: props,
		})
	}
	return result
}

// --- Bot 配置 ---

// BotSettings 描述 Bot 级别配置。
type BotSettings struct {
	SystemPrompt string
	Model        string
	Temperature  float64
	MaxTokens    int
	Workers      int
}

// GetBotSettings 读取全局 Bot 配置。
func (b *Builder) GetBotSettings() BotSettings {
	return BotSettings{
		SystemPrompt: b.store.GetString(KeyBotSystemPrompt, ""),
		Model:        b.store.GetString(KeyBotModel, ""),
		Temperature:  b.store.GetFloat64(KeyBotTemperature, 0.7),
		MaxTokens:    b.store.GetInt(KeyBotMaxTokens, 4096),
		Workers:      b.store.GetInt(KeyBotWorkers, 4),
	}
}

// --- 数据库 & 日志 ---

// GetDBPath 返回数据库文件路径。
// 默认 data/thinkbot.db（落在 data 卷，配合 docker 的 ./data:/app/data 持久化）。
// 主程序在 cmd/main.go 打开数据库时经环境变量 DB_PATH（⇄ db.path）实际消费本键。
func (b *Builder) GetDBPath() string {
	return b.store.GetString(KeyDBPath, "data/thinkbot.db")
}

// GetLogLevel 返回日志级别（默认 info，由 cmd/main.go 经 LOG_LEVEL 环境变量消费）。
func (b *Builder) GetLogLevel() string {
	return b.store.GetString(KeyLogLevel, "info")
}

// --- Workflow 配置 ---

// WorkflowConfig 描述工作流引擎的全部可调参数。
// 未配置的字段自动使用 DefaultWorkflowConfig() 的值。
type WorkflowConfig struct {
	// MaxParallel 同一工作流中最大并行执行的节点数。
	MaxParallel int `json:"maxParallel"`

	// MaxRetries 单个节点执行出错时的最大重试次数。
	MaxRetries int `json:"maxRetries"`

	// MaxIterations Review 不通过时的最大迭代轮数。
	MaxIterations int `json:"maxIterations"`

	// RetryInitialMS 重试指数退避的初始等待毫秒。
	RetryInitialMS int `json:"retryInitialMs"`

	// RetryMaxMS 重试指数退避的最大等待毫秒。
	RetryMaxMS int `json:"retryMaxMs"`

	// ScheduleIntervalMS 调度器主循环轮询间隔毫秒。
	ScheduleIntervalMS int `json:"scheduleIntervalMs"`

	// AnalyzerTemperature 已废弃。仍会从 workflow.analyzer_temperature 读出，
	// 以免旧配置导致启动失败，但分析器和自愈不再用它覆盖模型温度。
	AnalyzerTemperature float64 `json:"analyzerTemperature"`

	// 注意：这里曾有 AnalyzerMaxTokens（workflow.analyzer_max_tokens），已移除。
	// 分析器输出预算统一跟随 bot 所选模型的 MaxTokens，不再单独配置。

	// AnalyzerStuckTimeoutMS 需求分析器流式 LLM 调用的卡死看门狗阈值（毫秒）。
	// 默认 180000（3 分钟）。连续性说明见 KeyWorkflowAnalyzerStuckTimeout。
	AnalyzerStuckTimeoutMS int `json:"analyzerStuckTimeoutMs"`

	// AnalyzerMaxDurationMS is the wall-clock cap for the whole analysis phase,
	// in milliseconds. Default is 20 minutes. Exploration is also step-capped;
	// this only stops a phase that still does not finish.
	AnalyzerMaxDurationMS int `json:"analyzerMaxDurationMs"`

	// GoalMaxIterations 目标模式（闭环循环）的全局最大迭代轮数。默认 5。
	// review 节点在节点级迭代仍不通过时回退到 Feedback 目标节点重跑，每轮 +1；
	// 达到上限仍不通过则工作流失败。0 表示使用代码兜底默认。
	GoalMaxIterations int `json:"goalMaxIterations"`

	// ReviewTimeoutMS is the wall-clock timeout for one review iteration, in milliseconds.
	// Default is 30 minutes. 0 uses that default.
	ReviewTimeoutMS int `json:"reviewTimeoutMs"`

	// DefaultToolProfile 分析器未为节点声明工具档位时使用的默认档位。
	// 可选值：readonly / analysis / edit / full。默认 "full"（不过滤）。
	//
	// 默认 full 是刻意的选择：并行节点改代码是工作流的核心能力，一刀切降级
	// 会直接废掉它。配置化是为了日后能在不改码的前提下收紧默认值——
	// 先让分析器有能力表达更严的档位、积累数据，再决定是否整体收紧。
	//
	// 非法值在启动时即报错，不静默降级。
	DefaultToolProfile string `json:"defaultToolProfile"`

	// DisableWriteSerialization 为 true 时关闭共享工作区写节点的按 WriteScope 自动串行化调度。
	// 默认 false（即开启写串行化，避免并发写冲突；只读/分析节点依然并行）。
	DisableWriteSerialization bool `json:"disableWriteSerialization"`
}

// DefaultWorkflowConfig 返回引擎默认配置值。
func DefaultWorkflowConfig() WorkflowConfig {
	return WorkflowConfig{
		MaxParallel:               3,
		MaxRetries:                2,
		MaxIterations:             3,
		RetryInitialMS:            500,
		RetryMaxMS:                10000,
		ScheduleIntervalMS:        200,
		AnalyzerTemperature:       0.3,
		AnalyzerStuckTimeoutMS:    180000,
		AnalyzerMaxDurationMS:     defaultAnalyzerMaxDurationMS,
		GoalMaxIterations:         5,
		ReviewTimeoutMS:           defaultReviewTimeoutMS,
		DefaultToolProfile:        "full",
		DisableWriteSerialization: false,
	}
}

// GetWorkflowConfig 从 Store 读取工作流配置，未设置的字段自动填充默认值。
func (b *Builder) GetWorkflowConfig() WorkflowConfig {
	d := DefaultWorkflowConfig()
	return WorkflowConfig{
		MaxParallel:               b.store.GetInt(KeyWorkflowMaxParallel, d.MaxParallel),
		MaxRetries:                b.store.GetInt(KeyWorkflowMaxRetries, d.MaxRetries),
		MaxIterations:             b.store.GetInt(KeyWorkflowMaxIterations, d.MaxIterations),
		RetryInitialMS:            b.store.GetInt(KeyWorkflowRetryInitialMS, d.RetryInitialMS),
		RetryMaxMS:                b.store.GetInt(KeyWorkflowRetryMaxMS, d.RetryMaxMS),
		ScheduleIntervalMS:        b.store.GetInt(KeyWorkflowScheduleInterval, d.ScheduleIntervalMS),
		AnalyzerTemperature:       b.store.GetFloat64(KeyWorkflowAnalyzerTemp, d.AnalyzerTemperature),
		AnalyzerStuckTimeoutMS:    b.store.GetInt(KeyWorkflowAnalyzerStuckTimeout, d.AnalyzerStuckTimeoutMS),
		AnalyzerMaxDurationMS:     b.store.GetInt(KeyWorkflowAnalyzerMaxDuration, d.AnalyzerMaxDurationMS),
		GoalMaxIterations:         b.store.GetInt(KeyWorkflowGoalMaxIterations, d.GoalMaxIterations),
		ReviewTimeoutMS:           b.store.GetInt(KeyWorkflowReviewTimeoutMS, d.ReviewTimeoutMS),
		DefaultToolProfile:        d.DefaultToolProfile,
		DisableWriteSerialization: !b.store.GetBool(KeyWorkflowSerializeWrites, !d.DisableWriteSerialization),
	}
}

// WorkflowMetaSpecs 返回工作流配置项的元数据，用于 RegisterMany 注册到前端设置界面。
func WorkflowMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: KeyWorkflowMaxParallel, Category: "Workflow", Description: "同一工作流中最大并行执行的子任务数（默认 3）"},
		{Key: KeyWorkflowMaxRetries, Category: "Workflow", Description: "子任务执行出错时的最大重试次数（默认 2）"},
		{Key: KeyWorkflowMaxIterations, Category: "Workflow", Description: "审查不通过时的最大迭代轮数（默认 3）"},
		{Key: KeyWorkflowRetryInitialMS, Category: "Workflow", Description: "重试指数退避的初始等待毫秒（默认 500）"},
		{Key: KeyWorkflowRetryMaxMS, Category: "Workflow", Description: "重试指数退避的最大等待毫秒（默认 10000）"},
		{Key: KeyWorkflowScheduleInterval, Category: "Workflow", Description: "调度器主循环轮询间隔毫秒（默认 200）"},
		{Key: KeyWorkflowAnalyzerTemp, Category: "Workflow", Description: "DEPRECATED and ignored. Analyzer sampling follows the model config; temperature -1 omits the field."},
		{Key: KeyWorkflowAnalyzerStuckTimeout, Category: "Workflow", Description: "需求分析器（流式 LLM）卡死看门狗阈值秒数（默认 180=3 分钟）。连续无 token 超该时长判卡死终止；硬上限=该值×10（subagent.delegateHardTimeoutFactor=10）。靠看门狗判断真卡死，不写死固定超时。"},
		{Key: KeyWorkflowAnalyzerMaxDuration, Category: "Workflow", Description: "需求分析阶段「整轮总时长上限」毫秒（默认 1200000=20 分钟）。分析器探查步数另有上限；该时长只是整段分析的墙钟兜底，超时按超时报错，而不是归因成模型服务不稳定。"},
		{Key: KeyWorkflowGoalMaxIterations, Category: "Workflow", Description: "目标模式（闭环循环）的全局最大迭代轮数（默认 5）。review 节点在节点级迭代仍不通过时，回退到其 Feedback 目标节点重跑并注入审查意见，形成「工作→审查→修复→审查」循环；达到该上限仍不通过则工作流失败。"},
		{Key: KeyWorkflowReviewTimeoutMS, Category: "Workflow", Description: "单次审查迭代的墙钟超时（毫秒，默认 1800000=30 分钟）。审查调用挂起超过该时长即失败并进入现有重试/收尾逻辑，避免节点永久停在 reviewing。"},
		{Key: KeyWorkflowSerializeWrites, Category: "Workflow", Description: "是否对共享工作区的写节点按 WriteScope 自动串行化调度（默认 true；只读/分析节点保持并行）"},
	}
}

// splitFirst 以 sep 分割，仅在第一个 sep 处分割。
func splitFirst(s, sep string) []string {
	before, after, found := strings.Cut(s, sep)
	if !found {
		return []string{s}
	}
	return []string{before, after}
}

// --- Engagement 配置 ---

// EngagementConfig 描述主动参与模块的全部可调参数。
// 未配置的字段自动使用 DefaultEngagementConfig() 的值。
type EngagementConfig struct {
	// Enabled 是否启用主动参与（总开关）。false 时所有时间线消息都不会被评估。
	Enabled bool `json:"enabled"`

	// Channels 允许主动参与的渠道列表（逗号分隔的 source 标识）。
	// 为空时禁用所有渠道。
	Channels []string `json:"channels"`

	// ReplyProbability 主动参与概率（0.0~1.0，默认 0.15）。
	ReplyProbability float64 `json:"replyProbability"`

	// Cooldown 同一用户冷却时间（默认 15m）。
	Cooldown time.Duration `json:"cooldown"`

	// RateLimitCapacity 令牌桶容量——每小时最多主动参与次数（默认 3）。
	RateLimitCapacity int `json:"rateLimitCapacity"`

	// RateLimitInterval 令牌桶补充间隔（默认 1h）。
	RateLimitInterval time.Duration `json:"rateLimitInterval"`

	// Keywords 关键词列表——消息文本包含任一关键词才通过 Tier 1。
	// 为空时不做关键词过滤。
	Keywords []string `json:"keywords"`

	// LLMJudgeEnabled 是否启用 Tier 2 LLM 快判（默认 false）。
	LLMJudgeEnabled bool `json:"llmJudgeEnabled"`

	// BlockedUsers 被排除的用户 ID 列表。
	BlockedUsers []string `json:"blockedUsers"`

	// BlockedSources 被排除的消息来源列表。
	BlockedSources []string `json:"blockedSources"`

	// MinLength 消息最小长度（rune），0 表示无限制。
	MinLength int `json:"minLength"`

	// MaxLength 消息最大长度（rune），0 表示无限制。
	MaxLength int `json:"maxLength"`

	// BackoffBaseSeconds no_action 退避基准秒数（默认 10.0）。
	BackoffBaseSeconds float64 `json:"backoffBaseSeconds"`

	// BackoffCapSeconds 退避上限秒数（默认 300.0）。
	BackoffCapSeconds float64 `json:"backoffCapSeconds"`

	// BackoffStartCount 从第几次连续 decline 开始退避（默认 3）。
	BackoffStartCount int `json:"backoffStartCount"`

	// BurstIntervalSeconds 消息突发检测窗口秒数（默认 5.0）。
	BurstIntervalSeconds float64 `json:"burstIntervalSeconds"`

	// WaitTimeoutSeconds ActionWait 超时秒数（默认 30.0）。
	WaitTimeoutSeconds float64 `json:"waitTimeoutSeconds"`

	// BackoffBypassPendingCount 退避绕过阈值（默认 0=禁用）。
	BackoffBypassPendingCount int `json:"backoffBypassPendingCount"`

	// Profile 参与预设角色名（observer/lurker/active/moderator）。
	// 设置后会覆盖 ReplyProbability、EngagementThreshold、BackoffStartCount、RateLimitCapacity。
	// 空字符串表示不使用预设角色。
	Profile string `json:"profile"`

	// EngagementThreshold Tier 2 LLM 快判评分阈值（0-100，0=禁用评分模式）。
	// 启用时，LLM 返回 0-100 分数，仅分数 ≥ 阈值才参与。
	// 更高 = 更挑剔。论文研究二中实测 HIGH(90)/MEDIUM(75)/LOW(50) 三档有效。
	// 0 表示使用传统 YES/NO 模式。
	EngagementThreshold int `json:"engagementThreshold"`

	// AutoAdjustFrequency 是否根据群组活跃度自动调整参与频率。
	// 启用后 TimingGate 会基于观察到的消息间隔动态调整 FrequencyMultiplier，
	// 使 Bot 在活跃群组更积极、在安静群组更低调。
	AutoAdjustFrequency bool `json:"autoAdjustFrequency"`

	// UnansweredSilence 主动回复后无人回应即视为拒绝的等待时长（默认 3m）。
	// 超时只把 pending 收成 declined，不会补发。
	UnansweredSilence time.Duration `json:"unansweredSilence"`

	// UnansweredEpisodeBoundary declined 之后仍禁止点名此人；超过此时长才允许房间级参与（默认 5h）。
	// 完全恢复（可再对该人出价）只在对方 @ / 私聊开口。未设置时用默认值。
	UnansweredEpisodeBoundary time.Duration `json:"unansweredEpisodeBoundary"`
}

// DefaultEngagementConfig 返回主动参与模块的默认配置值。
func DefaultEngagementConfig() EngagementConfig {
	return EngagementConfig{
		Enabled:                   false,
		ReplyProbability:          0.15,
		Cooldown:                  15 * time.Minute,
		RateLimitCapacity:         3,
		RateLimitInterval:         1 * time.Hour,
		BackoffBaseSeconds:        10.0,
		BackoffCapSeconds:         300.0,
		BackoffStartCount:         3,
		BurstIntervalSeconds:      5.0,
		WaitTimeoutSeconds:        30.0,
		BackoffBypassPendingCount: 0,
		Profile:                   "",
		EngagementThreshold:       0,
		AutoAdjustFrequency:       false,
		UnansweredSilence:         3 * time.Minute,
		UnansweredEpisodeBoundary: 5 * time.Hour,
	}
}

// GetEngagementConfig 从 Store 读取主动参与配置，未设置的字段自动填充默认值。
func (b *Builder) GetEngagementConfig() EngagementConfig {
	d := DefaultEngagementConfig()
	return EngagementConfig{
		Enabled:                   b.store.GetBool(KeyEngagementEnabled, d.Enabled),
		Channels:                  b.store.GetStringSlice(KeyEngagementChannels, d.Channels),
		ReplyProbability:          b.store.GetFloat64(KeyEngagementReplyProbability, d.ReplyProbability),
		Cooldown:                  b.store.GetDuration(KeyEngagementCooldown, d.Cooldown),
		RateLimitCapacity:         b.store.GetInt(KeyEngagementRateLimitCapacity, d.RateLimitCapacity),
		RateLimitInterval:         b.store.GetDuration(KeyEngagementRateLimitInterval, d.RateLimitInterval),
		Keywords:                  b.store.GetStringSlice(KeyEngagementKeywords, d.Keywords),
		LLMJudgeEnabled:           b.store.GetBool(KeyEngagementLLMJudgeEnabled, d.LLMJudgeEnabled),
		BlockedUsers:              b.store.GetStringSlice(KeyEngagementBlockedUsers, d.BlockedUsers),
		BlockedSources:            b.store.GetStringSlice(KeyEngagementBlockedSources, d.BlockedSources),
		MinLength:                 b.store.GetInt(KeyEngagementMinLength, d.MinLength),
		MaxLength:                 b.store.GetInt(KeyEngagementMaxLength, d.MaxLength),
		BackoffBaseSeconds:        b.store.GetFloat64(KeyEngagementBackoffBaseSeconds, d.BackoffBaseSeconds),
		BackoffCapSeconds:         b.store.GetFloat64(KeyEngagementBackoffCapSeconds, d.BackoffCapSeconds),
		BackoffStartCount:         b.store.GetInt(KeyEngagementBackoffStartCount, d.BackoffStartCount),
		BurstIntervalSeconds:      b.store.GetFloat64(KeyEngagementBurstInterval, d.BurstIntervalSeconds),
		WaitTimeoutSeconds:        b.store.GetFloat64(KeyEngagementWaitTimeout, d.WaitTimeoutSeconds),
		BackoffBypassPendingCount: b.store.GetInt(KeyEngagementBackoffBypass, d.BackoffBypassPendingCount),
		Profile:                   b.store.GetString(KeyEngagementProfile, d.Profile),
		EngagementThreshold:       b.store.GetInt(KeyEngagementThreshold, d.EngagementThreshold),
		AutoAdjustFrequency:       b.store.GetBool(KeyEngagementAutoAdjustFreq, d.AutoAdjustFrequency),
		UnansweredSilence:         b.store.GetDuration(KeyEngagementUnansweredSilence, d.UnansweredSilence),
		UnansweredEpisodeBoundary: b.store.GetDuration(KeyEngagementUnansweredEpisodeBoundary, d.UnansweredEpisodeBoundary),
	}
}

// EngagementMetaSpecs 返回主动参与配置项的元数据，用于 RegisterMany 注册到前端设置界面。
func EngagementMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: KeyEngagementEnabled, Category: "Engagement", Description: "是否启用主动参与功能（总开关，默认关闭）"},
		{Key: KeyEngagementChannels, Category: "Engagement", Description: "允许主动参与的渠道列表（逗号分隔，如 misskey,telegram）"},
		{Key: KeyEngagementReplyProbability, Category: "Engagement", Description: "主动参与概率 0.0~1.0（默认 0.15）"},
		{Key: KeyEngagementCooldown, Category: "Engagement", Description: "同一用户冷却时间（如 15m，默认 15m）"},
		{Key: KeyEngagementRateLimitCapacity, Category: "Engagement", Description: "令牌桶容量——最多主动参与次数（默认 3）"},
		{Key: KeyEngagementRateLimitInterval, Category: "Engagement", Description: "令牌桶补充间隔（如 1h，默认 1小时）"},
		{Key: KeyEngagementKeywords, Category: "Engagement", Description: "兴趣关键词列表（逗号分隔，为空则不做关键词过滤）"},
		{Key: KeyEngagementLLMJudgeEnabled, Category: "Engagement", Description: "是否启用 Tier 2 LLM 快判（默认关闭）"},
		{Key: KeyEngagementBlockedUsers, Category: "Engagement", Description: "被排除的用户 ID 列表（逗号分隔）"},
		{Key: KeyEngagementBlockedSources, Category: "Engagement", Description: "被排除的消息来源列表（逗号分隔）"},
		{Key: KeyEngagementMinLength, Category: "Engagement", Description: "消息最小长度 rune 数（默认 0=不限制）"},
		{Key: KeyEngagementMaxLength, Category: "Engagement", Description: "消息最大长度 rune 数（默认 0=不限制）"},
		{Key: KeyEngagementBackoffBaseSeconds, Category: "Engagement", Description: "no_action 退避基准秒数（默认 10.0）"},
		{Key: KeyEngagementBackoffCapSeconds, Category: "Engagement", Description: "退避上限秒数（默认 300.0）"},
		{Key: KeyEngagementBackoffStartCount, Category: "Engagement", Description: "从第几次连续不参与开始退避（默认 3）"},
		{Key: KeyEngagementBurstInterval, Category: "Engagement", Description: "消息突发检测窗口秒数（默认 5.0）"},
		{Key: KeyEngagementWaitTimeout, Category: "Engagement", Description: "ActionWait 超时秒数（默认 30.0）"},
		{Key: KeyEngagementBackoffBypass, Category: "Engagement", Description: "退避绕过阈值——待处理消息数（默认 0=禁用）"},
		{Key: KeyEngagementProfile, Category: "Engagement", Description: "参与预设角色名（observer/lurker/active/moderator，空=不自定义角色）"},
		{Key: KeyEngagementThreshold, Category: "Engagement", Description: "LLM 快判评分阈值 0-100（默认 0=传统 YES/NO 模式，更高=更挑剔）"},
		{Key: KeyEngagementAutoAdjustFreq, Category: "Engagement", Description: "是否自动根据群组活跃度调整参与频率（默认 false）"},
		{Key: KeyEngagementUnansweredSilence, Category: "Engagement", Description: "主动回复后无人回应即视为拒绝的等待时长（默认 3m；超时只结算不补发）"},
		{Key: KeyEngagementUnansweredEpisodeBoundary, Category: "Engagement", Description: "拒绝后仍禁止点名此人；超过此时长才允许房间级参与（如 5h，默认 5h）。未设置时用默认 5h。完全恢复需对方 @ / 私聊。保存后下一次判定即生效。"},
	}
}

// --- Workspace 配置 ---

// GetWorkspaceDir 返回 bot 工作空间根目录的物理路径。
// 默认 "data/workspaces"，每个 Bot 拥有独立子目录 {dir}/{botID}/。
func (b *Builder) GetWorkspaceDir() string {
	return b.store.GetString(KeyWorkspaceDir, "data/workspaces")
}

// WorkspaceMetaSpecs 返回工作空间配置项的元数据。
func WorkspaceMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: KeyWorkspaceDir, Category: "Workspace", Description: "Bot 工作空间根目录的物理路径（默认 data/workspaces）。每个 Bot 拥有独立子目录，文件持久化保存。"},
		{Key: KeySandboxBackend, Category: "Workspace", Description: "沙箱后端：auto（默认，有 Docker 用容器隔离否则 local）| docker（强制容器隔离，不可用则报错）| local（强制本地进程，无隔离）。DooD 部署建议设为 docker。"},
		{Key: KeySandboxImage, Category: "Workspace", Description: "沙箱 Docker 镜像（docker 模式下 per-bot 长期容器使用，默认 builtin 内置 channel 镜像；填自定义镜像则不再使用 channel 协议）。"},
		{Key: KeySandboxRequireDocker, Category: "Workspace", Description: "auto 模式下是否强制要求 Docker 可用：true 则探测不到 Docker 直接报错而非降级 local（避免无隔离裸跑）；false（默认）则降级 local。"},
		{Key: KeySandboxCPULimit, Category: "Workspace", Description: "Bot 沙箱容器的 CPU 上限（docker --cpus，如 1.0 / 16）。留空 = 内置 1.0；0、-、unlimited = 不限制（用满宿主核数）。编译类任务在 1 核上会慢到像卡死。"},
		{Key: KeySandboxTimeout, Category: "Workspace", Description: "bot 在沙箱里执行单条命令的「硬上限」秒数。默认 0 表示自动 = 卡死阈值 × 3（默认即 15 分钟），不写死固定时长；设为正整数时显式覆盖该硬上限。作为卡死看门狗的最终兜底：哪怕命令一直在输出，超过它也会被强制终止。正常慢命令靠卡死看门狗放行，不会误杀。"},
		{Key: KeySandboxStuckTimeout, Category: "Workspace", Description: "卡死看门狗阈值（秒，默认 300，即 5 分钟）。命令连续无输出超过该时长即判定卡死并终止。这是区分「编译慢」与「死锁卡死」的关键：只要命令持续有输出（哪怕慢）就不杀。"},
		{Key: KeySandboxChannelSecret, Category: "Workspace", Description: "派生 per-bot channel token 的服务器密钥（HKDF，不按 bot 落库）。空则使用 auth.jwt_secret。环境变量 THINKBOT_CHANNEL_SECRET 优先于本键。"},
		{Key: KeySandboxChannelTransport, Category: "Workspace", Description: "thinkbot-channel 传输：auto（默认；Linux 用 unix socket，Windows 用 TCP）| unix | tcp | http。http 与 tcp 相同，仍是帧协议，token 只放在 Hello 帧，不放 URL。宿主只连接 127.0.0.1。环境变量 THINKBOT_CHANNEL_TRANSPORT 优先。"},
		{Key: KeySandboxSessionIdleTTL, Category: "Workspace", Description: "后台交互式会话无 poll/send 多久后由会话自身回收（秒，默认 900）。回收不依赖 agent 再次调用工具。"},
		{Key: KeySandboxSessionMaxPerBot, Category: "Workspace", Description: "单个 bot 允许的并发后台交互式会话数（默认 4），超限返回 busy。"},
		{Key: KeySandboxSessionMaxTotal, Category: "Workspace", Description: "全局并发后台交互式会话数（默认 32）。"},
		{Key: KeySandboxSessionHealthWindow, Category: "Workspace", Description: "后台会话 health 判据的滑动窗口（毫秒，默认 5000）。换用其它 CLI 误报时可下调。"},
		{Key: KeySandboxSessionStableWindow, Category: "Workspace", Description: "语义增量结算前要求的静默窗口（毫秒，默认 120）。过小会把 TUI 重绘中间态喂给模型。"},
		{Key: KeySandboxSessionRawBuffer, Category: "Workspace", Description: "每会话 raw 环形缓冲字节数（默认 1048576）。只影响排障与前端回放，不影响语义增量。"},
		{Key: KeySandboxSessionAutoUpgradeWindow, Category: "Workspace", Description: "sandbox_exec(background=auto) 判定短命令的观察窗口（毫秒，默认 2500）。窗口内正常退出则按一次性结果返回，不丢已收输出。"},
		{Key: KeySandboxSessionAutoUpgradeMaxWait, Category: "Workspace", Description: "auto 升级遇到「零输出但进程存活」时转启动诊断前的最长等待（毫秒，默认 8000）。零输出 alive 永不升级为后台会话。"},
		{Key: KeySandboxSessionWatchWaitMax, Category: "Workspace", Description: "sandbox_session_watch 长轮询单次最大等待（毫秒，默认 30000）。0 表示关闭等待、退化为即时快照。"},
		{Key: KeySandboxBrowserHandshakeTimeout, Category: "Workspace", Description: "浏览器 MCP initialize 握手时限（默认 3m，范围 1s–10m）。Go duration（3m、90s）或纯秒数。非法值回退 3m。读取顺序：运行时覆盖 > 数据库/管理界面 > .env 文件 > 环境变量 SANDBOX_BROWSER_HANDSHAKE_TIMEOUT > 默认值。环境变量不会盖过数据库或 .env。其它 MCP 服务器不受影响。"},
	}
}

// --- ToolOutput 配置（工具输出截断 + 落盘指针）---

// ToolOutputConfig 是工具输出截断 + 落盘指针的可序列化配置（与 llm 包的同名
// 结构字段对齐，但定义在 config 包内以避免 config↔llm 循环依赖；调用方负责转换）。
type ToolOutputConfig struct {
	// MaxLines 截断行数阈值（0=回退默认）。
	MaxLines int
	// MaxBytes 截断字节阈值（0=回退默认）。
	MaxBytes int
	// OffloadEnabled 是否启用落盘指针。
	OffloadEnabled bool
	// OffloadSubdir 落盘子目录（相对工作空间根）。
	OffloadSubdir string
}

// GetToolOutputConfig 返回工具输出截断 + 落盘指针的配置。
// 零值字段由调用方回退到 llm.DefaultToolOutputConfig() 的默认值。
func (b *Builder) GetToolOutputConfig() ToolOutputConfig {
	return ToolOutputConfig{
		MaxLines:       b.store.GetInt(KeyToolOutputMaxLines, 0),
		MaxBytes:       b.store.GetInt(KeyToolOutputMaxBytes, 0),
		OffloadEnabled: b.store.GetBool(KeyToolOutputOffload, true),
		OffloadSubdir:  b.store.GetString(KeyToolOutputSubdir, "tool-output"),
	}
}

// --- ToolGuard 配置（单轮工具调用护栏）---

// GetToolGuardConfig 读取工具调用护栏配置（零值字段由 llm 侧回退默认）。
func (b *Builder) GetToolGuardConfig() llm.ToolGuardConfig {
	c := llm.ToolGuardConfig{
		Disabled:               !b.store.GetBool(KeyToolGuardEnabled, true),
		MaxIdenticalCalls:      b.store.GetInt(KeyToolGuardMaxIdenticalCalls, 0),
		MaxConsecutiveFailures: b.store.GetInt(KeyToolGuardMaxConsecutiveFailures, 0),
		StreakAdvisory:         b.store.GetInt(KeyToolGuardStreakAdvisory, 0),
	}
	if raw := strings.TrimSpace(b.store.GetString(KeyToolGuardPerToolMaxFailures, "")); raw != "" {
		var m map[string]int
		if err := json.Unmarshal([]byte(raw), &m); err == nil {
			c.PerToolMaxFailures = m
		} else if b.logger != nil {
			b.logger.Warnw("config: invalid tool_guard.per_tool_max_failures, ignored", "err", err)
		}
	}
	return c
}

// ToolGuardMetaSpecs 返回工具调用护栏配置项的元数据。
func ToolGuardMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: KeyToolGuardEnabled, Category: "ToolGuard", Description: "是否启用单轮工具调用护栏（默认 true）：拦截同参同结果的重复调用、连续失败的工具，并对长串同工具调用给出合并提示。"},
		{Key: KeyToolGuardMaxIdenticalCalls, Category: "ToolGuard", Description: "同一工具以相同参数连续调用且结果相同的上限（默认 3），超出的调用不执行并提示模型换方法或询问用户。"},
		{Key: KeyToolGuardMaxConsecutiveFailures, Category: "ToolGuard", Description: "单个工具在一轮内连续失败多少次后本轮禁用（默认 5；失败 = 报错或 exitCode 非 0）。"},
		{Key: KeyToolGuardPerToolMaxFailures, Category: "ToolGuard", Description: `按工具覆盖连续失败上限，JSON 对象，如 {"browser__fill":3}；exec/sandbox_exec/run_code 默认 8。`},
		{Key: KeyToolGuardStreakAdvisory, Category: "ToolGuard", Description: "同一工具连续调用多少次后附加「合并成一个脚本或停下汇报」提示（默认 8，-1 关闭）。"},
	}
}

// ToolOutputMetaSpecs 返回工具输出配置项的元数据。
func ToolOutputMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: KeyToolOutputMaxLines, Category: "ToolOutput", Description: "工具输出截断的行数阈值（默认 500）。超过此行数且超过字节阈值时，输出被截断为头+尾预览+指针。"},
		{Key: KeyToolOutputMaxBytes, Category: "ToolOutput", Description: "工具输出截断的字节阈值（默认 51200，即 50KB）。"},
		{Key: KeyToolOutputOffload, Category: "ToolOutput", Description: "是否启用落盘指针（默认 true）。开启且输出被截断时，完整原文写入工作空间 tool-output 子目录，主上下文仅留预览+指针+子 agent 委托提示；关闭则纯 head+tail 截断。"},
		{Key: KeyToolOutputSubdir, Category: "ToolOutput", Description: "落盘文件所在子目录（相对工作空间根，默认 tool-output）。"},
	}
}

// --- System 配置 ---

// GetTimezone 返回系统时区标识符（IANA 格式，如 "Asia/Shanghai"）。
// 如果配置未设置，返回服务器本地时区的名称。
// 用于 bot 时间感知和 Docker 沙箱容器的 TZ 环境变量。
func (b *Builder) GetTimezone() string {
	if tz := b.store.GetString(KeySystemTimezone, ""); tz != "" {
		return tz
	}
	// 降级到服务器本地时区
	// 尝试从 TZ 环境变量获取
	if tz := os.Getenv("TZ"); tz != "" {
		return tz
	}
	// 最终降级到 Local 的字符串表示
	return time.Local.String()
}

// GetTimezoneLocation 返回解析后的 *time.Location。
// 如果配置的时区无效，降级到 time.Local（服务器本地时区）。
func (b *Builder) GetTimezoneLocation() *time.Location {
	tz := b.GetTimezone()
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.Local
	}
	return loc
}

// SystemMetaSpecs 返回系统配置项的元数据。
func SystemMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: KeySystemTimezone, Category: "System", Description: "系统时区（IANA 标识符，如 Asia/Shanghai、UTC）。为空时使用服务器本地时区。影响 bot 时间感知和 Docker 沙箱容器时区。已运行的 Bot / 容器需重启后才换时区。"},
		{Key: KeySystemProxy, Category: "System", Description: "全局出口代理（URL，如 http://user:pass@host:port、socks5://host:port）。为空时直连（默认）。设置后主机侧所有出站请求（LLM、channel 等）统一走该代理；保存后立即更新进程环境变量。已运行的 Bot 容器需重建后才换容器内代理。"},
		{Key: KeyLogLevel, Category: "System", Description: "日志级别：debug / info / warn / error（默认 info）。保存后立即生效。"},
	}
}

// --- MemoryWindow 配置（记忆召回窗口 / 上下文预算）---

// MemoryWindowConfig 描述记忆召回窗口的全部可调参数。
// 这些参数原硬编码在 agent/memory/window.go 的 DefaultWindowConfig()，
// 现集中到配置模块，用户可在前端「系统配置」页编辑并持久化。
// 未配置的字段自动使用 DefaultMemoryWindowConfig() 的值。
//
// 运行中的 Bot 通过 Window.SetConfigSource 每次召回现取，保存后下一轮即生效。
type MemoryWindowConfig struct {
	// MaxContextTokens 模型最大上下文窗口（token 数）。GLM-5.2/5.3=1M（1000000）。
	MaxContextTokens int
	// ReservedTokens 为 system prompt / tool 定义等固定内容预留的 token 数。
	ReservedTokens int
	// OutputReserve 为 LLM 输出预留的 token 数。
	OutputReserve int
	// BudgetRatio memory 可使用的窗口比例（0.0~1.0）。
	BudgetRatio float64
	// MaxMemoryTokens memory 注入的硬上限（token 数）。
	MaxMemoryTokens int
	// CompressThreshold 触发压缩的阈值比例（0.0~1.0）。
	CompressThreshold float64
}

// DefaultMemoryWindowConfig 返回记忆窗口的默认配置值（对齐 GLM-5.2/5.3 官方：1M 上下文 / 128K 输出）。
// 这是集中后的唯一来源；agent/memory/window.go 的 DefaultWindowConfig() 仅作
// 无配置时的内部兜底，二者应保持同步。
func DefaultMemoryWindowConfig() MemoryWindowConfig {
	return MemoryWindowConfig{
		MaxContextTokens:  1000000, // GLM-5.2/5.3 官方上下文窗口 1M。
		ReservedTokens:    2000,
		OutputReserve:     128000, // GLM-5.2/5.3 官方最大输出 128K（与 provider.maxTokens 对齐）。
		BudgetRatio:       0.15,
		MaxMemoryTokens:   4096, // ≈12288 字符（×3 估算）的记忆注入硬上限。原 7281 在 1M 模型下会把"最近 50 条原始笔记"灌满整段预算（实测每轮 ~52K 字节），既浪费上下文又诱发重复退化；降到 4096 仍保留充足人味，同时压住体积。
		CompressThreshold: 0.8,
	}
}

// GetMemoryWindowConfig 从 Store 读取记忆窗口配置，未设置的字段自动填充默认值。
func (b *Builder) GetMemoryWindowConfig() MemoryWindowConfig {
	d := DefaultMemoryWindowConfig()
	return MemoryWindowConfig{
		MaxContextTokens:  b.store.GetInt(KeyMemoryWindowMaxContextTokens, d.MaxContextTokens),
		ReservedTokens:    b.store.GetInt(KeyMemoryWindowReservedTokens, d.ReservedTokens),
		OutputReserve:     b.store.GetInt(KeyMemoryWindowOutputReserve, d.OutputReserve),
		BudgetRatio:       b.store.GetFloat64(KeyMemoryWindowBudgetRatio, d.BudgetRatio),
		MaxMemoryTokens:   b.store.GetInt(KeyMemoryWindowMaxMemoryTokens, d.MaxMemoryTokens),
		CompressThreshold: b.store.GetFloat64(KeyMemoryWindowCompressThreshold, d.CompressThreshold),
	}
}

// MemoryWindowMetaSpecs 返回记忆窗口配置项的元数据，用于注册到前端设置界面。
func MemoryWindowMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: KeyMemoryListenScopes, Category: "MemoryWindow", Description: "被动收听（时间线类）记忆 scope 的 channel ID，逗号分隔（如 misskey:timeline）。留空 = 各渠道默认（misskey:timeline、mastodon:timeline）；none = 关闭。这些 scope 不做滚动去重，改为每天本地零点后生成一条日报并归档当天原始笔记。重建 bot 后生效。"},
		{Key: KeyMemoryMaxEntriesPerScope, Category: "MemoryWindow", Description: "每个记忆 scope 的条目上限（默认 1000）。超限时先删已归档条目，再压缩/淘汰最旧活跃条目（xch: 镜像优先）；每日摘要不计数、不淘汰。"},
		{Key: KeyMemoryDigestMaxChars, Category: "MemoryWindow", Description: "每日摘要（memory_daily_digest）长度上限字符数（默认 1500）。"},
		{Key: KeyMemoryDigestMaxInputChars, Category: "MemoryWindow", Description: "单次日报调用的笔记输入上限字符数（默认 24000）；超出时分块摘要再合并。"},
		{Key: KeyMemoryDigestBacklogDays, Category: "MemoryWindow", Description: "首次运行时最多回补的天数（默认 7），更早的笔记保持原样。"},
		{Key: KeyMemoryDedupTriggerNew, Category: "MemoryWindow", Description: "记忆去重（memory_dedup）增量触发：某 scope 未检查的新条目达到该数量即触发一次去重（默认 8）；超出字符预算时只要有未检查条目也会触发。全部已检查时不调用 LLM。重建 bot 后生效。"},
		{Key: KeyMemoryDedupCooldownMin, Category: "MemoryWindow", Description: "同一 scope 两次自动去重的最小间隔分钟数（默认 5；持久化，重启不重置）。重建 bot 后生效。"},
		{Key: KeyMemoryDedupNeighbourK, Category: "MemoryWindow", Description: "每个未检查条目从 memory_vec 取的近邻数（默认 5）；每组送 LLM 的条目为 2~10 条。重建 bot 后生效。"},
		{Key: KeyMemoryDedupMinSimilarity, Category: "MemoryWindow", Description: "近邻入组的最低相似度 0~1（默认 0.50）；无近邻的条目直接标记已检查、不调用 LLM。重建 bot 后生效。"},
		{Key: KeyMemoryDedupMaxSeeds, Category: "MemoryWindow", Description: "单次去重最多处理的未检查条目数（默认 30），存量分多轮消化。重建 bot 后生效。"},
		{Key: KeyMemoryWindowMaxContextTokens, Category: "MemoryWindow", Description: "模型最大上下文窗口（token 数）的回退值。优先采用主模型自身配置（provider.<x>.models[].contextLength），仅当模型未配置时才回退到此全局值（默认 GLM-5.2/5.3 的 1M=1000000）。记忆预算 = (此值 - 预留 - 输出预留) × 预算比例，再受 max_memory_tokens 硬上限约束。保存后下一轮记忆召回即生效。"},
		{Key: KeyMemoryWindowReservedTokens, Category: "MemoryWindow", Description: "为 system prompt / tool 定义等固定内容预留的 token 数（默认 2000）。保存后下一轮记忆召回即生效。"},
		{Key: KeyMemoryWindowOutputReserve, Category: "MemoryWindow", Description: "为 LLM 输出预留的 token 数（默认 128000）的回退值。优先采用主模型的最大输出（ModelDef.MaxTokens），仅当模型未配置时才回退到此全局值。保存后下一轮记忆召回即生效。"},
		{Key: KeyMemoryWindowBudgetRatio, Category: "MemoryWindow", Description: "memory 可使用的窗口比例 0.0~1.0（默认 0.15）。保存后下一轮记忆召回即生效。"},
		{Key: KeyMemoryWindowMaxMemoryTokens, Category: "MemoryWindow", Description: "记忆注入的硬上限 token 数（默认 4096，约 12288 字符）。无论可用空间多大，实际注入的 memory context 不超过此值。原默认 7281 在 1M 上下文模型下会把'最近 50 条原始笔记'灌满整段预算（实测每轮 ~52K 字节），既浪费上下文又诱发重复退化；降到 4096 仍保留充足人味，同时压住体积。保存后下一轮记忆召回即生效。"},
		{Key: KeyMemoryWindowCompressThreshold, Category: "MemoryWindow", Description: "触发记忆压缩的阈值比例 0.0~1.0（默认 0.8）。保存后下一轮记忆召回即生效。"},
	}
}

// --- LLM 客户端可靠性配置（Provider HTTP 超时 / 重试 / 退避）---

// LLMClientConfig 描述 LLM Provider 底层 HTTP 客户端与重试的全部可调参数。
// 这些参数原硬编码在 agent/bot/llm_factory.go（const llmClientTimeout /
// llmRetryMaxRetries + retry.LLMRetryConfig 的退避常量），现集中到配置模块，
// 用户可在前端「系统配置」页修改并持久化（修改后需重启 bot 生效）。
// 未配置的字段自动使用 DefaultLLMClientConfig() 的值。
type LLMClientConfig struct {
	// ClientTimeoutSeconds LLM Provider 底层 HTTP 客户端的整体超时（秒）。
	// 见 KeyLLMClientTimeoutSeconds 注释：非流式长任务必须给足，下限 10 分钟。
	ClientTimeoutSeconds int

	// MaxRetries 遇到可恢复错误（429/5xx）时的重试次数。
	MaxRetries int

	// RetryInitialMS 指数退避初始等待毫秒。
	RetryInitialMS int

	// RetryFactor 指数退避倍增因子。
	RetryFactor float64

	// RetryMaxMS 指数退避最大等待毫秒。
	RetryMaxMS int

	// RetryJitter 退避是否加随机抖动（避免惊群）。
	RetryJitter bool

	// RateLimitCooldownMS 遇到 429（且上游未给 Retry-After）时进程级冷却的初始毫秒。
	RateLimitCooldownMS int

	// RateLimitMaxCooldownMS 进程级冷却的上限毫秒，同时是衰减窗口基准。
	RateLimitMaxCooldownMS int

	// MinRequestIntervalMS 两次 LLM 请求发起之间的最小间隔毫秒（削峰），0 = 关闭。
	MinRequestIntervalMS int
}

// DefaultLLMClientConfig 返回 LLM 客户端可靠性的默认配置值（对齐生产现状：20min 超时 / 4 重试 / 指数退避）。
// 这是集中后的唯一来源；llm_factory.go 不再写死常量，二者应保持同步。
func DefaultLLMClientConfig() LLMClientConfig {
	return LLMClientConfig{
		ClientTimeoutSeconds:   1200, // 20 分钟。非流式长生成必须给足。
		MaxRetries:             4,
		RetryInitialMS:         2000, // 2s
		RetryFactor:            2.0,
		RetryMaxMS:             30000, // 30s
		RetryJitter:            true,
		RateLimitCooldownMS:    8000,  // 8s：429 且无 Retry-After 时的兜底冷却
		RateLimitMaxCooldownMS: 60000, // 60s
		MinRequestIntervalMS:   150,   // 请求起跑最小间隔，削掉并发尖峰
	}
}

// GetLLMClientConfig 从 Store 读取 LLM 客户端可靠性配置，未设置的字段自动填充默认值。
func (b *Builder) GetLLMClientConfig() LLMClientConfig {
	d := DefaultLLMClientConfig()
	return LLMClientConfig{
		ClientTimeoutSeconds:   b.store.GetInt(KeyLLMClientTimeoutSeconds, d.ClientTimeoutSeconds),
		MaxRetries:             b.store.GetInt(KeyLLMMaxRetries, d.MaxRetries),
		RetryInitialMS:         b.store.GetInt(KeyLLMRetryInitialMS, d.RetryInitialMS),
		RetryFactor:            b.store.GetFloat64(KeyLLMRetryFactor, d.RetryFactor),
		RetryMaxMS:             b.store.GetInt(KeyLLMRetryMaxMS, d.RetryMaxMS),
		RetryJitter:            b.store.GetBool(KeyLLMRetryJitter, d.RetryJitter),
		RateLimitCooldownMS:    b.store.GetInt(KeyLLMRateLimitCooldownMS, d.RateLimitCooldownMS),
		RateLimitMaxCooldownMS: b.store.GetInt(KeyLLMRateLimitMaxCooldownMS, d.RateLimitMaxCooldownMS),
		MinRequestIntervalMS:   b.store.GetInt(KeyLLMMinRequestIntervalMS, d.MinRequestIntervalMS),
	}
}

// LLMClientMetaSpecs 返回 LLM 客户端可靠性配置项的元数据，用于注册到前端设置界面。
func LLMClientMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: KeyLLMClientTimeoutSeconds, Category: "LLM", Description: "LLM Provider 底层 HTTP 客户端整体超时（秒，默认 1200=20 分钟）。非流式请求（workflow SubAgent）必须等模型生成完整回复才返回响应头，长任务需给足；SSE 看门狗只管流式，对非流式不生效。下限 10 分钟（见 llm_factory_timeout_test.go）。修改后需重启 bot 生效。"},
		{Key: KeyLLMMaxRetries, Category: "LLM", Description: "LLM 遇到可恢复错误（429 限流 / 5xx）时的重试次数（默认 4）。GLM/智谱高负载常返回 429，不重试会直接中断对话/工作流。修改后需重启 bot 生效。"},
		{Key: KeyLLMRetryInitialMS, Category: "LLM", Description: "重试指数退避初始等待毫秒（默认 2000=2 秒）。修改后需重启 bot 生效。"},
		{Key: KeyLLMRetryFactor, Category: "LLM", Description: "重试指数退避倍增因子（默认 2.0）。修改后需重启 bot 生效。"},
		{Key: KeyLLMRetryMaxMS, Category: "LLM", Description: "重试指数退避最大等待毫秒（默认 30000=30 秒）。修改后需重启 bot 生效。"},
		{Key: KeyLLMRetryJitter, Category: "LLM", Description: "重试退避是否加随机抖动以避免惊群（默认 true）。修改后需重启 bot 生效。"},
		{Key: KeyLLMRateLimitCooldownMS, Category: "LLM", Description: "遇到 429 且上游未返回 Retry-After 时，进程级冷却窗口的初始等待毫秒（默认 8000=8 秒）。短时间内连续 429 按 2 倍递增，直到上限。所有会话共享该冷却，避免一起重试再撞限流；服务端 Retry-After 更大时以服务端为准。修改后需重启 bot 生效。"},
		{Key: KeyLLMRateLimitMaxCooldownMS, Category: "LLM", Description: "429 进程级冷却窗口的上限毫秒（默认 60000=60 秒），同时决定闲置多久后衰减回初始值。修改后需重启 bot 生效。"},
		{Key: KeyLLMMinRequestIntervalMS, Category: "LLM", Description: "两次 LLM 请求发起之间的最小间隔毫秒（默认 150），用于削掉并发尖峰；设为 0 关闭。只约束起跑时刻，不占用流式连接整个生命周期。修改后需重启 bot 生效。"},
	}
}

// --- 内部 LLM 调用（判定 / 摘要 / 记忆 / 梦境 / 自愈 / 视觉）策略 ---

// InternalReasoningKey 返回某个内部调用用途的 reasoning_effort 配置键
// （purpose 为 llm.Purpose* 之一，或 "default"）。
func InternalReasoningKey(purpose string) string { return KeyInternalReasoningPrefix + purpose }

// InternalMaxTokensKey 返回某个内部调用用途的输出上限封顶配置键。
func InternalMaxTokensKey(purpose string) string { return KeyInternalMaxTokensPrefix + purpose }

// BotReasoningTasks 是 Web 设置页「推理强度（按任务）」可按 bot 覆盖的任务。
// dream 一项同时作用于全部梦境阶段（dream_extract / dream_cluster / dream_score）；
// heartbeat 作用于心跳决策轮（走主链路，不属于内部调用用途）。
var BotReasoningTasks = []string{llm.PurposeMemoryDedup, "heartbeat", "dream", llm.PurposeWorkflowHeal}

// BotReasoningPurposes 返回某个任务覆盖的内部调用用途。
func BotReasoningPurposes(task string) []string {
	if task == "dream" {
		return []string{llm.PurposeDreamExtract, llm.PurposeDreamCluster, llm.PurposeDreamScore}
	}
	return []string{task}
}

// BotReasoningKey 返回 bot 级任务推理强度配置键：bot.<bot_id>.reasoning.<task>。
// 值："" = 继承全局 llm.internal_reasoning.*（心跳为继承主回复设置）；
// provider = 模型默认（不发送参数）；其余为 llm.CanonicalReasoningLevels 中的统一档位。
func BotReasoningKey(botID, task string) string { return "bot." + botID + ".reasoning." + task }

// ValidBotReasoning 判断 bot 级推理强度取值是否合法：只接受统一档位，
// 不接受供应商别名；实际发送值由 llm.NormalizeReasoningEffort 按模型词表映射。
func ValidBotReasoning(v string) bool {
	switch v {
	case "", llm.ReasoningProvider:
		return true
	}
	return llm.IsReasoningLevel(v)
}

// GetBotReasoning 读取 bot 级任务推理强度（未设置的任务为 ""）。
func (b *Builder) GetBotReasoning(botID string) map[string]string {
	out := make(map[string]string, len(BotReasoningTasks))
	for _, t := range BotReasoningTasks {
		out[t] = strings.ToLower(strings.TrimSpace(b.store.GetString(BotReasoningKey(botID, t), "")))
	}
	return out
}

// GetBotInternalLLMSettings 在全局内部调用策略上叠加 bot 级覆盖（优先于全局）。
func (b *Builder) GetBotInternalLLMSettings(botID string) llm.InternalSettings {
	s := b.GetInternalLLMSettings()
	if botID == "" {
		return s
	}
	for task, v := range b.GetBotReasoning(botID) {
		if v == "" || task == "heartbeat" {
			continue
		}
		for _, p := range BotReasoningPurposes(task) {
			s.Reasoning[p] = v
		}
	}
	return s
}

// GetInternalLLMSettings 读取内部调用策略（每次调用现取，保存后下一次内部调用即生效）。
func (b *Builder) GetInternalLLMSettings() llm.InternalSettings {
	s := llm.InternalSettings{
		DefaultReasoning: strings.TrimSpace(b.store.GetString(InternalReasoningKey("default"), llm.ReasoningAuto)),
		DefaultMaxTokens: b.store.GetInt(InternalMaxTokensKey("default"), 0),
		Reasoning:        make(map[string]string, len(llm.InternalPurposes)),
		MaxTokens:        make(map[string]int, len(llm.InternalPurposes)),
	}
	for _, p := range llm.InternalPurposes {
		if v := strings.TrimSpace(b.store.GetString(InternalReasoningKey(p.Name), "")); v != "" {
			s.Reasoning[p.Name] = v
		}
		if v := b.store.GetInt(InternalMaxTokensKey(p.Name), 0); v > 0 {
			s.MaxTokens[p.Name] = v
		}
	}
	return s
}

// InternalLLMMetaSpecs 返回内部调用策略配置项元数据（系统设置页展示）。
func InternalLLMMetaSpecs() []MetaSpec {
	specs := []MetaSpec{
		{Key: InternalReasoningKey("default"), Category: "InternalLLM", Description: "内部 LLM 调用（判定、摘要、记忆去重、画像、梦境、工作流自愈、视觉）默认 reasoning_effort。auto（默认）= 按用途取内置默认值：判定/分类/评分类为 none（模型不支持 none 时用 low），记忆去重 memory_dedup 为 medium（GLM-5.3 无 medium，按 high 发送），摘要/画像/自愈/视觉为 low；且只在确认 provider 接受该参数时发送（bot 本身配置了 reasoning_effort、模型勾选了 reasoning 能力，或模型为 GLM-5.2 及以上）。provider = 不发送（由 provider 缺省，GLM-5.3 缺省为 max）。其它值（none/minimal/low/medium/high/max）原样发送，并按已知模型词表映射（GLM-5.3 仅接受 low/high/max：none/minimal→low、medium→high）。保存后下一次调用即生效。"},
		{Key: InternalMaxTokensKey("default"), Category: "InternalLLM", Description: "内部 LLM 调用输出上限的默认封顶（含推理 token）。0（默认）= 跟随模型配置的 maxTokens；大于 0 时只会压低模型上限，用于控制成本。被截断的输出会记录 WARN 并按各调用点原有逻辑回退。保存后下一次调用即生效。"},
	}
	for _, p := range llm.InternalPurposes {
		specs = append(specs,
			MetaSpec{Key: InternalReasoningKey(p.Name), Category: "InternalLLM", Description: fmt.Sprintf("%s 的 reasoning_effort（留空 = 继承 %s；auto 时内置默认 %s；provider = 不发送）。", p.Description, InternalReasoningKey("default"), p.DefaultReasoning)},
			MetaSpec{Key: InternalMaxTokensKey(p.Name), Category: "InternalLLM", Description: fmt.Sprintf("%s 的输出上限封顶（0 = 内置默认 %d（0 表示无），再与 %s 取较小者，均为 0 则跟随模型 maxTokens；只会压低模型上限）。", p.Description, p.DefaultMaxTokens, InternalMaxTokensKey("default"))},
		)
	}
	return specs
}

// --- Compaction（会话压缩）配置 ---

// CompactionConfig 描述会话级上下文压缩的全部可调参数（与 llm.CompactionConfig 字段对齐，
// 但定义在 config 包内以避免 config↔llm 循环依赖；调用方负责转换）。
// 这些参数原硬编码在 llm/compaction.go 的 DefaultCompactionConfig()，
// 现集中到配置模块，用户可在前端「系统配置」页修改并持久化（修改后需重启 bot 生效）。
// 未配置的字段自动使用 DefaultCompactionConfig() 的值。
//
// 注意：这是「会话级」压缩预算，与 agent/memory/compactor.go 的「记忆聚类」压缩
// （SimilarityThreshold 等）是两套不同配置，集成时分别处理、避免混淆。
type CompactionConfig struct {
	// MaxTokens 模型上下文长度未知时的回退窗口。0 = 内置 64000。已知 ContextLength 时不用。
	MaxTokens int
	// ReservedTokens 模型上下文长度未知时的回退预留。0 = 内置 20000。
	ReservedTokens int
	// TriggerRatio 自动压缩触发比例（相对模型上下文窗口）。默认 0.75。
	TriggerRatio float64
	// TriggerCap 压缩触发线绝对上限（token）。默认 0 = 不封顶。
	TriggerCap int
	// ReserveRatio 预留比例（系统提示 / 工具定义 / 新回复）。默认 0.08。
	ReserveRatio float64
	// TailTokens 压缩时保留的最近 token 数（不摘要化）。
	TailTokens int
	// TailTurns 保留的最近完整对话轮数。
	TailTurns int
	// MinMessagesToCompact 触发压缩的最小消息数。
	MinMessagesToCompact int
	// SummaryMaxTokens 自动压缩摘要输出上限的运维封顶（含推理 token）。
	// 0 = 跟随模型配置的 maxTokens（ModelDef.MaxTokens）；>0 只能压低模型上限。
	SummaryMaxTokens int
	// SummaryUseLight 自动压缩摘要是否优先走 bot 配置的 Light 模型（默认 true）。
	SummaryUseLight bool
	// ToolOutputThreshold 单个工具输出超过此 token 数在 pruning 阶段被裁剪。
	ToolOutputThreshold int
	// Auto 是否启用自动压缩。
	Auto bool
	// MaxPerRun caps semantic compactions inside one subagent run.
	// 0 uses the built-in default. This does not cap the main agent's session compactor.
	MaxPerRun int
}

// DefaultCompactionConfig 返回会话压缩的默认配置值（对齐 llm.DefaultCompactionConfig 现状）。
// 这是集中后的唯一来源；llm/compaction.go 的 DefaultCompactionConfig() 仅作无配置时的内部兜底，
// 二者应保持同步。
func DefaultCompactionConfig() CompactionConfig {
	return CompactionConfig{
		MaxTokens:            0,
		ReservedTokens:       0,
		TriggerRatio:         0.75,
		TriggerCap:           0, // 0 = 不封顶，保持旧行为
		ReserveRatio:         0.08,
		TailTokens:           8000,
		TailTurns:            2,
		MinMessagesToCompact: 6,
		SummaryMaxTokens:     0, // 0 = follow the model's configured maxTokens
		SummaryUseLight:      true,
		ToolOutputThreshold:  500,
		Auto:                 true,
		MaxPerRun:            0, // 0 = subagent wiring applies the built-in per-run default
	}
}

// GetCompactionConfig 从 Store 读取会话压缩配置，未设置的字段自动填充默认值。
func (b *Builder) GetCompactionConfig() CompactionConfig {
	d := DefaultCompactionConfig()
	return CompactionConfig{
		MaxTokens:            b.store.GetInt(KeyCompactionMaxTokens, d.MaxTokens),
		ReservedTokens:       b.store.GetInt(KeyCompactionReservedTokens, d.ReservedTokens),
		TriggerRatio:         b.store.GetFloat64(KeyCompactionTriggerRatio, d.TriggerRatio),
		TriggerCap:           b.store.GetInt(KeyCompactionTriggerCap, d.TriggerCap),
		ReserveRatio:         b.store.GetFloat64(KeyCompactionReserveRatio, d.ReserveRatio),
		TailTokens:           b.store.GetInt(KeyCompactionTailTokens, d.TailTokens),
		TailTurns:            b.store.GetInt(KeyCompactionTailTurns, d.TailTurns),
		MinMessagesToCompact: b.store.GetInt(KeyCompactionMinMessagesToCompact, d.MinMessagesToCompact),
		SummaryMaxTokens:     b.store.GetInt(KeyCompactionSummaryMaxTokens, d.SummaryMaxTokens),
		SummaryUseLight:      b.store.GetBool(KeyCompactionSummaryUseLight, d.SummaryUseLight),
		ToolOutputThreshold:  b.store.GetInt(KeyCompactionToolOutputThreshold, d.ToolOutputThreshold),
		Auto:                 b.store.GetBool(KeyCompactionAuto, d.Auto),
		MaxPerRun:            b.store.GetInt(KeyCompactionMaxPerRun, d.MaxPerRun),
	}
}

// CompactionMetaSpecs 返回会话压缩配置项的元数据，用于注册到前端设置界面。
func CompactionMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: KeyCompactionMaxTokens, Category: "Compaction", Description: "模型上下文长度未知时的回退窗口（token，0=内置 64000）。模型 ContextLength 已知时忽略本值，触发线改为窗口 × trigger_ratio。"},
		{Key: KeyCompactionReservedTokens, Category: "Compaction", Description: "模型上下文长度未知时的回退预留（token，0=内置 20000）。已知窗口时预留为 max(模型输出上限, 窗口 × reserve_ratio)。"},
		{Key: KeyCompactionTriggerRatio, Category: "Compaction", Description: "自动压缩触发比例，相对模型上下文窗口（默认 0.75）。保存后下一轮对话即生效。"},
		{Key: KeyCompactionTriggerCap, Category: "Compaction", Description: "压缩触发线绝对上限（token，默认 0=不封顶）。超长窗口模型建议设 48000 左右，避免压缩永不触发导致长任务越跑越慢。"},
		{Key: KeyCompactionReserveRatio, Category: "Compaction", Description: "为系统提示、工具定义和新回复预留的比例（默认 0.08，须小于 trigger_ratio）。"},
		{Key: KeyCompactionTailTokens, Category: "Compaction", Description: "压缩时保留的最近 token 数（不被摘要化，默认 8000）。保存后下一轮对话即生效。"},
		{Key: KeyCompactionTailTurns, Category: "Compaction", Description: "压缩时保留的最近完整对话轮数（默认 2）。保存后下一轮对话即生效。"},
		{Key: KeyCompactionMinMessagesToCompact, Category: "Compaction", Description: "触发压缩的最小消息数（默认 6，少于则不压缩）。保存后下一轮对话即生效。"},
		{Key: KeyCompactionSummaryMaxTokens, Category: "Compaction", Description: "自动压缩摘要的输出上限封顶（含推理 token）。0（默认）= 跟随模型配置的 maxTokens；大于 0 时只能压低模型上限。保存后下一轮对话即生效。"},
		{Key: KeyCompactionSummaryUseLight, Category: "Compaction", Description: "自动压缩摘要是否优先使用 bot 配置的 Light（快）模型（默认 true）。关闭后摘要始终走主模型。保存后下一轮对话即生效。"},
		{Key: KeyCompactionToolOutputThreshold, Category: "Compaction", Description: "单个工具输出超过此 token 数（默认 500）在 pruning 阶段被裁剪为占位符。保存后下一轮对话即生效。"},
		{Key: KeyCompactionAuto, Category: "Compaction", Description: "是否启用自动会话压缩（默认 true）。关闭后仅做工具输出裁剪、不再 LLM 摘要。保存后下一轮对话即生效。"},
		{Key: KeyCompactionMaxPerRun, Category: "Compaction", Description: "单个子代理一次运行内的语义压缩次数上限（0=内置默认 8）。连续压缩仍无法收敛时直接失败，避免反复摘要、丢上下文、重读文件空转。主会话压缩不受此上限约束。"},
	}
}

// --- Pipeline 模式配置 ---

// GetPipelineMode 返回指定 bot 的 pipeline 装配模式。
// 优先读取 per-bot 键 bot.<bot_id>.pipeline_mode，缺失时回退全局 pipeline.mode（默认 "standard"）。
// 取值："standard"（默认，完整链路）/ "lurk-only"（只学习不发言）/ "code"（启用 run_code 式代码编排工具）。
// 该模式经由 pipeline.Builder.WithMode 传入装配器，是 stage / tool 花名册的驱动源
// （对应 harness 的 agent preset / agent.cordis.yml 插件清单）。
func (b *Builder) GetPipelineMode(botID string) string {
	if m := b.store.GetString(BotPipelineModeKey(botID), ""); m != "" {
		return m
	}
	return b.store.GetString(KeyPipelineMode, "standard")
}

// GetMemoryBackfillEnabled 读取指定 bot 的回灌开关：per-bot 优先，否则取全局
// memory.backfill.enabled（默认 true）。关闭后即使 tiered 记忆被清空也不会从历史
// chat_messages 回灌（除非显式删除水位线键强制重灌）。
func (b *Builder) GetMemoryBackfillEnabled(botID string) bool {
	return b.store.GetBool(
		BotMemoryBackfillEnabledKey(botID),
		b.store.GetBool(KeyMemoryBackfillEnabled, true),
	)
}

// PipelineModeMetaSpecs 返回 pipeline 模式配置项的元数据。
func PipelineModeMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: KeyPipelineMode, Category: "Pipeline", Description: "全局默认 pipeline 装配模式（默认 standard）。取值 standard / lurk-only / code。可用 bot.<botID>.pipeline_mode 按 bot 覆盖。"},
		{Key: "bot.<botID>.pipeline_mode", Category: "Pipeline", Description: "单 bot 覆盖 pipeline 模式。取值同 pipeline.mode；未设置时回退全局默认值。"},
	}
}

// --- Soul 配置 ---

// SoulConfig 描述 SOUL.md 人格文件的配置。
//
// 约定优于配置：SOUL.md 默认从二进制所在目录自动加载（文件存在即生效），
// 不需要任何开关。此配置仅用于可选的运行时调整。
type SoulConfig struct {
	// ReloadInterval 文件变更检测的轮询间隔。
	// 0 表示禁用热重载（仅在启动时加载一次）。
	// 推荐值：5s ~ 30s。
	ReloadInterval time.Duration `json:"reloadInterval"`

	// PromptDir 额外 prompt 段落目录（可选）。
	// 目录中的 {order}_{name}.md 文件会被加载为额外的 Section。
	// 为空时不加载额外段落。
	PromptDir string `json:"promptDir"`
}

// DefaultSoulConfig 返回 SOUL.md 模块的默认配置值。
func DefaultSoulConfig() SoulConfig {
	return SoulConfig{
		ReloadInterval: 5 * time.Second,
		PromptDir:      "",
	}
}

// GetSoulConfig 从 Store 读取 SOUL.md 配置，未设置的字段自动填充默认值。
func (b *Builder) GetSoulConfig() SoulConfig {
	d := DefaultSoulConfig()
	return SoulConfig{
		ReloadInterval: b.store.GetDuration(KeySoulReloadInterval, d.ReloadInterval),
		PromptDir:      b.store.GetString(KeySoulPromptDir, d.PromptDir),
	}
}

// SoulMetaSpecs 返回 SOUL.md 配置项的元数据，用于 RegisterMany 注册到前端设置界面。
func SoulMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: KeySoulReloadInterval, Category: "Soul", Description: "SOUL.md 文件变更检测轮询间隔（如 5s，0=禁用热重载）。文件位于二进制目录下，存在即生效。"},
		{Key: KeySoulPromptDir, Category: "Soul", Description: "额外 prompt 段落目录（可选，存放 {order}_{name}.md 文件）"},
	}
}

// --- Tools 工具权限策略配置 ---

// ToolPolicyConfig 是从 config.Store 读取工具权限策略的桥接类型。
// 策略以 JSON 形式存储在 tools.<botID>.policy 键中。
//
// 使用方式：
//
//	policyJSON := builder.GetToolPolicyJSON("mybot")
//	policy := tools.ParseToolPolicy(policyJSON)
type ToolPolicyConfig struct {
	// BotID bot 标识符。
	BotID string

	// PolicyJSON 策略的 JSON 字符串（tools.<botID>.policy 的值）。
	PolicyJSON string
}

// GetToolPolicy 读取指定 bot 的工具权限策略 JSON。
// 如果未配置，返回空字符串（表示全部放行）。
func (b *Builder) GetToolPolicy(botID string) ToolPolicyConfig {
	return ToolPolicyConfig{
		BotID:      botID,
		PolicyJSON: b.store.GetString(ToolPolicyKey(botID), ""),
	}
}

// SetToolPolicy 将工具权限策略 JSON 持久化到数据库。
func (b *Builder) SetToolPolicy(ctx context.Context, botID, policyJSON string) error {
	return b.store.Set(ctx, ToolPolicyKey(botID), policyJSON)
}

// ToolPolicyMetaSpecs 返回工具权限策略的元数据说明。
// 注意：实际键名包含 botID（动态），这里仅注册说明性的元数据。
func ToolPolicyMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: "tools.policy", Category: "Tools", Description: "工具黑名单权限策略（JSON）。键格式 tools.<botID>.policy。支持按 channel+chatType 禁用工具，并为特定用户开放白名单。"},
	}
}

// --- Dreaming 配置 ---

// DreamingConfig 描述 per-bot 梦境巩固系统的配置。
type DreamingConfig struct {
	// Enabled 是否启用梦境巩固。
	Enabled bool `json:"enabled"`
	// Schedule cron 调度表达式（默认 "0 3 * * *"，即每天凌晨 3 点）。
	Schedule string `json:"schedule"`
}

// DefaultDreamingConfig 返回梦境巩固的默认配置。
func DefaultDreamingConfig() DreamingConfig {
	return DreamingConfig{
		Enabled:  false,
		Schedule: "0 3 * * *",
	}
}

// GetDreamingConfig 读取指定 Bot 的梦境巩固配置。
// 键格式：bot.<bot_id>.dreaming.enabled / bot.<bot_id>.dreaming.schedule
func (b *Builder) GetDreamingConfig(botID string) DreamingConfig {
	d := DefaultDreamingConfig()
	return DreamingConfig{
		Enabled:  b.store.GetBool(BotDreamingKey(botID, "enabled"), d.Enabled),
		Schedule: b.store.GetString(BotDreamingKey(botID, "schedule"), d.Schedule),
	}
}

// SetDreamingConfig 持久化指定 Bot 的梦境巩固配置。
func (b *Builder) SetDreamingConfig(ctx context.Context, botID string, cfg DreamingConfig) error {
	if err := b.store.Set(ctx, BotDreamingKey(botID, "enabled"), boolStr(cfg.Enabled)); err != nil {
		return err
	}
	if cfg.Schedule != "" {
		return b.store.Set(ctx, BotDreamingKey(botID, "schedule"), cfg.Schedule)
	}
	return nil
}

// DreamingMetaSpecs 返回梦境巩固配置项的元数据。
func DreamingMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: "bot.dreaming.enabled", Category: "Dreaming", Description: "是否启用梦境巩固（后台记忆整理，默认关闭）。键格式 bot.<botID>.dreaming.enabled"},
		{Key: "bot.dreaming.schedule", Category: "Dreaming", Description: "梦境巩固的 cron 调度表达式（默认 0 3 * * *，即每天凌晨 3 点）。键格式 bot.<botID>.dreaming.schedule"},
	}
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// defaultTimezoneName 返回服务器本地时区的 IANA 名称或偏移描述，供前端展示默认值。
// Windows 上 time.Local.String() 返回 "Local"，Zone() 返回缩写（如 CST），
// 都不是有效的 IANA 标识符，所以从 UTC 偏移推算一个可读的固定时区名称。
func defaultTimezoneName() string {
	// 尝试获取 IANA 名称（Linux 上通常有效）
	name, _ := time.Now().Zone()
	if name != "" && name != "Local" && name != "UTC" {
		if _, err := time.LoadLocation(name); err == nil {
			return name
		}
	}
	// 回退：从偏移推算 Etc/GMT 格式
	_, offset := time.Now().Zone()
	if offset == 0 {
		return "UTC"
	}
	hours := offset / 3600
	if offset%3600 == 0 {
		// IANA 的 Etc/GMT 系列符号是反的：Etc/GMT-8 = UTC+8
		if hours > 0 {
			return fmt.Sprintf("Etc/GMT-%d", hours)
		}
		return fmt.Sprintf("Etc/GMT+%d", -hours)
	}
	return "UTC"
}

// ============================================================================
// 配置项元数据聚合 — 供启动时注册和前端设置界面使用
// ============================================================================

// APIMetaSpecs 返回 API 配置项的元数据。
func APIMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: KeyAPIAddr, Category: "API", Description: "HTTP 服务器监听地址（默认 :8080）"},
		{Key: KeyAPICORSOrigins, Category: "API", Description: "允许的 CORS 来源列表（逗号分隔，为空时仅允许 localhost）"},
		{Key: KeyAPICookieSecure, Category: "API", Description: "Cookie 是否仅通过 HTTPS 传输（默认 true）"},
		{Key: KeyChatContextLimit, Category: "API", Description: "LLM 上下文加载的最大历史消息数（默认 20）"},
	}
}

// BotMetaSpecs 返回全局 Bot 配置项的元数据。
func BotMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: KeyBotSystemPrompt, Category: "Bot", Description: "全局系统 prompt 覆盖（可选，优先级低于 SOUL.md）"},
		{Key: KeyBotModel, Category: "Bot", Description: "默认模型名（已被 per-bot LLM 分配取代，仅作回退）"},
		{Key: KeyBotTemperature, Category: "Bot", Description: "采样温度（默认 0.7，0 表示确定性输出）"},
		{Key: KeyBotMaxTokens, Category: "Bot", Description: "最大输出 token 数（默认 4096）"},
		{Key: KeyBotWorkers, Category: "Bot", Description: "Bot 并发 worker 数（默认 4）"},
	}
}

// DBMetaSpecs 返回数据库配置项的元数据。
func DBMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: KeyDBPath, Category: "Database", Description: "SQLite 数据库文件路径（默认 data/thinkbot.db，落在 data 卷）"},
	}
}

// LogMetaSpecs 返回日志配置项的元数据。
func LogMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: KeyLogLevel, Category: "Log", Description: "日志级别：debug / info / warn / error（默认 info）"},
	}
}

// AllMetaSpecs 汇总所有模块的配置项元数据。
func AllMetaSpecs() []MetaSpec {
	var specs []MetaSpec
	specs = append(specs, APIMetaSpecs()...)
	specs = append(specs, BotMetaSpecs()...)
	specs = append(specs, DBMetaSpecs()...)
	specs = append(specs, LogMetaSpecs()...)
	specs = append(specs, WorkflowMetaSpecs()...)
	specs = append(specs, EngagementMetaSpecs()...)
	specs = append(specs, SoulMetaSpecs()...)
	specs = append(specs, WorkspaceMetaSpecs()...)
	specs = append(specs, SystemMetaSpecs()...)
	specs = append(specs, DreamingMetaSpecs()...)
	specs = append(specs, ToolPolicyMetaSpecs()...)
	specs = append(specs, MemoryWindowMetaSpecs()...)
	specs = append(specs, LLMClientMetaSpecs()...)
	specs = append(specs, CompactionMetaSpecs()...)
	specs = append(specs, NotifyMetaSpecs()...)
	specs = append(specs, InternalLLMMetaSpecs()...)
	specs = append(specs, ToolGuardMetaSpecs()...)
	return specs
}

// NotifyMetaSpecs 返回 notify 接口（外部程序 → bot → 主人）配置项的元数据。
func NotifyMetaSpecs() []MetaSpec {
	return []MetaSpec{
		{Key: KeyNotifyEnabled, Category: "Notify", Description: "notify 接口总开关（默认 true；未创建 token 时所有请求 401）"},
		{Key: KeyNotifyListenAddr, Category: "Notify", Description: "非空时 notify 路由只挂在该独立监听器上（如 127.0.0.1:8091），主 API 不再暴露；默认空。改后需重启"},
		{Key: KeyNotifyAllowedCIDRs, Category: "Notify", Description: "允许调用 notify 的来源网段，逗号分隔（默认 loopback + 私网）"},
		{Key: KeyNotifyTrustedProxies, Category: "Notify", Description: "可信反代网段：仅直连对端在此网段时才采信 X-Forwarded-For/X-Real-IP（默认 loopback + 私网）"},
		{Key: KeyNotifyDefaultChannel, Category: "Notify", Description: "默认投递渠道（类型或实例名，默认 telegram）。per-bot：bot.<id>.notify.channel"},
		{Key: KeyNotifyOwnerTarget, Category: "Notify", Description: "主人会话 ID（Telegram 私聊 chat id）；空＝自动取 admin 用户的身份绑定。per-bot：bot.<id>.notify.target"},
		{Key: KeyNotifyDefaultMode, Category: "Notify", Description: "默认模式 bot | raw（默认 bot：由 bot 以自身人格/记忆/主人会话上下文整理后发送；persona 为 bot 的旧别名）。per-bot：bot.<id>.notify.mode"},
		{Key: KeyNotifyAllowTargetOverride, Category: "Notify", Description: "是否允许请求体 target 指定任意会话（默认 false）"},
		{Key: KeyNotifyMaxRequestBytes, Category: "Notify", Description: "请求体字节上限，超出 413（默认 16384）"},
		{Key: KeyNotifyMaxTitleChars, Category: "Notify", Description: "标题字符上限，超出截断（默认 200）"},
		{Key: KeyNotifyMaxBodyChars, Category: "Notify", Description: "正文字符上限，超出截断（默认 3000）"},
		{Key: KeyNotifyRateLimit, Category: "Notify", Description: "info/warn 限流「次数/时长」，按 token+bot+source 计（默认 20/1h）"},
		{Key: KeyNotifyRateLimitCritical, Category: "Notify", Description: "critical 独立限流预算（默认 60/1h）"},
		{Key: KeyNotifyDedupWindow, Category: "Notify", Description: "去重窗口（默认 30m，0 关闭）"},
		{Key: KeyNotifyBotTimeout, Category: "Notify", Description: "bot 模式 LLM 超时（默认 60s，上限 80s；超时 / 失败回落 raw）。旧名 notify.persona_timeout 仍可用"},
		{Key: KeyNotifyBotMaxChars, Category: "Notify", Description: "bot 模式输出字符上限（默认 1000）。旧名 notify.persona_max_chars 仍可用"},
		{Key: KeyNotifyBotMaxTokens, Category: "Notify", Description: "bot 模式 max_tokens 的额外封顶：在内部调用策略（llm.internal_max_tokens.notify / .default，再无则模型 maxTokens）之上再压低；0（默认）= 不额外封顶，>0 只能调低。reasoning_effort 见 llm.internal_reasoning.notify。旧名 notify.persona_max_tokens 仍可用"},
		{Key: KeyNotifyBotHistoryMessages, Category: "Notify", Description: "bot 模式带入的主人会话近期消息条数（默认 6，只用于语气；0＝不带历史）"},
		{Key: KeyNotifyRecordHistory, Category: "Notify", Description: "投递成功后写入主人会话历史（默认 true）"},
	}
}

// GlobalMetaSpecs 仅返回适合在系统设置页面展示的全局配置项。
// 排除 Bot / Soul / Dreaming / ToolPolicy 等 per-bot 配置，
// 以及 Database / Workspace 等需要重启才生效的基础设施配置。
// 记忆窗口（MemoryWindow）、会话压缩（Compaction）、未回应节奏（unanswered_*）
// 在下一轮对话/召回/判定现取。LLM 客户端超时/重试仍在创建 Provider 时固化。
// 注意：max_tokens 不在此列——它跟随「模型」而非全局/bot，由各 ModelDef.MaxTokens
// （provider 模型配置页的每模型 maxTokens 字段）独立设置。
func GlobalMetaSpecs() []MetaSpec {
	return append(append(append(append(append(append(SystemMetaSpecs(), MemoryWindowMetaSpecs()...),
		LLMClientMetaSpecs()...), CompactionMetaSpecs()...),
		engagementUnansweredMetaSpecs()...), InternalLLMMetaSpecs()...),
		sandboxResourceMetaSpecs()...)
}

// sandboxResourceMetaSpecs 系统设置页展示的沙箱资源上限项。
//
// 刻意只放资源配额，不整包引入 WorkspaceMetaSpecs()：后者还包含镜像名、后端选择
// 与 channel 密钥，改错会直接让 bot 容器起不来或动到凭据入口，不适合出现在这张
// 通用配置页上。沙箱侧的 CPU 上限属于「这台机器愿意分多少给 bot」的宿主级决策，
// 与内存（per-bot，在 bot 详情页改）并列，放这里最直观。
func sandboxResourceMetaSpecs() []MetaSpec {
	out := make([]MetaSpec, 0, 1)
	for _, spec := range WorkspaceMetaSpecs() {
		if spec.Key == KeySandboxCPULimit {
			out = append(out, spec)
		}
	}
	return out
}

// engagementUnansweredMetaSpecs 系统设置页展示的主动参与「未回应」节奏项。
func engagementUnansweredMetaSpecs() []MetaSpec {
	out := make([]MetaSpec, 0, 2)
	for _, spec := range EngagementMetaSpecs() {
		switch spec.Key {
		case KeyEngagementUnansweredSilence, KeyEngagementUnansweredEpisodeBoundary:
			out = append(out, spec)
		}
	}
	return out
}

// DefaultMap 返回所有配置项的默认值映射，供前端设置界面填充空值。
func DefaultMap() map[string]string {
	return map[string]string{
		// API
		KeyAPIAddr:          ":8080",
		KeyAPICORSOrigins:   "",
		KeyAPICookieSecure:  "true",
		KeyChatContextLimit: "20",
		// Bot
		KeyBotSystemPrompt: "",
		KeyBotModel:        "",
		KeyBotTemperature:  "0.7",
		KeyBotMaxTokens:    "4096",
		KeyBotWorkers:      "4",
		// Database
		KeyDBPath: "data/thinkbot.db",
		// Log
		KeyLogLevel: "info",
		// System
		KeySystemTimezone: defaultTimezoneName(),
		// Workflow
		KeyWorkflowMaxParallel:      "3",
		KeyWorkflowMaxRetries:       "2",
		KeyWorkflowMaxIterations:    "3",
		KeyWorkflowRetryInitialMS:   "500",
		KeyWorkflowRetryMaxMS:       "10000",
		KeyWorkflowScheduleInterval: "200",
		KeyWorkflowAnalyzerTemp:     "0.3",
		// 需求分析器输出长度 cap（针对「生成 DAG JSON」这一具体任务的输出上限）。
		//
		// 注意：这是「思考 + 正文」共享的总输出预算，不是「正文可用长度」。
		// 思考型模型（GLM-4.6+ 服务端默认开启 thinking、o 系列、Claude thinking 等）
		// 的 reasoning 内容同样从 max_tokens 里扣，且会先于正文产出。
		// 曾经设为 8192 导致真实故障：思考吃掉大半预算后，DAG JSON 写到一半被硬截断，
		// 解析报 "unexpected end of JSON input"，5 次重试全挂、workflow 直接 failed。
		// 因此这里必须按「思考预算 + JSON 正文」之和留足余量：DAG JSON 本身通常数 KB，
		// 32768 可覆盖复杂需求下的长思考，同时仍远低于模型 128K 上限，不会浪费预算。
		// 留空/0 时回退到当前模型 ModelDef.MaxTokens（真实能力值，如 glm-5.2=128K）。
		KeyWorkflowAnalyzerStuckTimeout: "180",
		KeyWorkflowAnalyzerMaxDuration:  fmt.Sprintf("%d", defaultAnalyzerMaxDurationMS),
		KeyWorkflowGoalMaxIterations:    "5",
		KeyWorkflowReviewTimeoutMS:      fmt.Sprintf("%d", defaultReviewTimeoutMS),
		KeyWorkflowSerializeWrites:      "true",
		// Engagement
		KeyEngagementEnabled:                   "false",
		KeyEngagementReplyProbability:          "0.15",
		KeyEngagementRateLimitCapacity:         "3",
		KeyEngagementRateLimitInterval:         "1h",
		KeyEngagementBackoffBaseSeconds:        "10",
		KeyEngagementBackoffCapSeconds:         "300",
		KeyEngagementBackoffStartCount:         "3",
		KeyEngagementBurstInterval:             "5",
		KeyEngagementWaitTimeout:               "30",
		KeyEngagementBackoffBypass:             "0",
		KeyEngagementThreshold:                 "0",
		KeyEngagementUnansweredSilence:         "3m",
		KeyEngagementUnansweredEpisodeBoundary: "5h",
		// Soul
		KeySoulReloadInterval: "5s",
		// Workspace
		KeyWorkspaceDir:   "data/workspaces",
		KeySandboxBackend: "auto",
		// Keep this display default in sync with sandbox.DefaultConfig().Image:
		// the real runtime default is "builtin" (self-built channel image).
		KeySandboxImage:                   "builtin",
		KeySandboxRequireDocker:           "true",
		KeySandboxTimeout:                 "0",
		KeySandboxStuckTimeout:            "300",
		KeySandboxBrowserHandshakeTimeout: "3m",
		// 后台交互式会话。数值必须与 sandbox.DefaultSessionConfig() 一致；
		// 运行时以 sandboxConfigWithMemoryLimit / StartBot 两处读取为准。
		KeySandboxSessionIdleTTL:            "900",
		KeySandboxSessionMaxPerBot:          "4",
		KeySandboxSessionMaxTotal:           "32",
		KeySandboxSessionHealthWindow:       "5000",
		KeySandboxSessionStableWindow:       "120",
		KeySandboxSessionRawBuffer:          "1048576",
		KeySandboxSessionAutoUpgradeWindow:  "2500",
		KeySandboxSessionAutoUpgradeMaxWait: "8000",
		KeySandboxSessionWatchWaitMax:       "30000",
		// Dreaming
		"bot.dreaming.enabled":  "false",
		"bot.dreaming.schedule": "0 3 * * *",
		// MemoryWindow
		KeyMemoryWindowMaxContextTokens:  "1000000",
		KeyMemoryWindowReservedTokens:    "2000",
		KeyMemoryWindowOutputReserve:     "128000",
		KeyMemoryWindowBudgetRatio:       "0.15",
		KeyMemoryWindowMaxMemoryTokens:   "4096",
		KeyMemoryWindowCompressThreshold: "0.8",
		// LLM 客户端可靠性
		KeyLLMClientTimeoutSeconds:   "1200",
		KeyLLMMaxRetries:             "4",
		KeyLLMRetryInitialMS:         "2000",
		KeyLLMRetryFactor:            "2.0",
		KeyLLMRetryMaxMS:             "30000",
		KeyLLMRetryJitter:            "true",
		KeyLLMRateLimitCooldownMS:    "8000",
		KeyLLMRateLimitMaxCooldownMS: "60000",
		KeyLLMMinRequestIntervalMS:   "150",
		// Compaction 会话压缩
		KeyCompactionMaxTokens:            "0",
		KeyCompactionReservedTokens:       "0",
		KeyCompactionTriggerRatio:         "0.75",
		KeyCompactionTriggerCap:           "0",
		KeyCompactionReserveRatio:         "0.08",
		KeyCompactionTailTokens:           "8000",
		KeyCompactionTailTurns:            "2",
		KeyCompactionMinMessagesToCompact: "6",
		KeyCompactionSummaryMaxTokens:     "0",
		KeyCompactionSummaryUseLight:      "true",
		KeyCompactionToolOutputThreshold:  "500",
		KeyCompactionAuto:                 "true",
		KeyCompactionMaxPerRun:            "0",
		// Notify
		KeyNotifyEnabled:             "true",
		KeyNotifyListenAddr:          "",
		KeyNotifyAllowedCIDRs:        DefaultNotifyCIDRs,
		KeyNotifyTrustedProxies:      DefaultNotifyCIDRs,
		KeyNotifyDefaultChannel:      "telegram",
		KeyNotifyOwnerTarget:         "",
		KeyNotifyDefaultMode:         "bot",
		KeyNotifyAllowTargetOverride: "false",
		KeyNotifyMaxRequestBytes:     "16384",
		KeyNotifyMaxTitleChars:       "200",
		KeyNotifyMaxBodyChars:        "3000",
		KeyNotifyRateLimit:           "20/1h",
		KeyNotifyRateLimitCritical:   "60/1h",
		KeyNotifyDedupWindow:         "30m",
		KeyNotifyBotTimeout:          "60s",
		KeyNotifyBotMaxChars:         "1000",
		KeyNotifyBotMaxTokens:        "0",
		KeyNotifyBotHistoryMessages:  "6",
		KeyNotifyRecordHistory:       "true",

		// 内部 LLM 调用策略（per-purpose 键留空 / 0 = 继承 default）
		KeyInternalReasoningPrefix + "default": "auto",
		KeyInternalMaxTokensPrefix + "default": "0",
	}
}

// DefaultNotifyCIDRs notify.allowed_cidrs / notify.trusted_proxies 的默认值：loopback + 私网。
const DefaultNotifyCIDRs = "127.0.0.0/8,::1/128,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,fc00::/7"
