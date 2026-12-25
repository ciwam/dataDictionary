// Package logging 初始化 slog。
package logging

import (
	"log/slog"
	"os"
)

// New 创建 slog.Logger：text 或 json 格式，写 stderr；verbose 开启 debug 级。
func New(format string, verbose bool) *slog.Logger {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler
	if format == "json" {
		h = slog.NewJSONHandler(os.Stderr, opts)
	} else {
		h = slog.NewTextHandler(os.Stderr, opts)
	}
	return slog.New(h)
}
