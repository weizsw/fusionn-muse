package logger

import (
	"io"
	"os"
	"strings"
)

// ANSI SGR color sequences shared byte-for-byte with Python logfmt.py.
const (
	ansiReset   = "\x1b[0m"
	ansiGray    = "\x1b[90m"
	ansiCyan    = "\x1b[36m"
	ansiGreen   = "\x1b[32m"
	ansiYellow  = "\x1b[33m"
	ansiBoldRed = "\x1b[1;31m"
	ansiMagenta = "\x1b[35m"
	ansiRed     = "\x1b[31m"
	ansiBold    = "\x1b[1m"
)

func levelColor(lvl string) string {
	switch lvl {
	case "DEBUG":
		return ansiCyan
	case "INFO":
		return ansiGreen
	case "WARN":
		return ansiYellow
	case "ERROR":
		return ansiBoldRed
	default:
		return ""
	}
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok || f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// resolveColor decides whether ANSI color output is enabled for out based on
// LOG_COLOR (and NO_COLOR when LOG_COLOR=auto). An unrecognized non-empty value
// disables color and returns the raw value so Configure can warn once.
func resolveColor(out io.Writer) (enabled bool, invalid string) {
	raw := os.Getenv("LOG_COLOR")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "never", "false", "0", "off", "no":
		return false, ""
	case "always", "true", "1", "on", "yes":
		return true, ""
	case "auto":
		if os.Getenv("NO_COLOR") != "" {
			return false, ""
		}
		return isTerminal(out), ""
	default:
		return false, raw
	}
}
