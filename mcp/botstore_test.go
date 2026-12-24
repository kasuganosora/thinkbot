package mcp

import (
	"os"
	"testing"
)

func TestBotStore_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	// BotStoreFile is relative to CWD; chdir into temp.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })

	botID := "bot-test-1"
	entries := []BotServerEntry{{
		ID:      "mcp-1",
		Name:    "filesystem",
		Type:    "stdio",
		Command: "npx",
		Args:    []string{"-y", "@modelcontextprotocol/server-filesystem", "."},
		Env:     map[string]string{"FOO": "bar"},
		Enabled: true,
		Status:  "draft",
	}}
	if err := SaveBotServers(botID, entries); err != nil {
		t.Fatalf("SaveBotServers: %v", err)
	}
	path := BotStoreFile(botID)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected file at %s: %v", path, err)
	}
	loaded, err := LoadBotServers(botID)
	if err != nil {
		t.Fatalf("LoadBotServers: %v", err)
	}
	if len(loaded) != 1 || loaded[0].Name != "filesystem" || loaded[0].Env["FOO"] != "bar" {
		t.Fatalf("unexpected loaded: %+v", loaded)
	}

	// missing bot → empty
	empty, err := LoadBotServers("no-such-bot")
	if err != nil || empty != nil {
		t.Fatalf("expected nil,nil for missing, got %v %v", empty, err)
	}
}

func TestBotServerEntry_ToServerConfig(t *testing.T) {
	e := BotServerEntry{
		Name:    "remote",
		Type:    "sse",
		URL:     "https://example.com/sse",
		Headers: map[string]string{"Authorization": "Bearer x"},
		Enabled: true,
	}
	cfg := e.ToServerConfig()
	if cfg.Transport != "http" {
		t.Fatalf("sse should map to http transport, got %q", cfg.Transport)
	}
	if !cfg.Enabled {
		t.Fatal("expected enabled")
	}
	if cfg.Headers["Authorization"] != "Bearer x" {
		t.Fatal("headers not copied")
	}

	draft := BotServerEntry{Name: "x", Type: "stdio", Enabled: true}
	if draft.ToServerConfig().Enabled {
		t.Fatal("draft without command must not be Enabled in runtime config")
	}
}

func TestValidateServerName(t *testing.T) {
	if err := ValidateServerName("browser"); err == nil {
		t.Fatal("browser must be reserved")
	}
	if err := ValidateServerName("bad name"); err == nil {
		t.Fatal("whitespace must be rejected")
	}
	if err := ValidateServerName("ok_server"); err != nil {
		t.Fatal(err)
	}
}

func TestDeriveStatus(t *testing.T) {
	if got := DeriveStatus(false, true, false, nil); got != "disabled" {
		t.Fatalf("got %s", got)
	}
	if got := DeriveStatus(true, false, false, nil); got != "draft" {
		t.Fatalf("got %s", got)
	}
	if got := DeriveStatus(true, true, true, nil); got != "running" {
		t.Fatalf("got %s", got)
	}
	if got := DeriveStatus(true, true, false, os.ErrNotExist); got != "error" {
		t.Fatalf("got %s", got)
	}
}

func TestIsSensitiveConfigKey(t *testing.T) {
	sensitive := []string{
		"Authorization", "authorization", "X-API-Key", "API_KEY", "apiKey",
		"X-Auth-Token", "ACCESS_TOKEN", "token", "SECRET", "MY_SECRET",
		"DB_PASSWORD", "passwd", "pwd", "CLIENT_SECRET", "credential",
		"Proxy-Authorization", "Bearer", "Set-Cookie", "PRIVATE_KEY",
		"myApiKey", "accessToken", "secretKey", "authToken",
	}
	for _, k := range sensitive {
		if !IsSensitiveConfigKey(k) {
			t.Errorf("expected sensitive: %q", k)
		}
	}

	plain := []string{
		"Content-Type", "Accept", "User-Agent", "NODE_ENV", "PATH",
		"monkey", "author", "keyboard", "TOKENIZERS_PARALLELISM",
		"X-Request-Id", "TIMEOUT", "LANG", "",
	}
	for _, k := range plain {
		if IsSensitiveConfigKey(k) {
			t.Errorf("expected NOT sensitive: %q", k)
		}
	}
}

