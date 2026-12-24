package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ============================================================================
// Per-bot MCP 配置持久化 — data/mcp/{botId}/servers.json
//
// Admin UI（api/handler_bot_mcp.go）与 bot 可调用工具共用此存储。
// 运行时 Manager 通过 LoadBotServers + UpsertServer 热挂载；仅写文件不挂载
// 会导致「保存成功但工具列表不刷新，重启后才出现」的 bug。
// ============================================================================

// BotServerEntry 是写入 servers.json 的 MCP 服务器实体（与 Admin UI 字段对齐）。
type BotServerEntry struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Type      string            `json:"type"` // "stdio" | "http" | "sse"
	Command   string            `json:"command"`
	Args      []string          `json:"args"`
	Env       map[string]string `json:"env"`
	Cwd       string            `json:"cwd"`
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers"`
	Enabled   bool              `json:"enabled"`
	Status    string            `json:"status"` // "draft" | "running" | "disabled" | "error"
	CreatedAt string            `json:"createdAt"`
	UpdatedAt string            `json:"updatedAt"`
}

const (
	botStoreDirMode  os.FileMode = 0o700
	botStoreFileMode os.FileMode = 0o600
)

// botStoreBaseDir 返回 per-bot MCP 配置的根目录。
func botStoreBaseDir() string {
	return filepath.Join("data", "mcp")
}

// validateBotIDSegment 校验 botID 为合法的单层文件名段，拒绝空值、纯空白、"."、".." 及任何路径分隔符或空字节，
// 防止通过构造恶意 botID 逃逸出 data/mcp/ 目录读写或修改外部文件权限。
func validateBotIDSegment(botID string) error {
	if strings.TrimSpace(botID) == "" || botID == "." || botID == ".." || strings.ContainsAny(botID, "/\\\x00") || filepath.Base(botID) != botID {
		return fmt.Errorf("mcp: invalid bot id %q", botID)
	}
	return nil
}

// BotStoreFile 返回 Bot 的 MCP 服务器配置文件路径。
func BotStoreFile(botID string) string {
	seg := botID
	if validateBotIDSegment(seg) != nil {
		seg = filepath.Base(strings.NewReplacer("/", "_", "\\", "_", "\x00", "_", "..", "_").Replace(seg))
		if seg == "" || seg == "." || seg == ".." {
			seg = "_invalid_"
		}
	}
	return filepath.Join(botStoreBaseDir(), seg, "servers.json")
}

// chmodNonSymlink 在路径存在且非符号链接时收紧其权限。
// 对齐 NOCA private_unix.go 思路：绝不跟随符号链接修改外部文件权限。
func chmodNonSymlink(path string, mode os.FileMode) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if info.Mode().Perm() == mode {
		return nil
	}
	return os.Chmod(path, mode)
}

// TightenBotPermissions 收紧单个 bot 的 MCP 配置目录及 servers.json 权限
// （目录 0700、文件 0600），跳过符号链接。文件或目录不存在时返回 nil。
func TightenBotPermissions(botID string) error {
	if err := validateBotIDSegment(botID); err != nil {
		return err
	}
	var errs []string
	if err := chmodNonSymlink(botStoreBaseDir(), botStoreDirMode); err != nil {
		errs = append(errs, err.Error())
	}
	path := BotStoreFile(botID)
	if err := chmodNonSymlink(filepath.Dir(path), botStoreDirMode); err != nil {
		errs = append(errs, err.Error())
	}
	if err := chmodNonSymlink(path, botStoreFileMode); err != nil {
		errs = append(errs, err.Error())
	}
	if len(errs) > 0 {
		return fmt.Errorf("mcp: tighten permissions for bot %s: %s", botID, strings.Join(errs, "; "))
	}
	return nil
}

// TightenBotStorePermissions 扫描存量 data/mcp/*/servers.json 及其父目录并收紧权限
// （目录 0700、文件 0600），用于进程启动时修复历史宽权限文件。跳过符号链接。
func TightenBotStorePermissions() error {
	return tightenBotStorePermissionsAt(botStoreBaseDir())
}

func tightenBotStorePermissionsAt(baseDir string) error {
	info, err := os.Lstat(baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil
	}
	var errs []string
	if err := chmodNonSymlink(baseDir, botStoreDirMode); err != nil {
		errs = append(errs, err.Error())
	}
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		subDir := filepath.Join(baseDir, entry.Name())
		subInfo, err := os.Lstat(subDir)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		if subInfo.Mode()&os.ModeSymlink != 0 || !subInfo.IsDir() {
			continue
		}
		if err := chmodNonSymlink(subDir, botStoreDirMode); err != nil {
			errs = append(errs, err.Error())
		}
		filePath := filepath.Join(subDir, "servers.json")
		if err := chmodNonSymlink(filePath, botStoreFileMode); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("mcp: tighten bot store permissions: %s", strings.Join(errs, "; "))
	}
	return nil
}

// LoadBotServers 从文件加载 MCP 服务器列表。文件不存在时返回空切片。
func LoadBotServers(botID string) ([]BotServerEntry, error) {
	if err := validateBotIDSegment(botID); err != nil {
		return nil, err
	}
	path := BotStoreFile(botID)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var servers []BotServerEntry
	if err := json.Unmarshal(data, &servers); err != nil {
		return nil, err
	}
	return servers, nil
}

