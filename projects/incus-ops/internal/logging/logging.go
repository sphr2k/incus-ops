// Package logging builds the process logger for warnings and errors.
//
// The logger writes redacted JSON lines to stderr, separate from the status
// events on stdout. Its level is a process setting only: it is not part of
// any manifest, so it never enters the management identity.
package logging

import (
	"encoding/json"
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

// EnvConfigKey is the Incus instance key that sets EnvLevel in a role.
const EnvConfigKey = "environment." + EnvLevel

// DefaultLevel keeps routine controller progress out of the instance log.
const DefaultLevel = zapcore.WarnLevel

// FlagUsage describes the -log-level flag of every command.
const FlagUsage = "Log level for stderr diagnostics: debug, info, warn or error (default warn, or " + EnvLevel + ")"

// Level resolves the log level. A non-empty flag value wins over the
// environment. flagName is the flag as the command spells it, for errors.
func Level(flagName, flag string, getenv func(string) string) (zapcore.Level, error) {
	value := strings.TrimSpace(flag)
	source := "the " + flagName + " flag"
	if value == "" && getenv != nil {
		value, source = strings.TrimSpace(getenv(EnvLevel)), EnvLevel
	}
	if value == "" {
		return DefaultLevel, nil
	}
	switch level, err := zapcore.ParseLevel(strings.ToLower(value)); {
	case err != nil, level < zapcore.DebugLevel, level > zapcore.ErrorLevel:
		return DefaultLevel, fmt.Errorf("invalid log level %q in %s: use debug, info, warn or error", value, source)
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
				field = zap.String(field.Key, redact.Text(safeString(err.Error)))
			}
		case zapcore.StringerType:
			if value, ok := field.Interface.(fmt.Stringer); ok && value != nil {
				field = zap.String(field.Key, redact.Text(safeString(value.String)))
			}
		case zapcore.ReflectType, zapcore.ObjectMarshalerType, zapcore.ArrayMarshalerType, zapcore.InlineMarshalerType:
			// Structured values could carry secrets in nested strings. Encode
			// them as their own marshaler or JSON encoding would, then keep
			// only the redacted text.
			field = zap.String(field.Key, redact.Text(structured(field)))
		}
		result[i] = field
	}
	return result
}

// structured renders a field through zap's map encoder, which honors the
// value's MarshalLogObject or JSON encoding instead of dumping its fields.
func structured(field zapcore.Field) (text string) {
	defer func() {
		if recover() != nil {
			text = "<unencodable>"
		}
	}()
	encoder := zapcore.NewMapObjectEncoder()
	field.AddTo(encoder)
	data, err := json.Marshal(encoder.Fields)
	if err != nil {
		return "<unencodable>"
	}
	return string(data)
}

// safeString tolerates a value that panics on a nil receiver, as zap does.
func safeString(value func() string) (text string) {
	defer func() {
		if recover() != nil {
			text = "<nil>"
		}
	}()
	return value()
}
