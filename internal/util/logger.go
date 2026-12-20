// Package util holds cross-cutting helpers shared by every domain package.
package util

import (
	"context"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Logger is the application's centralised, structured logger.
//
// Two output formats are supported:
//   - "text" — human-readable key=value lines for local development
//   - "json" — one JSON object per line for log aggregation in deployed envs
//
// Usage:
//
//	util.Init("info", "text")          // once at startup, in main()
//	util.Info("server started", "port", 8080)
//	util.Error("mongo ping failed", "error", err)
var Logger *slog.Logger

// Init configures the global logger. level is one of
// "debug", "info", "warn", "error". format is "text" or "json"; anything
// else falls back to "text" for readability.
func Init(level, format string) {
	var lvl slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}

	opts := &slog.HandlerOptions{
		Level:       lvl,
		AddSource:   true,
		ReplaceAttr: shortenSource,
	}

	var handler slog.Handler
	if strings.EqualFold(strings.TrimSpace(format), "json") {
		handler = slog.NewJSONHandler(os.Stdout, opts)
	} else {
		handler = slog.NewTextHandler(os.Stdout, opts)
	}

	Logger = slog.New(handler)
	slog.SetDefault(Logger) // also makes slog.Info(...) etc. use the same logger
}

// log emits a record whose source points at OUR caller, not at this package.
// We capture the PC manually because slog's convenience methods would record
// util.Info itself as the call site.
func log(level slog.Level, msg string, args ...any) {
	var pcs [1]uintptr
	// Skip runtime.Callers, log, and the public wrapper (Info/Warn/...) so
	// the recorded frame is the actual caller.
	runtime.Callers(3, pcs[:])

	if Logger == nil {
		// Init() hasn't run (tests, early startup) — discard rather than panic.
		Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	r := slog.NewRecord(time.Now(), level, msg, pcs[0])
	r.Add(args...)
	_ = Logger.Handler().Handle(context.Background(), r)
}

// shortenSource rewrites slog's source attribute from the verbose
// {function, file, line} object to a compact "file:line" string so log lines
// stay readable.
func shortenSource(_ []string, a slog.Attr) slog.Attr {
	if a.Key != slog.SourceKey {
		return a
	}
	src, ok := a.Value.Any().(*slog.Source)
	if !ok {
		return a
	}
	// Keep only the file basename and line — the function path is noise.
	file := src.File
	if i := strings.LastIndex(file, "/"); i >= 0 {
		file = file[i+1:]
	}
	return slog.String(slog.SourceKey, file+":"+strconv.Itoa(src.Line))
}

// Debug logs at debug level. args are alternating key/value pairs.
func Debug(msg string, args ...any) { log(slog.LevelDebug, msg, args...) }

// Info logs at info level.
func Info(msg string, args ...any) { log(slog.LevelInfo, msg, args...) }

// Warn logs at warn level.
func Warn(msg string, args ...any) { log(slog.LevelWarn, msg, args...) }

// Error logs at error level. Prefer passing the error as an arg:
//
//	util.Error("request failed", "error", err)
func Error(msg string, args ...any) { log(slog.LevelError, msg, args...) }
