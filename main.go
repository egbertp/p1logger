// Command p1logger streams measurements from a HomeWizard P1 Meter (API v2,
// websocket) into VictoriaMetrics.
package main

import (
	"context"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	_ "time/tzdata" // meter timestamps are local time; also works on Windows/scratch images

	"knutsel.space/p1logger/internal/convert"
	"knutsel.space/p1logger/internal/homewizard"
	"knutsel.space/p1logger/internal/sandbox"
	"knutsel.space/p1logger/internal/victoria"
)

// Set by goreleaser / Makefile via -ldflags.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

type config struct {
	configFile                      string
	host, serial, tokenFile, caFile string
	token                           string // from P1_TOKEN (env or config file)
	vmURL, prefix, tz, timestamps   string
	labels                          labelFlag
	flushInterval, stallTimeout     time.Duration
	batchSize, maxBuffered          int
	logLevel                        logLevel
	logTimestamps                   bool
	verbose, sandbox                bool
	showVersion, check              bool
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("p1logger: ")

	if len(os.Args) > 1 && os.Args[1] == "pair" {
		os.Exit(runPair(os.Args[2:]))
	}

	cfg, err := parseFlags(os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
	setupLogging(cfg.logLevel, cfg.logTimestamps)
	if cfg.showVersion {
		fmt.Printf("p1logger %s (commit %s, built %s)\n", version, commit, date)
		return
	}

	if err := run(cfg); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}

// settings resolves a setting: environment first, then the config file.
type settings map[string]string

func (s settings) get(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	if v, ok := s[key]; ok && v != "" {
		return v
	}
	return fallback
}

// parseFlags applies flag > environment > config file > built-in default.
func parseFlags(args []string) (config, error) {
	var cfg config

	src := settings{}
	if path := configPathFromArgs(args); path != "" {
		vals, err := loadConfigFile(path)
		if err != nil {
			return cfg, err
		}
		src = vals
	}

	var errs []error
	duration := func(key string, def time.Duration) time.Duration {
		v := src.get(key, "")
		if v == "" {
			return def
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
		}
		return d
	}
	integer := func(key string, def int) int {
		v := src.get(key, "")
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
		}
		return n
	}
	boolean := func(key string, def bool) bool {
		v := src.get(key, "")
		if v == "" {
			return def
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
		}
		return b
	}

	fs := flag.NewFlagSet("p1logger", flag.ExitOnError)
	fs.StringVar(&cfg.configFile, "config", os.Getenv("P1_CONFIG"), "config file with KEY=value settings [P1_CONFIG]")
	fs.StringVar(&cfg.host, "host", src.get("P1_HOST", ""), "IP address or host name of the P1 Meter [P1_HOST]")
	fs.StringVar(&cfg.serial, "serial", src.get("P1_SERIAL", ""), "expected device serial, pins the TLS certificate to this meter [P1_SERIAL]")
	fs.StringVar(&cfg.tokenFile, "token-file", src.get("P1_TOKEN_FILE", ""), "file containing the API v2 token (or set P1_TOKEN) [P1_TOKEN_FILE]")
	fs.StringVar(&cfg.caFile, "ca-file", src.get("P1_CA_FILE", ""), "PEM file overriding the embedded HomeWizard CA [P1_CA_FILE]")
	fs.StringVar(&cfg.vmURL, "vm-url", src.get("VM_URL", "http://127.0.0.1:8428"), "VictoriaMetrics base URL [VM_URL]")
	fs.StringVar(&cfg.prefix, "prefix", src.get("P1_PREFIX", "p1"), "metric name prefix [P1_PREFIX]")
	fs.StringVar(&cfg.timestamps, "timestamps", src.get("P1_TIMESTAMPS", "receive"), "sample time: receive (local clock, ms) or meter (smart meter clock, s) [P1_TIMESTAMPS]")
	fs.StringVar(&cfg.tz, "tz", src.get("P1_TZ", "Europe/Amsterdam"), "time zone of the smart meter timestamps [P1_TZ]")
	fs.Var(&cfg.labels, "label", "extra label name=value added to every series, repeatable [P1_LABELS, comma separated]")
	fs.DurationVar(&cfg.flushInterval, "flush-interval", duration("P1_FLUSH_INTERVAL", 10*time.Second), "push interval to VictoriaMetrics [P1_FLUSH_INTERVAL]")
	fs.DurationVar(&cfg.stallTimeout, "stall-timeout", duration("P1_STALL_TIMEOUT", 30*time.Second), "reconnect when no message arrives for this long [P1_STALL_TIMEOUT]")
	fs.IntVar(&cfg.batchSize, "batch-size", integer("P1_BATCH_SIZE", 2000), "push early when this many samples are buffered [P1_BATCH_SIZE]")
	fs.IntVar(&cfg.maxBuffered, "max-buffered", integer("P1_MAX_BUFFERED", 200000), "samples kept in memory while VictoriaMetrics is down (oldest dropped) [P1_MAX_BUFFERED]")
	levelName := fs.String("log-level", src.get("P1_LOG_LEVEL", "info"), "debug, info, warn or error [P1_LOG_LEVEL]")
	fs.BoolVar(&cfg.logTimestamps, "log-timestamps", boolean("P1_LOG_TIMESTAMPS", true), "prefix log lines with date and time; turn off under syslog or journald [P1_LOG_TIMESTAMPS]")
	fs.BoolVar(&cfg.verbose, "verbose", boolean("P1_VERBOSE", false), "shorthand for -log-level=debug, unless a log level is set [P1_VERBOSE]")
	fs.BoolVar(&cfg.sandbox, "sandbox", boolean("P1_SANDBOX", true), "restrict the process with pledge(2)/unveil(2) on OpenBSD [P1_SANDBOX]")
	fs.BoolVar(&cfg.check, "check", false, "validate the configuration, print it and exit")
	fs.BoolVar(&cfg.showVersion, "version", false, "print version and exit")
	if err := errors.Join(errs...); err != nil {
		return cfg, err
	}
	_ = fs.Parse(args)

	cfg.token = strings.TrimSpace(src.get("P1_TOKEN", ""))

	level, lerr := parseLevel(*levelName)
	if lerr != nil {
		return cfg, lerr
	}
	if cfg.verbose && level == levelInfo {
		level = levelDebug
	}
	cfg.logLevel = level

	if v := src.get("P1_LABELS", ""); v != "" && len(cfg.labels) == 0 {
		for _, kv := range strings.Split(v, ",") {
			if err := cfg.labels.Set(kv); err != nil {
				return cfg, fmt.Errorf("P1_LABELS: %w", err)
			}
		}
	}

	switch {
	case cfg.flushInterval <= 0, cfg.stallTimeout <= 0:
		return cfg, errors.New("flush interval and stall timeout must be positive")
	case cfg.batchSize <= 0, cfg.maxBuffered < cfg.batchSize:
		return cfg, errors.New("batch size must be positive and max-buffered at least the batch size")
	}
	return cfg, nil
}

