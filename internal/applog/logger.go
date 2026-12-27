package applog

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	maxLogFileBytes = 256 * 1024
	maxRingEntries  = 120
)

var (
	reIPv4Port = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d{1,5})?\b`)
	reCredsURL = regexp.MustCompile(`(?i)\b(socks5h?|https?)://[^\s]+`)
)

// Logger writes privacy-safe operational logs with automatic size rotation and an in-memory ring buffer.
type Logger struct {
	mu      sync.Mutex
	path    string
	entries []string
}

func New(logPath string) *Logger {
	if logPath != "" {
		_ = os.MkdirAll(filepath.Dir(logPath), 0o755)
	}
	return &Logger{
		path:    logPath,
		entries: make([]string, 0, 32),
	}
}

func (l *Logger) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

func (l *Logger) Infof(format string, args ...any) {
	l.write("INFO", fmt.Sprintf(format, args...))
}

func (l *Logger) Warnf(format string, args ...any) {
	l.write("WARN", fmt.Sprintf(format, args...))
}

func (l *Logger) Errorf(format string, args ...any) {
	l.write("ERR", fmt.Sprintf(format, args...))
}

func (l *Logger) Recent(n int) []string {
	if l == nil || n <= 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.entries) == 0 {
		return nil
	}
	if n > len(l.entries) {
		n = len(l.entries)
	}
	out := make([]string, n)
	copy(out, l.entries[len(l.entries)-n:])
	return out
}

// Sanitize removes raw proxy URLs and non-loopback IP addresses so logs never leak sensitive endpoints.
func Sanitize(msg string) string {
	msg = reCredsURL.ReplaceAllStringFunc(msg, func(m string) string {
		if strings.Contains(m, "127.0.0.1") || strings.Contains(strings.ToLower(m), "localhost") {
			return m
		}
		if idx := strings.Index(m, "://"); idx > 0 {
			return strings.ToUpper(m[:idx]) + "://[hidden]"
		}
		return "[hidden-url]"
	})
	msg = reIPv4Port.ReplaceAllStringFunc(msg, func(m string) string {
		if strings.HasPrefix(m, "127.0.0.1") {
			return m
		}
		return "[hidden-ip]"
	})
	return strings.TrimSpace(msg)
}

func (l *Logger) write(level, msg string) {
	if l == nil {
		return
	}
	clean := Sanitize(msg)
	line := fmt.Sprintf("%s [%s] %s", time.Now().Format("2006-01-02 15:04:05"), level, clean)

	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.entries) >= maxRingEntries {
		copy(l.entries, l.entries[1:])
		l.entries[len(l.entries)-1] = line
	} else {
		l.entries = append(l.entries, line)
	}

	if l.path == "" {
		return
	}
	if info, err := os.Stat(l.path); err == nil && info.Size() >= maxLogFileBytes {
		l.rotateLocked()
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line + "\n")
	_ = f.Close()
}

func (l *Logger) rotateLocked() {
	data, err := os.ReadFile(l.path)
	if err != nil || len(data) <= maxLogFileBytes/2 {
		return
	}
	keep := data[len(data)-maxLogFileBytes/2:]
	if nl := strings.IndexByte(string(keep), '\n'); nl >= 0 && nl+1 < len(keep) {
		keep = keep[nl+1:]
	}
	_ = os.WriteFile(l.path, keep, 0o600)
}
