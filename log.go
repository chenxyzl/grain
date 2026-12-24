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
// Pass the returned *slog.Logger to WithLogger and close the returned io.Closer on shutdown
// to flush and release the underlying log file descriptor.
func NewLogger(name string, level slog.Level) (*slog.Logger, io.Closer) {
	const maxSize = 100
	r := &lumberjack.Logger{
		Filename:   name,
		LocalTime:  true,
		MaxSize:    maxSize,              // MB
		MaxAge:     30,                   // Days
		MaxBackups: 100 * 1024 / maxSize, // Max 100GB
		Compress:   false,
	}
	ar := io.MultiWriter(r, os.Stdout)
	logger := slog.New(slog.NewTextHandler(ar, &slog.HandlerOptions{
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
		},
	}))
	return logger, r
}
