// Package logging builds the process logger for warnings and errors.
//
// The logger writes redacted JSON lines to stderr, separate from the status
// events on stdout. Its level is a process setting only: it is not part of
// any manifest, so it never enters the management identity.
package logging

import (
	"fmt"
	"io"
	"strings"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/sphr2k/incus-ops/internal/redact"
)

// EnvLevel names the environment variable that selects the log level when
// no -log-level flag is given.
const EnvLevel = "INCUS_OPS_LOG_LEVEL"

// DefaultLevel keeps routine controller progress out of the instance log.
const DefaultLevel = zapcore.WarnLevel

// FlagUsage describes the -log-level flag of every command.
const FlagUsage = "Log level for stderr diagnostics: debug, info, warn or error (default warn, or " + EnvLevel + ")"

// Level resolves the log level. A non-empty flag wins over the environment.
func Level(flag string, getenv func(string) string) (zapcore.Level, error) {
	value := strings.TrimSpace(flag)
	source := "-log-level"
	if value == "" && getenv != nil {
		value, source = strings.TrimSpace(getenv(EnvLevel)), EnvLevel
	}
	if value == "" {
		return DefaultLevel, nil
	}
	switch level, err := zapcore.ParseLevel(strings.ToLower(value)); {
	case err != nil, level < zapcore.DebugLevel, level > zapcore.ErrorLevel:
		return DefaultLevel, fmt.Errorf("%s must be debug, info, warn or error", source)
	default:
		return level, nil
	}
}

// New returns a redacting JSON logger that writes entries at or above level.
func New(w io.Writer, level zapcore.Level) *zap.Logger {
	config := zap.NewProductionEncoderConfig()
	config.EncodeTime = zapcore.ISO8601TimeEncoder
	core := zapcore.NewCore(zapcore.NewJSONEncoder(config), zapcore.Lock(zapcore.AddSync(w)), level)
	return zap.New(redactingCore{core})
}

// redactingCore removes secret material from messages and from string,
// error and stringer fields before the wrapped core encodes them.
type redactingCore struct{ zapcore.Core }

func (c redactingCore) With(fields []zapcore.Field) zapcore.Core {
	return redactingCore{c.Core.With(redactFields(fields))}
}

func (c redactingCore) Check(entry zapcore.Entry, checked *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(entry.Level) {
		return checked.AddCore(entry, c)
	}
	return checked
}

func (c redactingCore) Write(entry zapcore.Entry, fields []zapcore.Field) error {
	entry.Message = redact.Text(entry.Message)
	entry.Stack = redact.Text(entry.Stack)
	return c.Core.Write(entry, redactFields(fields))
}

func redactFields(fields []zapcore.Field) []zapcore.Field {
	result := make([]zapcore.Field, len(fields))
	for i, field := range fields {
		switch field.Type {
		case zapcore.StringType:
			field.String = redact.Text(field.String)
		case zapcore.ByteStringType:
			field = zap.String(field.Key, redact.Text(string(field.Interface.([]byte))))
		case zapcore.ErrorType:
			if err, ok := field.Interface.(error); ok && err != nil {
				field = zap.String(field.Key, redact.Text(err.Error()))
			}
		case zapcore.StringerType:
			if value, ok := field.Interface.(fmt.Stringer); ok && value != nil {
				field = zap.String(field.Key, redact.Text(safeString(value)))
			}
		case zapcore.ReflectType, zapcore.ObjectMarshalerType, zapcore.ArrayMarshalerType, zapcore.InlineMarshalerType:
			// Structured values could carry secrets in nested strings; keep
			// only their redacted textual form.
			field = zap.String(field.Key, redact.Text(fmt.Sprintf("%+v", field.Interface)))
		}
		result[i] = field
	}
	return result
}

// safeString tolerates a Stringer that panics on a nil receiver, as zap does.
func safeString(value fmt.Stringer) (text string) {
	defer func() {
		if recover() != nil {
			text = "<nil>"
		}
	}()
	return value.String()
}
