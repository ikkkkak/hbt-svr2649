package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"strings"
)

// Production boots were flooding Dokploy/host logs with decorative success and
// progress chatter ("✅ … table created", "🔧 …", per-step backfill lines), which
// buried the warnings and errors that actually matter. These helpers keep the
// standard logger quiet by default and only let important lines through.
//
// LOG_VERBOSE=1 (or LOG_LEVEL=debug) restores every line — use it when
// debugging a deploy.

var verboseLogging = computeVerboseLogging()

func computeVerboseLogging() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LOG_VERBOSE"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return strings.EqualFold(strings.TrimSpace(os.Getenv("LOG_LEVEL")), "debug")
}

// logNoiseMarkers tag a record as low-value (success / info / progress).
var logNoiseMarkers = []string{"✅", "🔧", "📦", "🌱", "ℹ️", "👉", "✨", "🔍", "📁", "🌐", "🎯", "🎉", "🟢", "📊"}

// logKeepMarkers force a record through even if it also carries a noise marker,
// so a line like "⚠️ … ✅ …" is never dropped. Matched case-insensitively.
var logKeepMarkers = []string{"❌", "⚠", "error", "fail", "panic", "fatal", "warn", "slow", "critical", "timeout"}

// quietLogWriter drops a record only when it has a noise marker AND no keep
// marker. Warnings, errors, panics, Fatal lines and any plain line are always
// written — nothing important is lost, so this is safe to leave on in prod.
type quietLogWriter struct{ w io.Writer }

func (q quietLogWriter) Write(p []byte) (int, error) {
	raw := string(p)
	hasNoise := false
	for _, m := range logNoiseMarkers {
		if strings.Contains(raw, m) {
			hasNoise = true
			break
		}
	}
	if hasNoise {
		low := strings.ToLower(raw)
		keep := false
		for _, m := range logKeepMarkers {
			if strings.Contains(low, m) {
				keep = true
				break
			}
		}
		if !keep {
			return len(p), nil // swallow, but report success so callers don't error
		}
	}
	return q.w.Write(p)
}

// installQuietLogging routes the standard logger through the noise filter unless
// verbose logging is requested. Call once at the very start of main(), before
// anything logs. GORM uses its own logger (DB_LOG_SQL / slow-query level) and is
// unaffected.
func installQuietLogging() {
	if verboseLogging {
		return
	}
	log.SetOutput(quietLogWriter{w: log.Writer()})
}

// vprintln / vprintf emit only in verbose mode — for pure-debug fmt chatter that
// bypasses the standard logger (writes straight to stdout).
func vprintln(a ...any) {
	if verboseLogging {
		fmt.Println(a...)
	}
}

func vprintf(format string, a ...any) {
	if verboseLogging {
		fmt.Printf(format, a...)
	}
}
