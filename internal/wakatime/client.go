package wakatime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/luojiego/winc-wakatime/internal/config"
)

const (
	// DefaultTimeout bounds each wakatime-cli invocation.
	DefaultTimeout = 30 * time.Second

	// MaxStatusTextLen matches Winc's status bar text limit (48 Unicode characters).
	MaxStatusTextLen = 48
)

// ErrCLINotFound is returned when wakatime-cli cannot be located in settings, ~/.wakatime, or PATH.
var ErrCLINotFound = errors.New("wakatime-cli not found")

// Heartbeat describes a single coding activity event to report to wakatime-cli.
type Heartbeat struct {
	Entity           string
	IsWrite          bool
	LineNo           int
	CursorPos        int
	LinesInFile      int
	AlternateProject string
	Language         string
	Time             time.Time
}

// CommandRunner abstracts subprocess execution for unit testing.
type CommandRunner interface {
	Run(ctx context.Context, binary string, args []string) (stdout, stderr string, err error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, binary string, args []string) (string, string, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	err := cmd.Run()
	return stdoutBuf.String(), stderrBuf.String(), err
}

// Client invokes wakatime-cli asynchronously with timeout and secret redaction.
type Client struct {
	store   *config.Store
	logger  *config.Logger
	runner  CommandRunner
	timeout time.Duration
	findCLI func(customPath string) (string, error)
}

// NewClient creates a WakaTime CLI client backed by os/exec.
func NewClient(store *config.Store, logger *config.Logger) *Client {
	return &Client{
		store:   store,
		logger:  logger,
		runner:  execRunner{},
		timeout: DefaultTimeout,
		findCLI: FindCLI,
	}
}

// FindCLI locates wakatime-cli in order:
// 1. User-configured cliPath setting
// 2. ~/.wakatime/wakatime-cli (plus platform/arch variants)
// 3. System PATH
func FindCLI(customPath string) (string, error) {
	if p := expandHome(strings.TrimSpace(customPath)); p != "" {
		if isExecutableFile(p) {
			return p, nil
		}
		if resolved, err := exec.LookPath(p); err == nil {
			return resolved, nil
		}
	}

	if home, err := os.UserHomeDir(); err == nil && home != "" {
		wakaDir := filepath.Join(home, ".wakatime")
		for _, name := range defaultCLICandidates(runtime.GOOS, runtime.GOARCH) {
			candidate := filepath.Join(wakaDir, name)
			if isExecutableFile(candidate) {
				return candidate, nil
			}
		}
	}

	if resolved, err := exec.LookPath("wakatime-cli"); err == nil {
		return resolved, nil
	}

	return "", ErrCLINotFound
}

func defaultCLICandidates(goos, goarch string) []string {
	if goos == "windows" {
		return []string{
			"wakatime-cli.exe",
			fmt.Sprintf("wakatime-cli-windows-%s.exe", goarch),
			"wakatime-cli-windows-amd64.exe",
			"wakatime-cli-windows-386.exe",
		}
	}
	return []string{
		"wakatime-cli",
		fmt.Sprintf("wakatime-cli-%s-%s", goos, goarch),
	}
}

func expandHome(p string) string {
	if p == "" || p[0] != '~' {
		return p
	}
	if len(p) > 1 && p[1] != '/' && p[1] != '\\' {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	return filepath.Join(home, p[1:])
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode().Perm()&0o111 != 0
}

// BuildHeartbeatArgs constructs CLI flags conforming to the official WakaTime plugin spec.
func BuildHeartbeatArgs(hb Heartbeat, pluginUA, apiKey string, debug bool) []string {
	args := []string{
		"--entity", hb.Entity,
		"--plugin", pluginUA,
	}
	if hb.IsWrite {
		args = append(args, "--write")
	}
	if hb.LineNo > 0 {
		args = append(args, "--lineno", strconv.Itoa(hb.LineNo))
	}
	if hb.CursorPos > 0 {
		args = append(args, "--cursorpos", strconv.Itoa(hb.CursorPos))
	}
	if hb.LinesInFile > 0 {
		args = append(args, "--lines-in-file", strconv.Itoa(hb.LinesInFile))
	}
	if hb.AlternateProject != "" {
		args = append(args, "--alternate-project", hb.AlternateProject)
	}
	if !hb.Time.IsZero() {
		args = append(args, "--time", strconv.FormatFloat(float64(hb.Time.UnixNano())/1e9, 'f', 3, 64))
	}
	if apiKey != "" {
		args = append(args, "--key", apiKey)
	}
	if debug {
		args = append(args, "--verbose")
	}
	return args
}

// RedactArgs returns a copy of args with sensitive values (such as --key) masked for logging.
func RedactArgs(args []string) []string {
	redacted := make([]string, len(args))
	copy(redacted, args)
	for i := 0; i < len(redacted); i++ {
		if redacted[i] == "--key" && i+1 < len(redacted) {
			redacted[i+1] = "[REDACTED]"
			i++
		} else if strings.HasPrefix(redacted[i], "--key=") {
			redacted[i] = "--key=[REDACTED]"
		}
	}
	return redacted
}

// SendHeartbeat sends a single heartbeat using wakatime-cli.
func (c *Client) SendHeartbeat(ctx context.Context, hb Heartbeat) error {
	snap := c.store.Snapshot()
	cliPath, err := c.findCLI(snap.CLIPath)
	if err != nil {
		return err
	}

	args := BuildHeartbeatArgs(hb, snap.PluginUA(), snap.APIKey, snap.Debug)
	c.logger.Debug("exec %s %v", cliPath, RedactArgs(args))

	runCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	stdout, stderr, err := c.runner.Run(runCtx, cliPath, args)
	if err != nil {
		c.logger.Error("wakatime-cli heartbeat failed: err=%v stderr=%q", err, strings.TrimSpace(stderr))
		return fmt.Errorf("wakatime-cli heartbeat failed: %w", err)
	}
	if snap.Debug && (strings.TrimSpace(stdout) != "" || strings.TrimSpace(stderr) != "") {
		c.logger.Debug("wakatime-cli heartbeat ok: stdout=%q stderr=%q", strings.TrimSpace(stdout), strings.TrimSpace(stderr))
	}
	return nil
}

// SyncOfflineActivity flushes heartbeats queued in ~/.wakatime/offline_heartbeats.bdb to the WakaTime API.
func (c *Client) SyncOfflineActivity(ctx context.Context) error {
	snap := c.store.Snapshot()
	cliPath, err := c.findCLI(snap.CLIPath)
	if err != nil {
		return err
	}

	args := []string{
		"--sync-offline-activity", "1000",
		"--plugin", snap.PluginUA(),
	}
	if snap.APIKey != "" {
		args = append(args, "--key", snap.APIKey)
	}
	if snap.Debug {
		args = append(args, "--verbose")
	}

	c.logger.Debug("exec %s %v", cliPath, RedactArgs(args))

	runCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	stdout, stderr, err := c.runner.Run(runCtx, cliPath, args)
	if err != nil {
		c.logger.Error("wakatime-cli --sync-offline-activity failed: err=%v stderr=%q", err, strings.TrimSpace(stderr))
		return fmt.Errorf("wakatime-cli --sync-offline-activity failed: %w", err)
	}
	if snap.Debug && (strings.TrimSpace(stdout) != "" || strings.TrimSpace(stderr) != "") {
		c.logger.Debug("wakatime-cli --sync-offline-activity ok: stdout=%q stderr=%q", strings.TrimSpace(stdout), strings.TrimSpace(stderr))
	}
	return nil
}

// Today queries today's coding time via `wakatime-cli --today --output text`.
func (c *Client) Today(ctx context.Context) (string, error) {
	snap := c.store.Snapshot()
	cliPath, err := c.findCLI(snap.CLIPath)
	if err != nil {
		return "", err
	}

	args := []string{
		"--today",
		"--output", "text",
		"--plugin", snap.PluginUA(),
	}
	if snap.APIKey != "" {
		args = append(args, "--key", snap.APIKey)
	}

	c.logger.Debug("exec %s %v", cliPath, RedactArgs(args))

	runCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	stdout, stderr, err := c.runner.Run(runCtx, cliPath, args)
	if err != nil {
		c.logger.Error("wakatime-cli --today failed: err=%v stderr=%q", err, strings.TrimSpace(stderr))
		return "", fmt.Errorf("wakatime-cli --today failed: %w", err)
	}

	text := strings.TrimSpace(stdout)
	if idx := strings.IndexAny(text, "\r\n"); idx >= 0 {
		text = strings.TrimSpace(text[:idx])
	}
	return text, nil
}

// FormatStatusText formats the status bar string within Winc's 48-character limit.
func FormatStatusText(today string) string {
	t := strings.TrimSpace(today)
	if t == "" {
		return "WakaTime"
	}
	out := "WakaTime: " + t
	runes := []rune(out)
	if len(runes) > MaxStatusTextLen {
		return string(runes[:MaxStatusTextLen-1]) + "…"
	}
	return out
}
