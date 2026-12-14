// Copyright (C) 2026 Alexander Grafov <grafov@inet.name>
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package sudowrap

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

const (
	sudoName    = "sudo"
	askpassName = "askpass"
	passName    = ".pass"
	dirPerm     = 0o700
	passPerm    = 0o600
	execPerm    = 0o700

	defaultSafePath = "/usr/local/bin:/usr/bin:/bin"
)

var keptExactEnvKeys = map[string]struct{}{
	"HOME":                     {},
	"USER":                     {},
	"LOGNAME":                  {},
	"XDG_RUNTIME_DIR":          {},
	"XDG_DATA_HOME":            {},
	"XDG_CONFIG_HOME":          {},
	"XDG_CACHE_HOME":           {},
	"LANG":                     {},
	"DISPLAY":                  {},
	"WAYLAND_DISPLAY":          {},
	"XAUTHORITY":               {},
	"DBUS_SESSION_BUS_ADDRESS": {},
}

var (
	// ErrInvalidPassword is returned when sudo rejects the provided password.
	ErrInvalidPassword = errors.New("invalid sudo password")
)

// Env holds an isolated runtime directory with sudo and askpass wrappers.
// PATH is only injected into child processes via Apply; the parent process PATH is never changed.
type Env struct {
	enabled bool
	askpass bool
	dir     string
	// dirMx guards dir, the only field that changes after Setup: Close
	// clears it while the status loop may still be preparing a CLI call.
	// enabled and askpass are set once by Setup and never change.
	dirMx    sync.Mutex
	pass     []byte
	passMx   sync.Mutex
	realSudo string

	// ticketCheck and warm are test seams: nil means the real
	// sudo -n -v probe and sudo -A -v warmup run.
	ticketCheck func() bool
	warm        func(password []byte) error
}

// Setup creates a private runtime directory with sudo and askpass wrapper scripts.
// When enabled is false, Setup returns a disabled Env without creating files (askpass is ignored).
// When askpass is false, the wrapper only uses sudo -n (passwordless / ticket path).
func Setup(enabled, askpass bool) (*Env, error) {
	realSudo, err := resolveRealSudo()
	if err != nil {
		return nil, err
	}

	env := &Env{
		enabled:  enabled,
		askpass:  enabled && askpass,
		realSudo: realSudo,
	}
	if !enabled {
		return env, nil
	}

	dir, err := createRuntimeDir()
	if err != nil {
		return nil, err
	}
	env.dir = dir

	if err := env.writeScripts(); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return env, nil
}

func createRuntimeDir() (string, error) {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" {
		return os.MkdirTemp("", "adgui-sudo-")
	}

	pid := os.Getpid()
	dir := filepath.Join(base, "adgui", strconv.Itoa(pid))
	// A previous session that crashed may have left a directory with the same
	// PID, including an askpass .pass file. Wipe it so the password is never
	// reused across GUI restarts.
	if err := os.RemoveAll(dir); err != nil {
		return os.MkdirTemp("", "adgui-sudo-")
	}
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return os.MkdirTemp("", "adgui-sudo-")
	}
	if err := os.Chmod(dir, dirPerm); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func (e *Env) writeScripts() error {
	real := shellQuote(e.realSudo)

	var sudoScript string
	if e.askpass {
		pass := shellQuote(filepath.Join(e.dir, passName))
		// Use askpass when .pass exists; otherwise non-interactive -n on the real
		// command (ticket cache and command-specific NOPASSWD).
		sudoScript = "#!/bin/sh\n" +
			"REAL=" + real + "\n" +
			"PASS=" + pass + "\n" +
			"if [ -f \"$PASS\" ]; then\n" +
			"  exec \"$REAL\" -A \"$@\"\n" +
			"fi\n" +
			"exec \"$REAL\" -n \"$@\"\n"
	} else {
		sudoScript = "#!/bin/sh\n" +
			"REAL=" + real + "\n" +
			"exec \"$REAL\" -n \"$@\"\n"
	}
	if err := writeExecutable(filepath.Join(e.dir, sudoName), sudoScript); err != nil {
		return err
	}

	if !e.askpass {
		return nil
	}

	askpassScript := "#!/bin/sh\n" +
		"PASS=" + shellQuote(filepath.Join(e.dir, passName)) + "\n" +
		"[ -f \"$PASS\" ] || exit 1\n" +
		"cat \"$PASS\"\n"
	return writeExecutable(filepath.Join(e.dir, askpassName), askpassScript)
}

