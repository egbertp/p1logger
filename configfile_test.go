package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writeConf(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "p1logger.conf")
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConfigFilePrecedence(t *testing.T) {
	p := writeConf(t, `
# comment
P1_HOST=192.168.1.50
export P1_SERIAL="5c2fafaabbcc"
VM_URL='http://127.0.0.1:8428'
P1_LABELS=site=abcoude,meter=main
P1_FLUSH_INTERVAL=5s
P1_BATCH_SIZE=500
P1_VERBOSE=true
P1_SANDBOX=false
`, 0o640)

	t.Setenv("P1_BATCH_SIZE", "750") // environment beats the config file

	cfg, err := parseFlags([]string{"-config", p, "-flush-interval=3s"}) // flag beats both
	if err != nil {
		t.Fatal(err)
	}
	if cfg.host != "192.168.1.50" || cfg.serial != "5c2fafaabbcc" || cfg.vmURL != "http://127.0.0.1:8428" {
		t.Errorf("strings not taken from file: %+v", cfg)
	}
	if cfg.flushInterval != 3*time.Second {
		t.Errorf("flag should win: flush interval %v", cfg.flushInterval)
	}
	if cfg.batchSize != 750 {
		t.Errorf("env should win over file: batch size %d", cfg.batchSize)
	}
	if !cfg.verbose || cfg.sandbox {
		t.Errorf("booleans not taken from file: verbose=%v sandbox=%v", cfg.verbose, cfg.sandbox)
	}
	if cfg.labels.String() != "site=abcoude,meter=main" {
		t.Errorf("labels = %q", cfg.labels.String())
	}
	if cfg.stallTimeout != 30*time.Second || cfg.prefix != "p1" {
		t.Errorf("defaults not kept: %+v", cfg)
	}
}

func TestConfigFileErrors(t *testing.T) {
	cases := map[string]string{
		"P1_HSOT=1.2.3.4\n":               "unknown setting",
		"P1_HOST=a\nP1_HOST=b\n":          "set twice",
		"just a line\n":                   "expected KEY=value",
		"P1_FLUSH_INTERVAL=ten seconds\n": "P1_FLUSH_INTERVAL",
	}
	for body, want := range cases {
		_, err := parseFlags([]string{"-config=" + writeConf(t, body, 0o600)})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: expected error containing %q, got %v", body, want, err)
		}
	}
}

func TestConfigFileTokenPermissions(t *testing.T) {
	p := writeConf(t, "P1_TOKEN=0123456789ABCDEF0123456789ABCDEF\n", 0o644)
	if err := os.Chmod(p, 0o644); err != nil { // umask-proof
		t.Fatal(err)
	}
	// Windows has no Unix permission bits, so loadConfigFile skips this check there.
	if runtime.GOOS != "windows" {
		if _, err := loadConfigFile(p); err == nil || !strings.Contains(err.Error(), "readable by others") {
			t.Fatalf("expected permission error, got %v", err)
		}
	}
	if err := os.Chmod(p, 0o640); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseFlags([]string{"-config", p})
	if err != nil || cfg.token != "0123456789ABCDEF0123456789ABCDEF" {
		t.Fatalf("token not read: %v %q", err, cfg.token)
	}
}

func TestExampleConfigParses(t *testing.T) {
	if _, err := loadConfigFile("deploy/p1logger.conf.example"); err != nil {
		t.Fatal(err)
	}
}

func TestLogLevel(t *testing.T) {
	cases := []struct {
		body string
		want logLevel
	}{
		{"", levelInfo},
		{"P1_LOG_LEVEL=error\n", levelError},
		{"P1_LOG_LEVEL=WARN\n", levelWarn},
		{"P1_VERBOSE=true\n", levelDebug},
		{"P1_VERBOSE=true\nP1_LOG_LEVEL=error\n", levelError}, // explicit level wins
	}
	for _, c := range cases {
		cfg, err := parseFlags([]string{"-config", writeConf(t, c.body, 0o600)})
		if err != nil {
			t.Fatalf("%q: %v", c.body, err)
		}
		if cfg.logLevel != c.want {
			t.Errorf("%q: level %v, want %v", c.body, cfg.logLevel, c.want)
		}
	}
	if _, err := parseFlags([]string{"-log-level", "loud"}); err == nil {
		t.Error("expected error for unknown log level")
	}
}
