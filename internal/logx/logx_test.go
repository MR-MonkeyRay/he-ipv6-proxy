package logx

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/MR-MonkeyRay/he-ipv6-proxy/internal/config"
)

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func TestWritesToConfiguredFileAndRestrictsPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "log")
	sink, err := Open(config.LogConfig{Level: "info", Dir: dir, File: "he-ipv6-proxy.log"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	sink.Logger().Info("request", "status", 200)
	sink.Logger().Debug("hidden at info level")
	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if want := filepath.Join(dir, "he-ipv6-proxy.log"); sink.Path() != want {
		t.Errorf("Path() = %q, want %q", sink.Path(), want)
	}
	fi, err := os.Stat(sink.Path())
	if err != nil {
		t.Fatalf("stat %s: %v", sink.Path(), err)
	}
	if fi.Mode().Perm()&0o007 != 0 {
		t.Errorf("log file mode = %04o, want no world permissions", fi.Mode().Perm())
	}

	got := readFile(t, sink.Path())
	if !strings.Contains(got, "msg=request") || !strings.Contains(got, "status=200") {
		t.Errorf("log file misses the record:\n%s", got)
	}
	if strings.Contains(got, "hidden at info level") {
		t.Errorf("debug record reached an info-level file:\n%s", got)
	}
}

func TestReopenWritesToTheNewFile(t *testing.T) {
	dir := t.TempDir()
	cfg := config.LogConfig{Level: "info", Dir: dir, File: "he-ipv6-proxy.log"}
	sink, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer sink.Close()
	sink.Logger().Info("before rotation")

	// What logrotate does between its two moves.
	rotated := filepath.Join(dir, "he-ipv6-proxy.log.1")
	if err := os.Rename(cfg.Path(), rotated); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := sink.Reopen(); err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	sink.Logger().Info("after rotation")

	if got := readFile(t, rotated); !strings.Contains(got, "before rotation") || strings.Contains(got, "after rotation") {
		t.Errorf("rotated file holds the wrong lines:\n%s", got)
	}
	got := readFile(t, cfg.Path())
	if !strings.Contains(got, "after rotation") || strings.Contains(got, "before rotation") {
		t.Errorf("reopened file holds the wrong lines:\n%s", got)
	}
}

func TestReopenAfterCloseFailsAndConcurrentReopenIsSafe(t *testing.T) {
	dir := t.TempDir()
	cfg := config.LogConfig{Level: "info", Dir: dir, File: "he-ipv6-proxy.log"}
	sink, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				sink.Logger().Info("concurrent", "worker", id, "iter", j)
				_ = sink.Reopen()
			}
		}(i)
	}
	wg.Wait()

	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := sink.Reopen(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Reopen after Close = %v, want os.ErrClosed", err)
	}
}

func TestLogInjectionControlCharsAreEscapedSingleLine(t *testing.T) {
	dir := t.TempDir()
	cfg := config.LogConfig{Level: "info", Dir: dir, File: "he-ipv6-proxy.log"}
	sink, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	sink.Logger().Info("request", "target", "evil.example\r\nlevel=INFO msg=forged\x1b[31m")
	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	got := strings.TrimRight(readFile(t, cfg.Path()), "\n")
	lines := strings.Split(got, "\n")
	if len(lines) != 1 {
		t.Fatalf("expected exactly 1 physical log line, got %d:\n%s", len(lines), got)
	}
	if strings.Contains(got, "\r") || strings.Contains(got, "\x1b") {
		t.Errorf("raw control characters were written unescaped:\n%q", got)
	}
}

func TestFileLoggingDisabled(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "log")
	for _, cfg := range []config.LogConfig{
		{Level: "info"},
		{Level: "info", Dir: dir},
		{Level: "info", File: "he-ipv6-proxy.log"},
	} {
		sink, err := Open(cfg)
		if err != nil {
			t.Fatalf("Open(%+v): %v", cfg, err)
		}
		sink.Logger().Info("stdout only")
		if sink.Path() != "" {
			t.Errorf("Open(%+v).Path() = %q, want empty", cfg, sink.Path())
		}
		if err := sink.Reopen(); err != nil {
			t.Errorf("Reopen(%+v): %v", cfg, err)
		}
		if err := sink.Close(); err != nil {
			t.Errorf("Close(%+v): %v", cfg, err)
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("disabled file logging created %s (err = %v)", dir, err)
	}
}