func writeExecutable(path, content string) error {
	if err := os.WriteFile(path, []byte(content), execPerm); err != nil {
		return err
	}
	return os.Chmod(path, execPerm)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func resolveRealSudo() (string, error) {
	candidates := []string{"/usr/bin/sudo", "/bin/sudo"}
	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	path, err := exec.LookPath("sudo")
	if err != nil {
		return "", fmt.Errorf("sudo not found: %w", err)
	}
	return path, nil
}

// Enabled reports whether the wrapper is active.
func (e *Env) Enabled() bool {
	return e != nil && e.enabled
}

// AskpassEnabled reports whether GUI askpass / .pass path is active.
func (e *Env) AskpassEnabled() bool {
	return e != nil && e.enabled && e.askpass
}

// Dir returns the private runtime directory path.
func (e *Env) Dir() string {
	if e == nil {
		return ""
	}
	return e.wrapperDir()
}

// wrapperDir is the directory the wrappers live in, empty when the wrapper is
// disabled or was closed.
func (e *Env) wrapperDir() string {
	e.dirMx.Lock()
	defer e.dirMx.Unlock()
	return e.dir
}

// HasPassword reports whether a session password is stored in memory.
func (e *Env) HasPassword() bool {
	if e == nil {
		return false
	}
	e.passMx.Lock()
	defer e.passMx.Unlock()
	return len(e.pass) > 0
}

// PassFileExists reports whether the on-disk askpass secret file is present.
func (e *Env) PassFileExists() bool {
	if e == nil {
		return false
	}
	dir := e.wrapperDir()
	if dir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, passName))
	return err == nil
}

// ReadyForAskpass reports whether memory and on-disk password are both available.
func (e *Env) ReadyForAskpass() bool {
	return e.HasPassword() && e.PassFileExists()
}

// NeedsPrompt reports whether elevation likely requires a password prompt.
func (e *Env) NeedsPrompt() bool {
	if e == nil || !e.enabled || !e.askpass {
		return false
	}
	return !e.HasValidTicket() && !e.ReadyForAskpass()
}

// HasValidTicket reports whether sudo credentials are currently cached. It is
// the entry point the commands layer uses before asking for a password.
func (e *Env) HasValidTicket() bool {
	if e == nil {
		return false
	}
	if e.ticketCheck != nil {
		return e.ticketCheck()
	}
	return ValidTicket(e.realSudo)
}

// SetAuthSeamForTest replaces the sudo ticket probe and password warmup with
// fakes. It exists for tests only; production code leaves both nil.
func (e *Env) SetAuthSeamForTest(ticketCheck func() bool, warm func(password []byte) error) {
	if e == nil {
		return
	}
	e.ticketCheck = ticketCheck
	e.warm = warm
}

// ValidTicket reports whether sudo credentials are currently cached.
func ValidTicket(realSudo string) bool {
	if realSudo == "" {
		var err error
		realSudo, err = resolveRealSudo()
		if err != nil {
			return false
		}
	}
	cmd := exec.Command(realSudo, "-n", "-v")
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd.Run() == nil
}

// Command prepares a privileged command that never prompts on a terminal.
// When the wrapper is enabled, the command runs through the private sudo wrapper
// (askpass when a .pass file exists, otherwise sudo -n) and receives the filtered
// child environment. When the wrapper is disabled, the command is `sudo -n`.
// The process is placed in a new session with no stdin. The caller starts it.
func (e *Env) Command(name string, args ...string) (*exec.Cmd, error) {
	if e == nil {
		return nil, errors.New("sudo environment is not initialized")
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("command name is required")
	}

	argv := append([]string{name}, args...)
	var cmd *exec.Cmd
	dir := e.wrapperDir()
	if e.enabled && dir != "" {
		wrapper := filepath.Join(dir, sudoName)
		cmd = exec.Command(wrapper, argv...)
		cmd.Env = buildChildEnv(dir, e.askpass)
	} else {
		if e.realSudo == "" {
			return nil, errors.New("sudo not found")
		}
		cmd = exec.Command(e.realSudo, append([]string{"-n"}, argv...)...)
	}
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd, nil
}

// Apply injects a filtered child environment with wrapper PATH and SUDO_ASKPASS.
// Parent process environment is never modified.
func (e *Env) Apply(cmd *exec.Cmd) {
	if e == nil || !e.enabled || cmd == nil {
		return
	}
	dir := e.wrapperDir()
	if dir == "" {
		return
	}
	cmd.Env = buildChildEnv(dir, e.askpass)
}

// buildChildEnv builds a whitelist-based environment for CLI and sudo children.
func buildChildEnv(wrapperDir string, askpass bool) []string {
	out := make([]string, 0, 24)
	for _, item := range os.Environ() {
		key, _, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		if !keepEnvKey(key) {
			continue
		}
		out = append(out, item)
	}

	pathValue := wrapperDir + string(os.PathListSeparator) + safePath(os.Getenv("PATH"))
	out = setEnvVar(out, "PATH", pathValue)
	// Present but empty: bash used as /bin/sh refills a missing TERM with "dumb"
	// and a missing SHELL with the login shell, which would leak a terminal hint.
	for _, key := range []string{"TERM", "COLORTERM", "KONSOLE_VERSION", "SSH_TTY", "SHELL"} {
		out = setEnvVar(out, key, "")
	}
	if askpass {
		out = setEnvVar(out, "SUDO_ASKPASS", filepath.Join(wrapperDir, askpassName))
	}
	return out
}