func run(cfg config) error {
	if cfg.host == "" {
		return errors.New("-host (or P1_HOST) is required")
	}
	token, err := readToken(cfg.tokenFile, cfg.token)
	if err != nil {
		return err
	}
	loc, err := time.LoadLocation(cfg.tz)
	if err != nil {
		return fmt.Errorf("time zone: %w", err)
	}
	if cfg.timestamps != "receive" && cfg.timestamps != "meter" {
		return fmt.Errorf("-timestamps must be receive or meter, got %q", cfg.timestamps)
	}

	var peerLogged atomic.Bool
	tlsCfg, err := homewizard.NewTLSConfig(homewizard.TLSOptions{
		CAFile: cfg.caFile,
		Serial: cfg.serial,
		OnPeer: func(cn string) {
			if !peerLogged.Swap(true) {
				infof("device certificate verified: %s", cn)
			}
		},
	})
	if err != nil {
		return err
	}

	if cfg.check {
		printConfig(cfg)
		return nil
	}
	if cfg.serial == "" {
		warnf("-serial not set, accepting any HomeWizard device certificate; set it to pin this meter")
	}

	// Everything from disk is loaded now. An https VictoriaMetrics URL needs
	// the system CA bundle, which can't be read after unveil: load it first.
	if strings.HasPrefix(cfg.vmURL, "https://") {
		if _, perr := x509.SystemCertPool(); perr != nil {
			return fmt.Errorf("system CA pool: %w", perr)
		}
	}
	if cfg.sandbox && sandbox.Supported {
		if serr := sandbox.Restrict(); serr != nil {
			return serr
		}
		infof("sandboxed: unveil(2) hides the filesystem, pledge(2) %q", sandbox.Promises)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	writer := victoria.NewWriter(cfg.vmURL)
	writer.FlushInterval = cfg.flushInterval
	writer.BatchSize = cfg.batchSize
	writer.MaxBuffered = cfg.maxBuffered
	writer.Errorf = errorf
	writer.Infof = infof

	conv := &convert.Converter{
		Prefix:       cfg.prefix,
		Labels:       cfg.labels.labels(),
		Location:     loc,
		UseMeterTime: cfg.timestamps == "meter",
	}

	st := &selfStats{}
	writerDone := make(chan struct{})
	go func() {
		writer.Run(ctx)
		close(writerDone)
	}()
	go reportSelf(ctx, writer, conv, st, cfg.flushInterval)

	client := &homewizard.Client{
		Host:         cfg.host,
		Token:        token,
		TLS:          tlsCfg,
		StallTimeout: cfg.stallTimeout,
		Infof:        infof,
		Warnf:        warnf,
	}

	infof("starting %s: %s -> %s (log level %s)", version, cfg.host, cfg.vmURL, cfg.logLevel)
	err = streamForever(ctx, client, func(m homewizard.Measurement) {
		now := time.Now()
		st.messages.Add(1)
		st.lastMessage.Store(now.Unix())
		if enabled(levelDebug) {
			debugf("power=%vW import=%vkWh export=%vkWh", m.Numbers["power_w"], m.Numbers["energy_import_kwh"], m.Numbers["energy_export_kwh"])
		}
		writer.Add(conv.Convert(m, now))
	}, st)

	<-writerDone
	return err
}

// printConfig shows the effective settings for -check, without the token.
func printConfig(cfg config) {
	serial := cfg.serial
	if serial == "" {
		serial = "(not set: any HomeWizard device is accepted)"
	}
	tokenSrc := "P1_TOKEN"
	if cfg.tokenFile != "" {
		tokenSrc = cfg.tokenFile
	}
	ca := "embedded HomeWizard Appliance Access CA"
	if cfg.caFile != "" {
		ca = cfg.caFile
	}
	sb := "off"
	if cfg.sandbox && sandbox.Supported {
		sb = "pledge " + strconv.Quote(sandbox.Promises) + ", unveil"
	} else if cfg.sandbox {
		sb = "not available on this OS"
	}
	rows := [][2]string{
		{"config file", cfg.configFile},
		{"host", cfg.host},
		{"serial", serial},
		{"token", "read OK from " + tokenSrc},
		{"ca", ca},
		{"vm url", cfg.vmURL},
		{"prefix", cfg.prefix},
		{"labels", cfg.labels.String()},
		{"timestamps", cfg.timestamps + " (tz " + cfg.tz + ")"},
		{"flush interval", cfg.flushInterval.String()},
		{"batch size", strconv.Itoa(cfg.batchSize)},
		{"max buffered", strconv.Itoa(cfg.maxBuffered)},
		{"stall timeout", cfg.stallTimeout.String()},
		{"log level", cfg.logLevel.String()},
		{"log timestamps", strconv.FormatBool(cfg.logTimestamps)},
		{"sandbox", sb},
	}
	for _, r := range rows {
		fmt.Printf("%-15s %s\n", r[0]+":", r[1])
	}
	fmt.Println("configuration OK")
}

// streamForever reconnects with exponential backoff and jitter.
func streamForever(ctx context.Context, client *homewizard.Client, handle func(homewizard.Measurement), st *selfStats) error {
	const maxBackoff = time.Minute
	const errorRepeat = 5 * time.Minute
	backoff := time.Second

	var failingSince, lastReported time.Time
	attempts := 0

	for {
		started := time.Now()
		err := client.Stream(ctx, handle)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		healthy := time.Since(started) > 2*time.Minute // this connection had worked
		if errors.Is(err, homewizard.ErrUnauthorized) {
			// a wrong token will not fix itself; back off hard
			backoff = maxBackoff
		} else if healthy {
			backoff = time.Second
		}

		st.reconnects.Add(1)
		wait := backoff/2 + rand.N(backoff/2+1) //nolint:gosec // jitter, not crypto
		now := time.Now()
		attempts++
		switch {
		case healthy || failingSince.IsZero():
			failingSince, lastReported, attempts = now, now, 1
			errorf("connection to P1 Meter lost: %v; reconnecting in %s", err, wait.Round(time.Millisecond))
		case now.Sub(lastReported) >= errorRepeat:
			lastReported = now
			errorf("P1 Meter unreachable for %s, %d attempts: %v", now.Sub(failingSince).Round(time.Second), attempts, err)
		default:
			debugf("reconnect attempt %d failed: %v", attempts, err)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

type selfStats struct {
	messages    atomic.Uint64
	reconnects  atomic.Uint64
	lastMessage atomic.Int64
}

// reportSelf adds p1logger_* health series, so you can alert on a stalled feed.
func reportSelf(ctx context.Context, w *victoria.Writer, conv *convert.Converter, st *selfStats, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			ws := w.Stats()
			mk := func(name string, v float64, extra ...convert.Label) convert.Sample {
				return convert.Sample{Name: "p1logger_" + name, Labels: append(extra, conv.Labels...), Value: v, Time: now}
			}
			w.Add([]convert.Sample{
				mk("build_info", 1, convert.Label{Name: "version", Value: version}),
				mk("messages_total", float64(st.messages.Load())),
				mk("reconnects_total", float64(st.reconnects.Load())),
				mk("last_message_timestamp_seconds", float64(st.lastMessage.Load())),
				mk("samples_written_total", float64(ws.Written)),
				mk("samples_dropped_total", float64(ws.Dropped)),
				mk("push_failures_total", float64(ws.Failures)),
			})
		}
	}
}

func runPair(args []string) int {
	src := settings{}
	if path := configPathFromArgs(args); path != "" {
		vals, err := loadConfigFile(path)
		if err != nil {
			log.Print(err)
			return 2
		}
		src = vals
	}

	fs := flag.NewFlagSet("pair", flag.ExitOnError)
	_ = fs.String("config", "", "config file to take -host, -serial and -ca-file from [P1_CONFIG]")
	host := fs.String("host", src.get("P1_HOST", ""), "IP address or host name of the P1 Meter [P1_HOST]")
	name := fs.String("name", "p1logger", "user name to create (stored as local/<name>)")
	serial := fs.String("serial", src.get("P1_SERIAL", ""), "expected device serial [P1_SERIAL]")
	caFile := fs.String("ca-file", src.get("P1_CA_FILE", ""), "PEM file overriding the embedded HomeWizard CA [P1_CA_FILE]")
	timeout := fs.Duration("timeout", 2*time.Minute, "how long to wait for the button press")
	_ = fs.Parse(args)

	if *host == "" {
		log.Print("pair: -host is required")
		return 2
	}

	tlsCfg, err := homewizard.NewTLSConfig(homewizard.TLSOptions{
		CAFile: *caFile, Serial: *serial,
	})
	if err != nil {
		log.Print(err)
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	log.Printf("press the button on the P1 Meter at %s now (waiting %s)...", *host, *timeout)
	token, err := homewizard.Pair(ctx, *host, *name, tlsCfg, 2*time.Second, log.Printf)
	if err != nil {
		log.Print(err)
		return 1
	}

	log.Printf("paired as local/%s; store the token below in a file readable only by the service user", *name)
	fmt.Println(token)
	return 0
}

func readToken(file, inline string) (string, error) {
	if file != "" {
		b, err := os.ReadFile(file) //nolint:gosec // path is chosen by the operator
		if err != nil {
			return "", fmt.Errorf("read token file: %w", err)
		}
		if t := strings.TrimSpace(string(b)); t != "" {
			return t, nil
		}
		return "", errors.New("token file is empty")
	}
	if inline != "" {
		return inline, nil
	}
	return "", errors.New("no token: use -token-file or P1_TOKEN (create one with: p1logger pair -host <ip>)")
}

type labelFlag []convert.Label

func (l *labelFlag) String() string {
	parts := make([]string, 0, len(*l))
	for _, x := range *l {
		parts = append(parts, x.Name+"="+x.Value)
	}
	return strings.Join(parts, ",")
}

func (l *labelFlag) Set(s string) error {
	k, v, ok := strings.Cut(strings.TrimSpace(s), "=")
	if !ok || k == "" {
		return fmt.Errorf("label %q must be name=value", s)
	}
	*l = append(*l, convert.Label{Name: k, Value: v})
	return nil
}

func (l labelFlag) labels() []convert.Label { return l }
