package main

import (
	"fmt"
	"log"
	"strings"
)

type logLevel int

const (
	levelDebug logLevel = iota // every measurement
	levelInfo                  // start-up, connected, recovered
	levelWarn                  // misconfiguration that still works, skipped data
	levelError                 // lost connection, failed push, rejected token
)

var levelNames = []string{"debug", "info", "warn", "error"}

func (l logLevel) String() string { return levelNames[l] }

func parseLevel(s string) (logLevel, error) {
	for i, n := range levelNames {
		if strings.EqualFold(strings.TrimSpace(s), n) {
			return logLevel(i), nil
		}
	}
	return levelInfo, fmt.Errorf("log level %q must be one of %s", s, strings.Join(levelNames, ", "))
}

// minLevel is the lowest level that is written. Set once at start-up.
var minLevel = levelInfo

func setupLogging(level logLevel, timestamps bool) {
	minLevel = level
	// Without timestamps the output goes to syslog or journald, which add the
	// time and the program name themselves.
	if timestamps {
		log.SetFlags(log.LstdFlags | log.Lmsgprefix)
		log.SetPrefix("p1logger: ")
	} else {
		log.SetFlags(0)
		log.SetPrefix("")
	}
}

func enabled(l logLevel) bool { return l >= minLevel }

func logAt(l logLevel, format string, args ...any) {
	if !enabled(l) {
		return
	}
	prefix := ""
	if l != levelInfo {
		prefix = l.String() + ": "
	}
	log.Printf(prefix+format, args...)
}

func debugf(format string, args ...any) { logAt(levelDebug, format, args...) }
func infof(format string, args ...any)  { logAt(levelInfo, format, args...) }
func warnf(format string, args ...any)  { logAt(levelWarn, format, args...) }
func errorf(format string, args ...any) { logAt(levelError, format, args...) }