// SaveBotServers 将 MCP 服务器列表保存到文件（0700 目录 + 0600 原子落盘）。
func SaveBotServers(botID string, servers []BotServerEntry) error {
	if err := validateBotIDSegment(botID); err != nil {
		return err
	}
	path := BotStoreFile(botID)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, botStoreDirMode); err != nil {
		return err
	}
	// MkdirAll 不会修改已存在目录的权限，显式收紧父目录与根目录。
	_ = chmodNonSymlink(botStoreBaseDir(), botStoreDirMode)
	if err := chmodNonSymlink(dir, botStoreDirMode); err != nil {
		return err
	}
	if servers == nil {
		servers = []BotServerEntry{}
	}
	data, err := json.MarshalIndent(servers, "", "  ")
	if err != nil {
		return err
	}
	// 使用同目录临时文件（0600）+ Rename 原子写盘，避免覆写存量 0644 文件时残留宽权限，
	// 也防止进程崩溃时留下半截 JSON。
	tmp, err := os.CreateTemp(dir, ".servers-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(botStoreFileMode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return chmodNonSymlink(path, botStoreFileMode)
}

// NormalizeTransport 将 UI/配置中的 type 映射为 Manager 支持的 transport。
// "sse" 走 http 传输（HTTP transport 已能解析 text/event-stream）。
func NormalizeTransport(tp string) string {
	switch strings.ToLower(strings.TrimSpace(tp)) {
	case "http", "sse":
		return "http"
	case "stdio", "":
		return "stdio"
	default:
		return strings.ToLower(strings.TrimSpace(tp))
	}
}

// EnvMapToSlice 将 map 环境变量转为 "KEY=VALUE" 切片。
func EnvMapToSlice(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		if k == "" {
			continue
		}
		out = append(out, k+"="+v)
	}
	return out
}

// ToServerConfig 将持久化条目转为运行时 ServerConfig。
func (e BotServerEntry) ToServerConfig() ServerConfig {
	args := e.Args
	if args == nil {
		args = []string{}
	}
	return ServerConfig{
		Name:      e.Name,
		Transport: NormalizeTransport(e.Type),
		Command:   e.Command,
		Args:      args,
		Env:       EnvMapToSlice(e.Env),
		Cwd:       e.Cwd,
		URL:       e.URL,
		Headers:   e.Headers,
		Enabled:   e.Enabled && e.ReadyToConnect(),
	}
}

// ReadyToConnect 判断配置是否足够发起连接（避免 draft 空壳去 spawn 失败进程）。
func (e BotServerEntry) ReadyToConnect() bool {
	tp := NormalizeTransport(e.Type)
	switch tp {
	case "http":
		return strings.TrimSpace(e.URL) != ""
	default: // stdio
		return strings.TrimSpace(e.Command) != ""
	}
}

// DeriveStatus 根据 enabled / 就绪态 / 连接结果推导 status 字段。
func DeriveStatus(enabled, ready, connected bool, connectErr error) string {
	if !enabled {
		return "disabled"
	}
	if !ready {
		return "draft"
	}
	if connectErr != nil {
		return "error"
	}
	if connected {
		return "running"
	}
	return "draft"
}

// NowRFC3339 返回 UTC RFC3339 时间戳（供条目 CreatedAt/UpdatedAt 使用）。
func NowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339)
}

// ValidateServerName 校验服务器名是否可用作工具前缀。
func ValidateServerName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("mcp: server name is required")
	}
	if strings.ContainsAny(name, " \t\n/") {
		return fmt.Errorf("mcp: server name must not contain whitespace or '/'")
	}
	if strings.EqualFold(name, "browser") {
		return fmt.Errorf("mcp: server name %q is reserved", name)
	}
	return nil
}

// sensitiveConfigKeySegments 是凭据类键名的判定词表。命中即认为该键的值
// 属于票据，不应原文落盘或经读取接口回显，应改用 {{secret:name}} 占位符引用。
//
// 采用「按非字母数字切词后精确匹配」而非裸 substring：避免把 monkey / author /
// TOKENIZERS_PARALLELISM 之类普通键误判为敏感（"key"/"auth"/"token" 作子串会误伤）。
var sensitiveConfigKeySegments = map[string]bool{
	"authorization": true, "auth": true, "token": true, "secret": true,
	"password": true, "passwd": true, "pwd": true,
	"credential": true, "credentials": true, "bearer": true,
	"cookie": true, "private": true, "key": true,
}

// sensitiveConfigKeyJoinWords 兜底驼峰/连写键名（切词后不独立成段的情况），
// 例如 myApiKey、accessToken。这些词足够独特，作子串不会误伤常见普通键。
var sensitiveConfigKeyJoinWords = []string{
	"apikey", "accesskey", "secretkey", "authtoken", "accesstoken",
}

// IsSensitiveConfigKey 判定一个 MCP env / header 键名是否承载凭据，大小写不敏感。
// 供工具路径硬闸（addMCPServerForTool）与 bot MCP 管理接口读取掩码共用，
// 保证「哪些字段算敏感」两处口径一致。
func IsSensitiveConfigKey(key string) bool {
	if key == "" {
		return false
	}
	lower := strings.ToLower(key)
	for _, w := range sensitiveConfigKeyJoinWords {
		if strings.Contains(lower, w) {
			return true
		}
	}
	for _, seg := range strings.FieldsFunc(lower, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	}) {
		if sensitiveConfigKeySegments[seg] {
			return true
		}
	}
	return false
}
