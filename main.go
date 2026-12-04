// Command p1logger streams measurements from a HomeWizard P1 Meter (API v2,
// websocket) into VictoriaMetrics.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	_ "time/tzdata" // meter timestamps are local time; also works on Windows/scratch images

	"knutsel.space/p1logger/internal/convert"
	"knutsel.space/p1logger/internal/homewizard"
	"knutsel.space/p1logger/internal/victoria"
)

// Set by goreleaser / Makefile via -ldflags.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

type config struct {
	host, serial, tokenFile, caFile string
	vmURL, prefix, tz, timestamps   string
	labels                          labelFlag
	flushInterval, stallTimeout     time.Duration
	batchSize, maxBuffered          int
	verbose, showVersion            bool
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("p1logger: ")

	if len(os.Args) > 1 && os.Args[1] == "pair" {
		os.Exit(runPair(os.Args[2:]))
	}

	cfg := parseFlags(os.Args[1:])
	if cfg.showVersion {
		fmt.Printf("p1logger %s (commit %s, built %s)\n", version, commit, date)
		return
	}

	if err := run(cfg); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}

func parseFlags(args []string) config {
	var cfg config
	fs := flag.NewFlagSet("p1logger", flag.ExitOnError)
	fs.StringVar(&cfg.host, "host", os.Getenv("P1_HOST"), "IP address or host name of the P1 Meter [P1_HOST]")
	fs.StringVar(&cfg.serial, "serial", os.Getenv("P1_SERIAL"), "expected device serial, pins the TLS certificate to this meter [P1_SERIAL]")
	fs.StringVar(&cfg.tokenFile, "token-file", os.Getenv("P1_TOKEN_FILE"), "file containing the API v2 token (or set P1_TOKEN) [P1_TOKEN_FILE]")
	fs.StringVar(&cfg.caFile, "ca-file", os.Getenv("P1_CA_FILE"), "PEM file overriding the embedded HomeWizard CA [P1_CA_FILE]")
	fs.StringVar(&cfg.vmURL, "vm-url", getEnv("VM_URL", "http://127.0.0.1:8428"), "VictoriaMetrics base URL [VM_URL]")
	fs.StringVar(&cfg.prefix, "prefix", getEnv("P1_PREFIX", "p1"), "metric name prefix [P1_PREFIX]")
	fs.StringVar(&cfg.timestamps, "timestamps", getEnv("P1_TIMESTAMPS", "receive"), "sample time: receive (local clock, ms) or meter (smart meter clock, s) [P1_TIMESTAMPS]")
	fs.StringVar(&cfg.tz, "tz", getEnv("P1_TZ", "Europe/Amsterdam"), "time zone of the smart meter timestamps [P1_TZ]")
	fs.Var(&cfg.labels, "label", "extra label name=value added to every series, repeatable [P1_LABELS, comma separated]")
	fs.DurationVar(&cfg.flushInterval, "flush-interval", 10*time.Second, "push interval to VictoriaMetrics")
	fs.DurationVar(&cfg.stallTimeout, "stall-timeout", 30*time.Second, "reconnect when no message arrives for this long")
	fs.IntVar(&cfg.batchSize, "batch-size", 2000, "push early when this many samples are buffered")
	fs.IntVar(&cfg.maxBuffered, "max-buffered", 200000, "samples kept in memory while VictoriaMetrics is down (oldest dropped)")
	fs.BoolVar(&cfg.verbose, "verbose", false, "log every measurement")
	fs.BoolVar(&cfg.showVersion, "version", false, "print version and exit")
	_ = fs.Parse(args)

	if env := os.Getenv("P1_LABELS"); env != "" && len(cfg.labels) == 0 {
		for _, kv := range strings.Split(env, ",") {
			if err := cfg.labels.Set(kv); err != nil {
				log.Fatalf("P1_LABELS: %v", err)
			}
		}
	}
	return cfg
}

func run(cfg config) error {
	if cfg.host == "" {
		return errors.New("-host (or P1_HOST) is required")
	}
	token, err := readToken(cfg.tokenFile)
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
	if cfg.serial == "" {
		log.Printf("warning: -serial not set, accepting any HomeWizard device certificate; set it to pin this meter")
	}

	var peerLogged atomic.Bool
	tlsCfg, err := homewizard.NewTLSConfig(homewizard.TLSOptions{
		CAFile: cfg.caFile,
		Serial: cfg.serial,
		OnPeer: func(cn string) {
			if !peerLogged.Swap(true) {
				log.Printf("device certificate verified: %s", cn)
			}
		},
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	writer := victoria.NewWriter(cfg.vmURL)
	writer.FlushInterval = cfg.flushInterval
	writer.BatchSize = cfg.batchSize
	writer.MaxBuffered = cfg.maxBuffered
	writer.Logf = log.Printf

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
		Logf:         log.Printf,
	}

	log.Printf("p1logger %s: %s -> %s", version, cfg.host, cfg.vmURL)
	err = streamForever(ctx, client, func(m homewizard.Measurement) {
		now := time.Now()
		st.messages.Add(1)
		st.lastMessage.Store(now.Unix())
		if cfg.verbose {
			log.Printf("power=%vW import=%vkWh export=%vkWh", m.Numbers["power_w"], m.Numbers["energy_import_kwh"], m.Numbers["energy_export_kwh"])
		}
		writer.Add(conv.Convert(m, now))
	}, st)

	<-writerDone
	return err
}

// streamForever reconnects with exponential backoff and jitter.
func streamForever(ctx context.Context, client *homewizard.Client, handle func(homewizard.Measurement), st *selfStats) error {
	const maxBackoff = time.Minute
	backoff := time.Second

	for {
		started := time.Now()
		err := client.Stream(ctx, handle)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, homewizard.ErrUnauthorized) {
			// a wrong token will not fix itself; back off hard
			backoff = maxBackoff
		} else if time.Since(started) > 2*time.Minute {
			backoff = time.Second
		}

		st.reconnects.Add(1)
		wait := backoff/2 + rand.N(backoff/2+1) //nolint:gosec // jitter, not crypto
		log.Printf("connection lost: %v; reconnecting in %s", err, wait.Round(time.Millisecond))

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
	fs := flag.NewFlagSet("pair", flag.ExitOnError)
	host := fs.String("host", os.Getenv("P1_HOST"), "IP address or host name of the P1 Meter [P1_HOST]")
	name := fs.String("name", "p1logger", "user name to create (stored as local/<name>)")
	serial := fs.String("serial", os.Getenv("P1_SERIAL"), "expected device serial [P1_SERIAL]")
	caFile := fs.String("ca-file", os.Getenv("P1_CA_FILE"), "PEM file overriding the embedded HomeWizard CA")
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

func readToken(file string) (string, error) {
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
	if t := strings.TrimSpace(os.Getenv("P1_TOKEN")); t != "" {
		return t, nil
	}
	return "", errors.New("no token: use -token-file or P1_TOKEN (create one with: p1logger pair -host <ip>)")
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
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
