package testutil

import (
	"bytes"
	"io"
	"log/slog"
	"testing"
	"time"
)

// DiscardLogger returns a slog.Logger that discards all records.
func DiscardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// BufLogger writes plain text into buf, tagged with src=tag so tests can tell loggers apart.
func BufLogger(buf *bytes.Buffer, tag string) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, nil)).With("src", tag)
}

// WaitFor polls cond until it returns true or the 3-second deadline expires.
func WaitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting: %s", what)
}

// Receive reads one value from ch or fails the test after 3 seconds.
func Receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for value")
		var zero T
		return zero
	}
}
