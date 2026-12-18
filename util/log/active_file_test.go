package log

import "testing"

func TestActiveLogFilePrefersConsoleAndClearsWhenUnset(t *testing.T) {
	logFileMu.Lock()
	prev := append([]string(nil), configuredLogFiles...)
	logFileMu.Unlock()
	t.Cleanup(func() {
		logFileMu.Lock()
		configuredLogFiles = prev
		logFileMu.Unlock()
	})

	rememberFileOutputs([]Output{
		File("/var/log/app", "thinkbot"),
		ConsoleFile("/var/log/app", "thinkbot.console"),
	})
	if got := ActiveLogFile(); got != "/var/log/app/thinkbot.console.log" {
		t.Fatalf("active log=%s, want the console file", got)
	}
	rememberFileOutputs(nil)
	if got := ActiveLogFile(); got != "" {
		t.Fatalf("unconfigured log=%s, want empty", got)
	}
}
