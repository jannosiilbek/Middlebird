package messenger

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/rs/zerolog"
)

// zlog adapts slog to the zerolog logger messagix expects. Debug and info
// output can include message contents and request dumps, so only warnings
// and errors pass, with scalar fields only.
func zlog(l *slog.Logger) zerolog.Logger {
	return zerolog.New(slogWriter{l: l.With("lib", "messagix")}).Level(zerolog.WarnLevel)
}

type slogWriter struct{ l *slog.Logger }

func (w slogWriter) Write(p []byte) (int, error) {
	var fields map[string]any
	if err := json.Unmarshal(p, &fields); err != nil {
		w.l.Warn(string(p))
		return len(p), nil //nolint:nilerr // unparseable lines are passed through, not dropped
	}
	level := slog.LevelWarn
	if lv, _ := fields[zerolog.LevelFieldName].(string); lv == "error" || lv == "fatal" || lv == "panic" {
		level = slog.LevelError
	}
	msg, _ := fields[zerolog.MessageFieldName].(string)
	var args []any
	for k, v := range fields {
		if k == zerolog.LevelFieldName || k == zerolog.MessageFieldName {
			continue
		}
		switch v.(type) {
		case string, float64, bool:
			args = append(args, k, v)
		}
	}
	w.l.Log(context.Background(), level, msg, args...)
	return len(p), nil
}
