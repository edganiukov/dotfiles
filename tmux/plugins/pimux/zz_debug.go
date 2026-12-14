package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// TEMPORARY instrumentation.
func debugf(format string, args ...any) {
	dir := os.Getenv("TEST_DIR")
	if dir == "" {
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, "debug.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, time.Now().Format("15:04:05.000")+" "+format+"\n", args...)
}

func describe(msg any) string {
	switch m := msg.(type) {
	case key:
		return m.name + "|" + m.text
	case rowsResult:
		return fmt.Sprintf("skipped=%v rows=%d err=%v defaults=%v", m.skipped, len(m.rows), m.err, m.defaults)
	case detailsResult:
		return fmt.Sprintf("changes=%+v", m.changes)
	case versionResult:
		return string(m)
	}
	return ""
}
