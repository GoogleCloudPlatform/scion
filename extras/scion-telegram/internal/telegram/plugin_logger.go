package telegram

// In go-plugin mode the Hub reads the plugin's stderr and
// logs every line that is not hclog JSON at DEBUG, so warnings and errors of
// the plugin never reached the Hub journal (INFO). NewPluginLogger writes the
// hclog JSON shape (@level, @message, @timestamp) go-plugin parses, and the
// Hub logs each line at its own level.

import (
	"io"
	"log/slog"
	"strings"
)

// hclogTimeFormat is the @timestamp layout go-plugin parses (log_entry.go);
// any other layout makes it fall back to DEBUG for the whole line.
const hclogTimeFormat = "2006-01-02T15:04:05.000000Z07:00"

// NewPluginLogger returns a logger that writes hclog-compatible JSON lines to w.
func NewPluginLogger(w io.Writer, level slog.Leveler) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) > 0 {
				return a
			}
			// ReplaceAttr also sees the caller's own attributes: a "time" or
			// "level" attribute of another kind is left as it is (Value.Time
			// panics on a non-time value).
			switch a.Key {
			case slog.TimeKey:
				if a.Value.Kind() == slog.KindTime {
					return slog.String("@timestamp", a.Value.Time().Format(hclogTimeFormat))
				}
			case slog.LevelKey:
				if lvl, ok := a.Value.Any().(slog.Level); ok {
					return slog.String("@level", strings.ToLower(lvl.String()))
				}
			case slog.MessageKey:
				return slog.String("@message", a.Value.String())
			}
			return a
		},
	}))
}
