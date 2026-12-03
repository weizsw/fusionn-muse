package logger

import (
	"bytes"
	"context"
	"os"
	"regexp"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

var stripSGRRe = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func TestResolveColorValues(t *testing.T) {
	var buf bytes.Buffer
	for _, tc := range []struct {
		env     string
		noColor string
		want    bool
		invalid string
	}{
		{"", "", false, ""},
		{"   ", "", false, ""},
		{"never", "", false, ""},
		{"FALSE", "", false, ""},
		{"0", "", false, ""},
		{"off", "", false, ""},
		{"no", "", false, ""},
		{"always", "", true, ""},
		{"ALWAYS", "", true, ""},
		{" true ", "", true, ""},
		{"1", "", true, ""},
		{"on", "", true, ""},
		{"yes", "", true, ""},
		{"always", "1", true, ""},
		{"auto", "", false, ""},
		{"auto", "1", false, ""},
		{"rainbow", "", false, "rainbow"},
		{"LOUD", "", false, "LOUD"},
	} {
		t.Run(tc.env+"/"+tc.noColor, func(t *testing.T) {
			t.Setenv("LOG_COLOR", tc.env)
			t.Setenv("NO_COLOR", tc.noColor)
			got, invalid := resolveColor(&buf)
			if got != tc.want || invalid != tc.invalid {
				t.Errorf("resolveColor(%q, NO_COLOR=%q) = %v, %q; want %v, %q",
					tc.env, tc.noColor, got, invalid, tc.want, tc.invalid)
			}
		})
	}
}

func TestResolveColorAutoWithPipeAndTerminal(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	t.Setenv("LOG_COLOR", "auto")
	t.Setenv("NO_COLOR", "")
	if got, invalid := resolveColor(w); got || invalid != "" {
		t.Errorf("resolveColor on pipe = %v, %q; want false, \"\"", got, invalid)
	}
	if isTerminal(nil) {
		t.Error("isTerminal(nil) must be false")
	}
	if isTerminal((*os.File)(nil)) {
		t.Error("isTerminal((*os.File)(nil)) must be false")
	}
}

func TestRenderLineWithColorExactSGRAndStripInvariant(t *testing.T) {
	fields := []zapcore.Field{
		zap.String("component", "translator"),
		zap.String("event", "translation_retry"),
		zap.String("job_id", "abc"),
		zap.String("stage", "translation"),
		zap.Int("retry", 1),
		zap.String("error", "provider timeout"),
	}

	colored := renderLineWithColor(at(3, 456), WARN, "svc", nil, fields, "Translation will retry", true)
	wantColored := "\x1b[90m2026-07-01T14:20:03.456\x1b[0m " +
		"\x1b[33mWARN\x1b[0m " +
		"\x1b[90mcomponent=\x1b[0m\x1b[36mtranslator\x1b[0m " +
		"\x1b[90mevent=\x1b[0m\x1b[35mtranslation_retry\x1b[0m " +
		"\x1b[90mjob_id=\x1b[0mabc " +
		"\x1b[90mstage=\x1b[0mtranslation " +
		"\x1b[90merror=\x1b[0m\x1b[31m\"provider timeout\"\x1b[0m " +
		"\x1b[90mretry=\x1b[0m1 " +
		"\x1b[90mmsg=\x1b[0m\x1b[1m\"Translation will retry\"\x1b[0m"

	if colored != wantColored {
		t.Errorf("\n got: %q\nwant: %q", colored, wantColored)
	}

	plain := renderLine(at(3, 456), WARN, "svc", nil, fields, "Translation will retry")
	if stripped := stripSGRRe.ReplaceAllString(colored, ""); stripped != plain {
		t.Errorf("strip-ANSI mismatch:\nstripped: %q\n   plain: %q", stripped, plain)
	}
}

func TestRenderLineWithColorAllLevels(t *testing.T) {
	base := []zapcore.Field{
		zap.String("component", "c"),
		zap.String("event", "e"),
	}
	for _, tc := range []struct {
		lvl      Level
		wantSpan string
	}{
		{DEBUG, "\x1b[36mDEBUG\x1b[0m"},
		{INFO, "\x1b[32mINFO\x1b[0m"},
		{WARN, "\x1b[33mWARN\x1b[0m"},
		{ERROR, "\x1b[1;31mERROR\x1b[0m"},
		{zapcore.DPanicLevel, "\x1b[1;31mERROR\x1b[0m"},
	} {
		got := renderLineWithColor(at(3, 456), tc.lvl, "svc", nil, base, "m", true)
		if !strings.Contains(got, " "+tc.wantSpan+" ") {
			t.Errorf("level %v: got %q, missing %q", tc.lvl, got, tc.wantSpan)
		}
		plain := renderLine(at(3, 456), tc.lvl, "svc", nil, base, "m")
		if stripped := stripSGRRe.ReplaceAllString(got, ""); stripped != plain {
			t.Errorf("level %v strip mismatch: %q != %q", tc.lvl, stripped, plain)
		}
	}
}

func TestRenderLineWithColorEscapedInputPreservesStripInvariant(t *testing.T) {
	fields := []zapcore.Field{
		zap.String("component", "c"),
		zap.String("event", "e"),
		zap.String("error", "boom\x1b[31m\nnext"),
		zap.String("api_key", "sk-secret123456"),
	}
	colored := renderLineWithColor(at(3, 456), ERROR, "svc", nil, fields, "line1\nline2", true)
	if strings.Contains(colored, "\n") {
		t.Errorf("colored line must stay single-line: %q", colored)
	}
	plain := renderLine(at(3, 456), ERROR, "svc", nil, fields, "line1\nline2")
	if stripped := stripSGRRe.ReplaceAllString(colored, ""); stripped != plain {
		t.Errorf("strip-ANSI mismatch:\nstripped: %q\n   plain: %q", stripped, plain)
	}
}

func TestConfigureLogColor(t *testing.T) {
	t.Cleanup(func() { Configure(Config{Output: zapcore.AddSync(&bytes.Buffer{})}) })

	t.Run("always enables colors on non-tty buffer", func(t *testing.T) {
		var buf bytes.Buffer
		t.Setenv("LOG_COLOR", "always")
		Configure(Config{Output: zapcore.AddSync(&buf)})
		Component("worker").Info(WithJobID(context.Background(), "j1"), "job_started", "Job started")
		out := buf.String()
		if !strings.Contains(out, "\x1b[32mINFO\x1b[0m") {
			t.Errorf("expected colored INFO in %q", out)
		}
		if strings.Contains(out, "config_invalid") {
			t.Errorf("unexpected config_invalid: %q", out)
		}
	})

	t.Run("invalid value disables color and emits config_invalid", func(t *testing.T) {
		var buf bytes.Buffer
		t.Setenv("LOG_COLOR", "banana")
		Configure(Config{Output: zapcore.AddSync(&buf)})
		out := buf.String()
		if strings.Contains(out, "\x1b[") {
			t.Errorf("invalid LOG_COLOR must not emit ANSI escapes: %q", out)
		}
		if !strings.Contains(out, "WARN component=logger event=config_invalid log_color=banana msg=\"Invalid LOG_COLOR, disabling colors\"") {
			t.Errorf("missing config_invalid warning: %q", out)
		}
	})

	t.Run("explicit Config.Color overrides env", func(t *testing.T) {
		var buf bytes.Buffer
		t.Setenv("LOG_COLOR", "banana")
		enabled := true
		Configure(Config{Output: zapcore.AddSync(&buf), Color: &enabled})
		Component("worker").Info(context.Background(), "e", "hello")
		out := buf.String()
		if strings.Contains(out, "config_invalid") {
			t.Errorf("explicit Config.Color should bypass LOG_COLOR validation: %q", out)
		}
		if !strings.Contains(out, "\x1b[32mINFO\x1b[0m") {
			t.Errorf("expected colored INFO in %q", out)
		}
	})

	t.Run("core With preserves color", func(t *testing.T) {
		var buf bytes.Buffer
		core := newLineCoreWithColor("svc", INFO, zapcore.AddSync(&buf), testZone, true)
		derived := core.With([]zapcore.Field{zap.String("component", "sub")})
		l := zap.New(derived)
		l.Info("hello", zap.String("event", "e"))
		if !strings.Contains(buf.String(), "\x1b[32mINFO\x1b[0m") {
			t.Errorf("With() dropped color: %q", buf.String())
		}
	})
}
