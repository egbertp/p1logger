package main

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
)

// configKeys are the settings accepted in a config file and as environment
// variables, with a short description for -check output and errors.
var configKeys = map[string]string{ //nolint:gosec // G101: setting names and help text, not credentials
	"P1_HOST":           "IP address or host name of the P1 Meter",
	"P1_SERIAL":         "expected device serial",
	"P1_TOKEN":          "API token (prefer P1_TOKEN_FILE)",
	"P1_TOKEN_FILE":     "file containing the API token",
	"P1_CA_FILE":        "PEM file overriding the embedded HomeWizard CA",
	"VM_URL":            "VictoriaMetrics base URL",
	"P1_PREFIX":         "metric name prefix",
	"P1_LABELS":         "extra labels, name=value,name=value",
	"P1_TIMESTAMPS":     "receive or meter",
	"P1_TZ":             "time zone of the meter timestamps",
	"P1_FLUSH_INTERVAL": "push interval",
	"P1_BATCH_SIZE":     "push early at this many samples",
	"P1_MAX_BUFFERED":   "samples kept while VictoriaMetrics is down",
	"P1_STALL_TIMEOUT":  "reconnect after this long without messages",
	"P1_LOG_LEVEL":      "debug, info, warn or error",
	"P1_LOG_TIMESTAMPS": "prefix log lines with date and time",
	"P1_VERBOSE":        "shorthand for P1_LOG_LEVEL=debug",
	"P1_SANDBOX":        "pledge/unveil on OpenBSD",
}

// loadConfigFile reads KEY=value lines. Blank lines and lines starting with #
// are ignored, an optional "export " prefix and matching quotes around the
// value are stripped. Unknown or repeated keys are errors, so typos are
// caught at start-up instead of silently ignored.
func loadConfigFile(path string) (map[string]string, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path is chosen by the operator
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}

	vals := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")

		key, val, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return nil, fmt.Errorf("%s:%d: expected KEY=value", path, n)
		}
		if _, known := configKeys[key]; !known {
			return nil, fmt.Errorf("%s:%d: unknown setting %q (known: %s)", path, n, key, strings.Join(knownKeys(), ", "))
		}
		if _, dup := vals[key]; dup {
			return nil, fmt.Errorf("%s:%d: %s is set twice", path, n, key)
		}
		vals[key] = unquote(strings.TrimSpace(val))
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}

	if vals["P1_TOKEN"] != "" && runtime.GOOS != "windows" {
		if fi, err := os.Stat(path); err == nil && fi.Mode().Perm()&0o007 != 0 { //nolint:gosec // G703: path is chosen by the operator
			return nil, fmt.Errorf("%s contains P1_TOKEN but is readable by others (mode %v); chmod o-rwx it", path, fi.Mode().Perm())
		}
	}

	return vals, nil
}

func unquote(v string) string {
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}
	return v
}

func knownKeys() []string {
	keys := make([]string, 0, len(configKeys))
	for k := range configKeys {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// configPathFromArgs finds -config before the flags are parsed, because the
// file provides the defaults of the other flags.
func configPathFromArgs(args []string) string {
	for i, a := range args {
		name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") || name != "config" {
			continue
		}
		if hasVal {
			return val
		}
		if i+1 < len(args) {
			return args[i+1]
		}
	}
	return os.Getenv("P1_CONFIG")
}