func keepEnvKey(key string) bool {
	if _, ok := keptExactEnvKeys[key]; ok {
		return true
	}
	if strings.HasPrefix(key, "LC_") {
		return true
	}
	return false
}

func safePath(parentPath string) string {
	parts := strings.Split(parentPath, string(os.PathListSeparator))
	cleaned := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		cleaned = append(cleaned, part)
	}
	if len(cleaned) == 0 {
		return defaultSafePath
	}
	return strings.Join(cleaned, string(os.PathListSeparator))
}

func setEnvVar(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, item := range env {
		if strings.HasPrefix(item, prefix) {
			out = append(out, prefix+value)
			replaced = true
			continue
		}
		out = append(out, item)
	}
	if !replaced {
		out = append(out, prefix+value)
	}
	return out
}

// SetPassword stores the password for askpass and warms the sudo ticket.
func (e *Env) SetPassword(password []byte) error {
	if e == nil || !e.enabled || !e.askpass {
		return nil
	}
	if len(password) == 0 {
		return ErrInvalidPassword
	}

	copyPass := append([]byte(nil), password...)
	if err := e.writePasswordFile(copyPass); err != nil {
		zeroBytes(copyPass)
		return err
	}

	if err := e.warmCredential(copyPass); err != nil {
		e.ClearPassword()
		zeroBytes(copyPass)
		return err
	}

	e.passMx.Lock()
	zeroBytes(e.pass)
	e.pass = copyPass
	e.passMx.Unlock()
	return nil
}

func (e *Env) writePasswordFile(password []byte) error {
	passPath := filepath.Join(e.wrapperDir(), passName)
	if err := os.WriteFile(passPath, append(password, '\n'), passPerm); err != nil {
		return err
	}
	return os.Chmod(passPath, passPerm)
}

// IsAuthFailure reports whether a privileged command failed because sudo did
// not accept credentials: a wrong or missing password, an expired ticket, or a
// rejected PAM authentication. It is the single classifier for sudo auth errors
// used by ticket warmup and by privileged command retry logic.
func IsAuthFailure(output string) bool {
	lower := strings.ToLower(output)
	switch {
	case strings.Contains(lower, "incorrect password attempt"),
		strings.Contains(lower, "a password is required"),
		strings.Contains(lower, "no password was provided"),
		strings.Contains(lower, "sorry, try again"),
		strings.Contains(lower, "authentication failure"):
		return true
	}
	return false
}

// warmCredential validates the freshly stored password, through the test hook
// when one is set, otherwise via the real sudo -A -v ticket warmup.
func (e *Env) warmCredential(password []byte) error {
	if e.warm != nil {
		return e.warm(password)
	}
	return e.warmTicket()
}

// warmTicket validates credentials via sudo -A (askpass), never via interactive TTY or -S stdin.
func (e *Env) warmTicket() error {
	cmd := exec.Command(e.realSudo, "-A", "-v")
	cmd.Env = buildChildEnv(e.wrapperDir(), true)
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		combined := stderr.String() + stdout.String()
		if IsAuthFailure(combined) {
			return ErrInvalidPassword
		}
		return fmt.Errorf("sudo ticket warmup failed: %w (%s)", err, strings.TrimSpace(combined))
	}
	return nil
}

// ClearPassword wipes the in-memory and on-disk password secret.
func (e *Env) ClearPassword() {
	if e == nil {
		return
	}
	e.passMx.Lock()
	zeroBytes(e.pass)
	e.pass = nil
	e.passMx.Unlock()

	dir := e.wrapperDir()
	if dir == "" {
		return
	}
	passPath := filepath.Join(dir, passName)
	data, err := os.ReadFile(passPath)
	if err == nil {
		zeroBytes(data)
	}
	_ = os.Remove(passPath)
}

// Close clears secrets and removes the runtime directory. It is safe to call
// while another goroutine is preparing a CLI command: the directory is
// detached under dirMx, and a command prepared after that runs without the
// wrapper, as it does with the wrapper disabled.
func (e *Env) Close() error {
	if e == nil {
		return nil
	}
	e.ClearPassword()

	e.dirMx.Lock()
	dir := e.dir
	e.dir = ""
	e.dirMx.Unlock()

	if dir == "" {
		return nil
	}
	return os.RemoveAll(dir)
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
