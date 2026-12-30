package config

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/luojiego/winc-wakatime/internal/protocol"
)

const PluginVersion = "0.1.0"

// Settings holds runtime configuration synchronized with Winc settings and credentials.
type Settings struct {
	APIKey           string
	CLIPath          string
	StatusBar        bool
	Debug            bool
	WincVersion      string
	WorkspacePath    string
	AlternateProject string
}

// PluginUA constructs the WakaTime --plugin user-agent string.
func (s Settings) PluginUA() string {
	ver := strings.TrimSpace(s.WincVersion)
	if ver == "" {
		ver = "0.4.0"
	}
	return fmt.Sprintf("winc/%s winc-wakatime/%s", ver, PluginVersion)
}

// Store provides concurrency-safe access to plugin Settings.
type Store struct {
	mu       sync.RWMutex
	settings Settings
}

// NewStore initializes a Store with default values.
func NewStore() *Store {
	return &Store{
		settings: Settings{
			StatusBar:   true,
			Debug:       false,
			WincVersion: "0.4.0",
		},
	}
}

// Snapshot returns a copy of the current settings.
func (s *Store) Snapshot() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.settings
}

// SetWincVersion records the host Winc version reported by winc/initialize.
func (s *Store) SetWincVersion(version string) {
	v := strings.TrimSpace(version)
	if v == "" {
		return
	}
	s.mu.Lock()
	s.settings.WincVersion = v
	s.mu.Unlock()
}

// SetAPIKey updates the secret API key retrieved via winc/getSecret.
func (s *Store) SetAPIKey(key string) {
	s.mu.Lock()
	s.settings.APIKey = strings.TrimSpace(key)
	s.mu.Unlock()
}

// UpdateWorkspace updates the active workspace folder and derives the alternate project name.
func (s *Store) UpdateWorkspace(loc *protocol.Location) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if loc == nil {
		s.settings.WorkspacePath = ""
		s.settings.AlternateProject = ""
		return
	}
	if p, ok := loc.LocalPath(); ok {
		clean := filepath.Clean(p)
		s.settings.WorkspacePath = clean
		base := filepath.Base(clean)
		if base == "." || base == string(filepath.Separator) || base == "" {
			base = ""
		}
		s.settings.AlternateProject = base
		return
	}
	s.settings.WorkspacePath = ""
	s.settings.AlternateProject = ""
}

// UpdateFromMap applies settings received from winc/initialize or winc/settingsChanged.
func (s *Store) UpdateFromMap(m map[string]any) {
	if m == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if v, ok := m["cliPath"]; ok {
		if str, ok := v.(string); ok {
			s.settings.CLIPath = strings.TrimSpace(str)
		}
	}
	if v, ok := m["statusBar"]; ok {
		if b, ok := v.(bool); ok {
			s.settings.StatusBar = b
		}
	}
	if v, ok := m["debug"]; ok {
		if b, ok := v.(bool); ok {
			s.settings.Debug = b
		}
	}
	// Defensive fallback if an API key is ever supplied directly in settings.
	if v, ok := m["apiKey"]; ok {
		if str, ok := v.(string); ok && strings.TrimSpace(str) != "" {
			s.settings.APIKey = strings.TrimSpace(str)
		}
	}
}

// Logger writes diagnostic messages to stderr (and optionally ~/.wakatime/winc-wakatime.log).
// It NEVER writes to stdout so JSON-RPC framing remains uncorrupted.
type Logger struct {
	mu     sync.Mutex
	stderr io.Writer
	debug  bool
	file   *os.File
}

// NewLogger creates a Logger targeting stderr.
func NewLogger(stderr io.Writer) *Logger {
	if stderr == nil {
		stderr = os.Stderr
	}
	return &Logger{stderr: stderr}
}

// SetDebug enables or disables debug logging and opens ~/.wakatime/winc-wakatime.log when enabled.
func (l *Logger) SetDebug(enabled bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.debug = enabled
	if enabled && l.file == nil {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			dir := filepath.Join(home, ".wakatime")
			if err := os.MkdirAll(dir, 0o755); err == nil {
				if f, err := os.OpenFile(filepath.Join(dir, "winc-wakatime.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
					l.file = f
				}
			}
		}
	} else if !enabled && l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}

// Close closes the optional debug log file.
func (l *Logger) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}

// Info logs an informational message.
func (l *Logger) Info(format string, args ...any) {
	l.write("INFO", format, args...)
}

// Error logs an error message.
func (l *Logger) Error(format string, args ...any) {
	l.write("ERROR", format, args...)
}

// Debug logs a verbose diagnostic message only when debug mode is enabled.
func (l *Logger) Debug(format string, args ...any) {
	l.mu.Lock()
	enabled := l.debug
	l.mu.Unlock()
	if !enabled {
		return
	}
	l.write("DEBUG", format, args...)
}

func (l *Logger) write(level, format string, args ...any) {
	line := fmt.Sprintf("%s [%s] %s\n", time.Now().Format(time.RFC3339), level, fmt.Sprintf(format, args...))
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = io.WriteString(l.stderr, line)
	if l.file != nil {
		_, _ = io.WriteString(l.file, line)
	}
}
