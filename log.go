package grain

import (
	"io"
	"log/slog"
	"os"
	"path"

	"gopkg.in/natefinch/lumberjack.v2"
)

// NewLogger builds the framework's standard logger — a rotating file (lumberjack) tee'd to
// stdout, text format, source trimmed to the base filename — WITHOUT touching any global.
// Pass the result to WithLogger to configure one system.
func NewLogger(name string, level slog.Level) *slog.Logger {
	const maxSize = 100
	r := &lumberjack.Logger{
		Filename:   name,
		LocalTime:  true,
		MaxSize:    maxSize,              //M
		MaxAge:     30,                   //Day
		MaxBackups: 100 * 1024 / maxSize, //Max 100G = 100 * 1024 / maxSize
		Compress:   false,
	}
	ar := io.MultiWriter(r, os.Stdout)
	return slog.New(slog.NewTextHandler(ar, &slog.HandlerOptions{
		AddSource: true,
		Level:     level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if a.Key == slog.SourceKey {
				if s, ok := a.Value.Any().(*slog.Source); ok && s != nil {
					s.File = path.Base(s.File)
					s.Function = ""
				}
			}
			return a
		}}))
}
