package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTestConfig(t *testing.T, extra string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.toml")
	body := `
[server]
listen = "127.0.0.1:0"

[network]
ipv6_pool = "2001:db8:abcd::/64"

[auth]
enabled = true
user = "alice"
pass = "s3cret"

[log]
file = ""
` + extra
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestVersionFlagsAndSubcommand(t *testing.T) {
	for _, args := range [][]string{{"version"}, {"-v"}, {"-version"}, {"--version"}} {
		var out, errBuf bytes.Buffer
		code := run(context.Background(), args, &out, &errBuf)
		if code != 0 {
			t.Fatalf("run(%v) code = %d, stderr = %s", args, code, errBuf.String())
		}
		if !strings.Contains(out.String(), "he-ipv6-proxy ") {
			t.Errorf("run(%v) stdout = %q, want version banner", args, out.String())
		}
	}
}

func TestRejectsUnexpectedPositionalArgsAndUnknownCommands(t *testing.T) {
	cfg := writeTestConfig(t, "")
	for _, args := range [][]string{
		{"-c", cfg, "doctor"},
		{"doctor", cfg},
		{"version", "extra"},
		{"unknown-subcmd"},
	} {
		var out, errBuf bytes.Buffer
		code := run(context.Background(), args, &out, &errBuf)
		if code != exitConfig {
			t.Errorf("run(%v) code = %d, want exitConfig (%d)", args, code, exitConfig)
		}
	}
}

func TestCheckConfigSubcommand(t *testing.T) {
	cfg := writeTestConfig(t, "")
	var out, errBuf bytes.Buffer
	if code := run(context.Background(), []string{"check-config", "-c", cfg}, &out, &errBuf); code != 0 {
		t.Fatalf("check-config valid file code = %d, stderr = %s", code, errBuf.String())
	}

	bad := filepath.Join(t.TempDir(), "bad.toml")
	_ = os.WriteFile(bad, []byte("unknown_key = 1\n"), 0o600)
	if code := run(context.Background(), []string{"check-config", "-c", bad}, &out, &errBuf); code != exitConfig {
		t.Fatalf("check-config invalid file code = %d, want %d", code, exitConfig)
	}
}

func TestDoctorMissingRouteReturnsExitSelfTest(t *testing.T) {
	cfg := writeTestConfig(t, "")
	var out, errBuf bytes.Buffer
	code := run(context.Background(), []string{"doctor", "-c", cfg}, &out, &errBuf)
	if code != exitSelfTest {
		t.Fatalf("doctor without AnyIP route code = %d, want %d\nout:\n%s", code, exitSelfTest, out.String())
	}
}

func TestRunServeStartsAndShutsDownCleanly(t *testing.T) {
	cfg := writeTestConfig(t, "\n[runtime]\nselfcheck = false\n")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	var out, errBuf bytes.Buffer
	code := run(ctx, []string{"run", "-c", cfg}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("runServe code = %d, want 0; stderr = %s", code, errBuf.String())
	}
}
