package logging

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const sentinel = "fixture-secret-sentinel"

func env(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestLevelPrefersFlagOverEnvironment(t *testing.T) {
	for _, tc := range []struct {
		flag, env string
		want      zapcore.Level
	}{
		{"", "", zapcore.WarnLevel},
		{"", "debug", zapcore.DebugLevel},
		{"", " INFO ", zapcore.InfoLevel},
		{"error", "debug", zapcore.ErrorLevel},
		{"warn", "", zapcore.WarnLevel},
	} {
		got, err := Level("-log-level", tc.flag, env(map[string]string{EnvLevel: tc.env}))
		if err != nil || got != tc.want {
			t.Fatalf("Level(%q, %q) = %v, %v; want %v", tc.flag, tc.env, got, err, tc.want)
		}
	}
	for _, tc := range []struct{ flag, env, source string }{
		{"verbose", "", "the -log-level flag"},
		{"", "panic", EnvLevel},
		{"fatal", "debug", "the -log-level flag"},
	} {
		if _, err := Level("-log-level", tc.flag, env(map[string]string{EnvLevel: tc.env})); err == nil || !strings.Contains(err.Error(), tc.source) {
			t.Fatalf("Level(%q, %q) accepted or misattributed: %v", tc.flag, tc.env, err)
		}
	}
}

func TestNewFiltersByLevel(t *testing.T) {
	var out bytes.Buffer
	logger := New(&out, DefaultLevel)
	logger.Info("routine progress")
	logger.Warn("management handoff schedule blocked", zap.Error(errors.New("prior plan is incompatible")))
	_ = logger.Sync()
	text := out.String()
	if strings.Contains(text, "routine progress") || !strings.Contains(text, `"level":"warn"`) ||
		!strings.Contains(text, `"error":"prior plan is incompatible"`) {
		t.Fatalf("unexpected log output: %s", text)
	}
	out.Reset()
	New(&out, zapcore.DebugLevel).Debug("debug detail")
	if !strings.Contains(out.String(), "debug detail") {
		t.Fatalf("debug level dropped entry: %s", out.String())
	}
}

type secretStringer struct{}

func (secretStringer) String() string { return "password=" + sentinel }

func TestNewRedactsSecrets(t *testing.T) {
	var out bytes.Buffer
	pem := "-----BEGIN PRIVATE KEY-----\n" + sentinel + "\n-----END PRIVATE KEY-----"
	logger := New(&out, zapcore.DebugLevel).With(zap.String("url", "https://user:"+sentinel+"@git.example.test/repo"))
	logger.Warn("read "+pem,
		zap.Error(errors.New("token="+sentinel)),
		zap.String("header", "Bearer "+sentinel),
		zap.ByteString("raw", []byte(pem)),
		zap.Stringer("value", secretStringer{}),
		zap.Any("object", map[string]string{"apikey": sentinel}),
	)
	_ = logger.Sync()
	if text := out.String(); strings.Contains(text, sentinel) || !strings.Contains(text, "REDACTED") {
		t.Fatalf("secret reached the log: %s", text)
	}
}

type privateKey struct {
	Name   string
	Secret string `json:"-"`
	hidden string
}

func (k privateKey) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	enc.AddString("name", k.Name)
	return nil
}

type nilError struct{}

func (*nilError) Error() string { panic("nil receiver") }

func TestStructuredFieldsKeepTheirEncodingAndNilErrorsDoNotPanic(t *testing.T) {
	var out bytes.Buffer
	var typedNil *nilError
	logger := New(&out, zapcore.DebugLevel)
	key := privateKey{Name: "visible", Secret: sentinel, hidden: sentinel}
	logger.Warn("structured", zap.Object("object", key), zap.Reflect("reflected", key), zap.Error(typedNil))
	_ = logger.Sync()
	text := out.String()
	if strings.Contains(text, sentinel) || !strings.Contains(text, "visible") || !strings.Contains(text, `"error":"<nil>"`) {
		t.Fatalf("unexpected structured output: %s", text)
	}
}