func TestBotStore_PermissionsAndTighten(t *testing.T) {
	dir := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })

	// 1. Fresh SaveBotServers creates 0700 directories and 0600 file.
	if err := SaveBotServers("bot-new", []BotServerEntry{{Name: "srv", Type: "stdio", Command: "echo"}}); err != nil {
		t.Fatalf("SaveBotServers: %v", err)
	}
	for _, d := range []string{"data/mcp", "data/mcp/bot-new"} {
		info, err := os.Stat(d)
		if err != nil {
			t.Fatalf("stat %s: %v", d, err)
		}
		if got := info.Mode().Perm(); got != 0o700 {
			t.Errorf("dir %s mode = %04o, want 0700", d, got)
		}
	}
	if info, err := os.Stat(BotStoreFile("bot-new")); err != nil {
		t.Fatalf("stat servers.json: %v", err)
	} else if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("file mode = %04o, want 0600", got)
	}

	// 2. Pre-existing wide-permission directories and files are tightened by SaveBotServers.
	legacyDir := "data/mcp/bot-overwrite"
	legacyFile := legacyDir + "/servers.json"
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod("data/mcp", 0o755)
	_ = os.Chmod(legacyDir, 0o755)
	if err := os.WriteFile(legacyFile, []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(legacyFile, 0o644)

	if err := SaveBotServers("bot-overwrite", []BotServerEntry{{Name: "srv2", Type: "http", URL: "https://example.com"}}); err != nil {
		t.Fatalf("SaveBotServers overwrite: %v", err)
	}
	if info, err := os.Stat(legacyDir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("overwritten dir mode = %04o (err=%v), want 0700", info.Mode().Perm(), err)
	}
	if info, err := os.Stat(legacyFile); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("overwritten file mode = %04o (err=%v), want 0600", info.Mode().Perm(), err)
	}

	// 3. Startup TightenBotStorePermissions tightens legacy bots and skips symlinks.
	existingDir := "data/mcp/bot-legacy"
	existingFile := existingDir + "/servers.json"
	if err := os.MkdirAll(existingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod("data/mcp", 0o755)
	_ = os.Chmod(existingDir, 0o755)
	if err := os.WriteFile(existingFile, []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(existingFile, 0o644)

	// External symlink target must NOT have its permissions modified.
	extFile := dir + "/external.json"
	if err := os.WriteFile(extFile, []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(extFile, 0o644)
	linkBotDir := "data/mcp/bot-link"
	if err := os.MkdirAll(linkBotDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extFile, linkBotDir+"/servers.json"); err != nil {
		t.Fatal(err)
	}

	if err := TightenBotStorePermissions(); err != nil {
		t.Fatalf("TightenBotStorePermissions: %v", err)
	}
	for _, d := range []string{"data/mcp", existingDir, linkBotDir} {
		if info, err := os.Stat(d); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("tightened dir %s mode = %04o (err=%v), want 0700", d, info.Mode().Perm(), err)
		}
	}
	if info, err := os.Stat(existingFile); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("tightened file mode = %04o (err=%v), want 0600", info.Mode().Perm(), err)
	}
	if info, err := os.Stat(extFile); err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("symlink target mode changed to %04o (err=%v), want 0644 untouched", info.Mode().Perm(), err)
	}
}

func TestBotStore_RejectsPathTraversal(t *testing.T) {
	dir := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })

	badIDs := []string{"", ".", "..", "../escape", "foo/bar", `foo\bar`, "bot\x00id"}
	for _, bad := range badIDs {
		if err := SaveBotServers(bad, []BotServerEntry{{Name: "srv", Type: "stdio", Command: "echo"}}); err == nil {
			t.Errorf("SaveBotServers(%q) unexpectedly succeeded", bad)
		}
		if _, err := LoadBotServers(bad); err == nil {
			t.Errorf("LoadBotServers(%q) unexpectedly succeeded", bad)
		}
		if err := TightenBotPermissions(bad); err == nil {
			t.Errorf("TightenBotPermissions(%q) unexpectedly succeeded", bad)
		}
	}
	if _, err := os.Stat(dir + "/escape"); !os.IsNotExist(err) {
		t.Fatalf("expected no escaped directory outside data/mcp, stat err=%v", err)
	}
}

