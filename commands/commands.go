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

package commands

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"adgui/commands/resolvconf"
	"adgui/commands/sudowrap"
	"adgui/config"
	"adgui/locations"
)

// startDelay is how long a status check requested through checkReqs waits
// before running. The very first check runs at once (see statusCheckLoop).
const startDelay = 3 * time.Second

// maxPasswordAttempts is how many times the sudo password dialog is shown for
// one privileged operation before the operation is abandoned.
const maxPasswordAttempts = 3

var (
	// ErrSudoPasswordRequired is returned when sudo auth was cancelled or empty.
	ErrSudoPasswordRequired = errors.New("sudo password required")
	// ErrSudoPasswordPrompt is returned when the UI password prompt is not configured.
	ErrSudoPasswordPrompt = errors.New("sudo password prompt not configured")
)

// PasswordPrompt requests the user's sudo password from the UI layer.
// retry is true when the previously entered password was rejected by sudo,
// so the dialog can tell the user the last attempt was wrong.
type PasswordPrompt func(retry bool) ([]byte, error)

// messages captured from adguard-cli stdout
const (
	statusDisconnected = "VPN is disconnected"
	statusConnectedTo  = "Successfully Connected to"
)

// SiteExclusionMode represents CLI exclusion mode.
type SiteExclusionMode string

const (
	SiteExclusionModeGeneral   SiteExclusionMode = "general"
	SiteExclusionModeSelective SiteExclusionMode = "selective"
)

func (m SiteExclusionMode) String() string {
	return string(m)
}

func parseSiteExclusionMode(line string) SiteExclusionMode {
	lower := strings.ToLower(line)
	switch {
	case strings.Contains(lower, "selective"):
		return SiteExclusionModeSelective
	case strings.Contains(lower, "general"):
		return SiteExclusionModeGeneral
	default:
		return SiteExclusionModeGeneral
	}
}

// RunningCommand represents information about a currently executing CLI command.
// It includes the unique identifier, process ID, command executable path, arguments,
// and the time when the execution started.
type RunningCommand struct {
	ID        uint64
	PID       int
	Path      string
	Args      []string
	StartedAt time.Time
}

type VPNManager struct {
	statusTicker   *time.Ticker
	onStatusChange func()
	checkReqs      chan struct{}

	// all below protected by statemx
	statemx            sync.Mutex
	status             string
	location           string
	connectedLocation  locations.Location
	isConnected        bool
	siteExclusionsMode SiteExclusionMode
	lastStatusLog      string
	locationsCache     []locations.Location
	locationsCacheTime time.Time
	// connSeq increments on connect and disconnect. A status poll samples it
	// before calling the CLI and drops the result when the value changed, so a
	// stale poll cannot undo a newer resolv.conf apply or restore.
	connSeq uint64

	// dnsMx guards resolv.conf apply and restore.
	dnsMx sync.Mutex
	dns   *resolvconf.Manager

	// connection history (historyMx)
	historyMx        sync.Mutex
	history          []ConnectionHistoryEntry
	activeConnection *ConnectionHistoryEntry

	// startedAt is the moment the manager was created. A VPN found already
	// running by the first status poll is recorded in the history from this
	// moment, not from the moment the poll happened to finish. Written once
	// in New and read-only afterwards, so it needs no lock.
	startedAt time.Time

	// command queue tracking
	queueMx       sync.Mutex
	runningCmds   map[uint64]*exec.Cmd
	cmdInfos      map[uint64]RunningCommand
	nextCmdID     uint64
	onQueueChange func()

	sudoEnv        *sudowrap.Env
	passwordPrompt PasswordPrompt
	promptMx       sync.Mutex
	// sudoMx serializes password prompts so parallel privileged actions
	// share one dialog and one cached password instead of racing.
	sudoMx sync.Mutex
}

func New() *VPNManager {
	startedAt := time.Now()
	mgr := VPNManager{
		checkReqs:   make(chan struct{}, 1),
		runningCmds: make(map[uint64]*exec.Cmd),
		cmdInfos:    make(map[uint64]RunningCommand),
		startedAt:   startedAt,
	}
	if history, err := LoadConnectionHistory(); err != nil {
		fmt.Printf("load connections history error: %v\n", err)
	} else {
		mgr.history = history
	}

	enabled, err := config.AdguardSudoWrapEnabled()
	if err != nil {
		fmt.Printf("config read error for sudo wrap: %v\n", err)
		enabled = true
	}
	askpass, err := config.AdguardSudoAskpassEnabled()
	if err != nil {
		fmt.Printf("config read error for sudo askpass: %v\n", err)
		askpass = true
	}
	sudoEnv, err := sudowrap.Setup(enabled, askpass)
	if err != nil {
		fmt.Printf("sudo wrap setup error: %v\n", err)
	} else {
		mgr.sudoEnv = sudoEnv
	}

	mgr.initDNS()
	go mgr.statusCheckLoop()
	return &mgr
}

// SetPasswordPrompt configures the UI callback used to collect the sudo password.
func (v *VPNManager) SetPasswordPrompt(prompt PasswordPrompt) {
	v.promptMx.Lock()
	defer v.promptMx.Unlock()
	v.passwordPrompt = prompt
}

// EnsureSudoPassword validates or collects sudo credentials for privileged CLI operations.
// It is the single entry point for every privileged call: connect, disconnect, and
// the resolv.conf install/mv/ln/rm run through it. When askpass is disabled,
// elevation relies on sudo -n only (ticket / NOPASSWD). A valid sudo ticket is
// enough (wrapper uses sudo -n). Otherwise both the in-memory password and the
// on-disk .pass file are required for the askpass path. A wrong password is
// asked again; the session password stays in memory for all later privileged calls.
func (v *VPNManager) EnsureSudoPassword() error {
	if v.sudoEnv == nil || !v.sudoEnv.Enabled() {
		return nil
	}
	if !v.sudoEnv.AskpassEnabled() {
		return nil
	}

	v.sudoMx.Lock()
	defer v.sudoMx.Unlock()

	// Re-check under the lock: a parallel caller may have just stored it.
	if v.sudoEnv.HasValidTicket() || v.sudoEnv.ReadyForAskpass() {
		return nil
	}

	v.promptMx.Lock()
	prompt := v.passwordPrompt
	v.promptMx.Unlock()
	if prompt == nil {
		return ErrSudoPasswordPrompt
	}

	for attempt := range maxPasswordAttempts {
		password, err := prompt(attempt > 0)
		if err != nil {
			return err
		}
		if len(password) == 0 {
			sudowrapZero(password)
			return ErrSudoPasswordRequired
		}
		err = v.sudoEnv.SetPassword(password)
		sudowrapZero(password)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sudowrap.ErrInvalidPassword) {
			return err
		}
		// Wrong password: ask again. The dialog stays open for the next attempt.
	}

	return sudowrap.ErrInvalidPassword
}

// SudoEnvForTest exposes the sudo wrapper environment for tests that need to
// replace the real sudo ticket probe with a fake.
func (v *VPNManager) SudoEnvForTest() *sudowrap.Env {
	return v.sudoEnv
}

// Close finalizes the active connection history entry and wipes sudo session
// secrets together with the private wrapper directory. It never disconnects
// the VPN and never touches DNS: quitting the program keeps the tunnel up.
func (v *VPNManager) Close() error {
	// Runs before the sudoEnv check: the history must be saved even when the
	// sudo environment is not set up (early return below). Repeat calls are
	// safe because finalizeActiveConnectionLocked skips a missing entry.
	v.finalizeActiveConnection()

	if v.sudoEnv == nil {
		return nil
	}
	return v.sudoEnv.Close()
}

func sudowrapZero(password []byte) {
	for i := range password {
		password[i] = 0
	}
}

func (v *VPNManager) Location() string {
	v.statemx.Lock()
	defer v.statemx.Unlock()
	return v.location
}

func (v *VPNManager) ConnectedLocation() (locations.Location, bool) {
	v.statemx.Lock()
	defer v.statemx.Unlock()
	if !v.isConnected {
		return locations.Location{}, false
	}
	return v.connectedLocation, true
}

func (v *VPNManager) ConnectionHistory() []ConnectionHistoryEntry {
	v.historyMx.Lock()
	defer v.historyMx.Unlock()

	result := make([]ConnectionHistoryEntry, 0, len(v.history)+1)
	if v.activeConnection != nil {
		result = append(result, *v.activeConnection)
	}
	result = append(result, v.history...)
	if len(result) > maxHistoryEntries {
		result = result[:maxHistoryEntries]
	}
	return result
}

// PreviousConnectionHistory returns completed sessions only (excludes the active connection).
func (v *VPNManager) PreviousConnectionHistory() []ConnectionHistoryEntry {
	v.historyMx.Lock()
	defer v.historyMx.Unlock()

	result := make([]ConnectionHistoryEntry, len(v.history))
	copy(result, v.history)
	if len(result) > maxHistoryEntries {
		result = result[:maxHistoryEntries]
	}
	return result
}

func (v *VPNManager) Status() string {
	v.statemx.Lock()
	defer v.statemx.Unlock()
	return v.status
}

func (v *VPNManager) IsConnected() bool {
	v.statemx.Lock()
	defer v.statemx.Unlock()
	return v.isConnected
}

// DNSSubstituted reports whether adgui currently owns the system resolver
// and DNS management is turned on. Ownership is the resolv.conf backup that
// Restore puts back on disconnect. The connections panel and the tray status
// line show the DNS indicator only when this is true. A disabled
// ADGUARD_MANAGE_DNS, a config read error, or a resolver the CLI configured
// itself all return false, so nothing is added to the UI.
func (v *VPNManager) DNSSubstituted() bool {
	if v == nil {
		return false
	}
	enabled, err := config.AdguardManageDNSEnabled()
	if err != nil || !enabled {
		return false
	}
	v.dnsMx.Lock()
	defer v.dnsMx.Unlock()
	return v.dns != nil && v.dns.Pending()
}

func (v *VPNManager) SiteExclusionsMode() SiteExclusionMode {
	v.statemx.Lock()
	defer v.statemx.Unlock()
	if v.siteExclusionsMode == "" {
		return SiteExclusionModeGeneral
	}
	return v.siteExclusionsMode
}

func (v *VPNManager) SetStatusChangeCallback(callback func()) {
	v.statemx.Lock()
	defer v.statemx.Unlock()
	v.onStatusChange = callback
}

func (v *VPNManager) notifyStatusChange() {
	v.statemx.Lock()
	callback := v.onStatusChange
	v.statemx.Unlock()
	if callback != nil {
		callback()
	}
}

// RequestStatusCheck asks the status loop to run a check soon without blocking
// if a check is already queued.
func (v *VPNManager) RequestStatusCheck() {
	select {
	case v.checkReqs <- struct{}{}:
	default:
	}
}

func (v *VPNManager) executeCommand(args ...string) (string, error) {
	cmdPath := resolveCommandPath()
	cmd := exec.Command(cmdPath, args...)
	v.applySudoWrap(cmd)
	prepareCLICommand(cmd)

	outFile, err := attachOutputFile(cmd)
	if err != nil {
		return "", err
	}
	defer outFile.Close()

	if err := cmd.Start(); err != nil {
		return "", err
	}

	_, done := v.registerCommand(cmdPath, args, cmd)
	defer done()

	waitErr := cmd.Wait()
	output, readErr := readOutputFile(outFile)
	if waitErr == nil {
		waitErr = readErr
	}
	return output, waitErr
}

// prepareCLICommand detaches the child from the parent's controlling terminal so
// sudo inside adguardvpn-cli cannot prompt on the Konsole TTY that started adgui.
func prepareCLICommand(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// attachOutputFile wires the command's stdout and stderr to an unlinked
// temporary file instead of a pipe.
//
// Why not a bytes.Buffer: for an io.Writer that is not an *os.File, exec puts
// an os.Pipe between the child and a copying goroutine in adgui. adgui
// deliberately detaches CLI children (Setsid) and does not kill them on exit,
// so when adgui terminates while a (possibly slow, e.g. network-timing-out)
// adguardvpn-cli is still running, the read end of that pipe dies with adgui.
// adguardvpn-cli then gets EPIPE on its next print to stdout and kills itself
// with SIGABRT (a fmt assertion "cannot write to file"), leaving a coredump.
// A regular file has no reader side and can never fail with EPIPE, so the CLI
// always survives writing its own output, no matter when adgui exits.
func attachOutputFile(cmd *exec.Cmd) (*os.File, error) {
	f, err := os.CreateTemp("", "adgui-cli-output-*")
	if err != nil {
		return nil, fmt.Errorf("create temp output file: %w", err)
	}
	// Unlink right away: the descriptor stays valid and the kernel reclaims
	// the file on close even if adgui crashes in between.
	if err := os.Remove(f.Name()); err != nil {
		f.Close()
		return nil, fmt.Errorf("unlink temp output file: %w", err)
	}
	cmd.Stdout = f
	cmd.Stderr = f
	return f, nil
}

// readOutputFile returns everything the command wrote to the output file.
func readOutputFile(f *os.File) (string, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("rewind output file: %w", err)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return "", fmt.Errorf("read output file: %w", err)
	}
	return string(data), nil
}

func (v *VPNManager) registerCommand(path string, args []string, cmd *exec.Cmd) (uint64, func()) {
	v.queueMx.Lock()
	v.nextCmdID++
	id := v.nextCmdID

	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}

	v.runningCmds[id] = cmd
	v.cmdInfos[id] = RunningCommand{
		ID:        id,
		PID:       pid,
		Path:      path,
		Args:      args,
		StartedAt: time.Now(),
	}
	callback := v.onQueueChange
	v.queueMx.Unlock()

	if callback != nil {
		callback()
	}

	return id, func() {
		v.queueMx.Lock()
		delete(v.runningCmds, id)
		delete(v.cmdInfos, id)
		callback := v.onQueueChange
		v.queueMx.Unlock()

		if callback != nil {
			callback()
		}
	}
}

// RunningCommands returns a list of all currently running CLI commands.
// The returned slice is a snapshot of the current state and is safe for concurrent read.
func (v *VPNManager) RunningCommands() []RunningCommand {
	v.queueMx.Lock()
	defer v.queueMx.Unlock()

	cmds := make([]RunningCommand, 0, len(v.cmdInfos))
	for _, info := range v.cmdInfos {
		cmds = append(cmds, info)
	}
	return cmds
}

// SetCommandQueueChangeCallback sets a function to be called when the command queue changes.
func (v *VPNManager) SetCommandQueueChangeCallback(callback func()) {
	v.queueMx.Lock()
	defer v.queueMx.Unlock()
	v.onQueueChange = callback
}

// KillCommand attempts to terminate a specific running command by its ID.
// It sends SIGTERM first, and falls back to SIGKILL if the process does not terminate.
func (v *VPNManager) KillCommand(id uint64) error {
	v.queueMx.Lock()
	cmd, ok := v.runningCmds[id]
	info, hasInfo := v.cmdInfos[id]
	v.queueMx.Unlock()

	if !ok || cmd == nil || cmd.Process == nil {
		return fmt.Errorf("command not found or not running")
	}

	pid := cmd.Process.Pid
	if hasInfo && info.PID != 0 {
		pid = info.PID
	}

	killCmdStr, err := config.AdguardKillCmd()
	if err != nil {
		fmt.Printf("Config read error for kill cmd: %v\n", err)
	}

	if killCmdStr != "" {
		fields := strings.Fields(killCmdStr)
		if len(fields) > 0 {
			fields = append(fields, fmt.Sprintf("%d", pid))
			killCmd := exec.Command(fields[0], fields[1:]...)
			output, err := killCmd.CombinedOutput()
			if err != nil {
				return fmt.Errorf("failed to run kill command %v: %w (output: %s)", fields, err, string(output))
			}
			return nil
		}
	}

	err = cmd.Process.Signal(syscall.SIGTERM)
	if err != nil {
		return cmd.Process.Kill()
	}

	go func(p *os.Process) {
		time.Sleep(500 * time.Millisecond)
		if err := p.Signal(syscall.Signal(0)); err == nil {
			_ = p.Kill()
		}
	}(cmd.Process)

	return nil
}

// KillAllCommands terminates all currently running CLI commands.
func (v *VPNManager) KillAllCommands() {
	v.queueMx.Lock()
	ids := make([]uint64, 0, len(v.runningCmds))
	for id := range v.runningCmds {
		ids = append(ids, id)
	}
	v.queueMx.Unlock()

	for _, id := range ids {
		_ = v.KillCommand(id)
	}
}

func resolveCommandPath() string {
	cmdPath, err := config.AdguardCmd()
	if err != nil {
		fmt.Printf("Config read error: %v\n", err)
		return "adguardvpn-cli"
	}
	return cmdPath
}

func (v *VPNManager) applySudoWrap(cmd *exec.Cmd) {
	if v.sudoEnv != nil {
		v.sudoEnv.Apply(cmd)
	}
}

func (v *VPNManager) ConnectAuto() {
	if err := v.EnsureSudoPassword(); err != nil {
		fmt.Printf("sudo auth error: %v\n", err)
		return
	}
	seq := v.connectionSeq()
	// Получаем список локаций
	output, err := v.executeCommand("connect")
	if err != nil {
		fmt.Printf("Could not connect: %s: %s\n", err, output)
		return
	}
	if newSeq, ok := v.tryBump(seq); ok {
		_ = v.syncDNS(output, newSeq)
	}
	v.RequestStatusCheck()
}

func (v *VPNManager) ListLocations() []locations.Location {
	// Получаем список локаций
	output, err := v.executeCommand("list-locations")
	if err != nil {
		fmt.Printf("List locations error: %v\nOutput: %s\n", err, output)
		return nil
	}

	// Парсим список локаций
	actualLocations := locations.ParseLocations(output)
	if len(actualLocations) == 0 {
		fmt.Println("No locations found")
		return nil
	}
	return actualLocations
}

func (v *VPNManager) ConnectToLocation(loc locations.Location) {
	if err := v.EnsureSudoPassword(); err != nil {
		fmt.Printf("sudo auth error: %v\n", err)
		return
	}
	seq := v.connectionSeq()
	output, err := v.executeCommand("connect", "-l", loc.City)
	if err != nil {
		fmt.Printf("Connect to location error: %v\nOutput: %s\n", err, output)
		return
	}
	newSeq, ok := v.tryBump(seq)
	if !ok {
		return
	}
	if strings.Contains(output, statusConnectedTo) {
		v.applyConnected(loc)
	}
	if v.syncDNS(output, newSeq) {
		v.notifyStatusChange()
	}
}

// applyConnected records a connection established from now on: an explicit
// connect by the user, or a connection the app itself has just made.
func (v *VPNManager) applyConnected(loc locations.Location) {
	v.applyConnectedAt(loc, time.Now())
}

// applyConnectedAt is applyConnected with the session start time given by the
// caller. startedAt is used only when a new history entry is opened; a repeat
// report of the same location leaves the existing entry untouched.
func (v *VPNManager) applyConnectedAt(loc locations.Location, startedAt time.Time) {
	v.statemx.Lock()
	wasConnected := v.isConnected
	prevLoc := v.connectedLocation
	v.isConnected = true
	v.location = loc.City
	v.connectedLocation = loc
	callback := v.onStatusChange
	v.statemx.Unlock()

	v.updateConnectionHistory(wasConnected, prevLoc, loc, startedAt)

	if callback != nil {
		callback()
	}
}

func (v *VPNManager) applyDisconnected() {
	v.statemx.Lock()
	wasConnected := v.isConnected
	v.isConnected = false
	v.location = ""
	v.connectedLocation = locations.Location{}
	callback := v.onStatusChange
	v.statemx.Unlock()

	if wasConnected {
		v.finalizeActiveConnection()
	}

	if callback != nil {
		callback()
	}
}

func locationsEqual(a, b locations.Location) bool {
	return strings.EqualFold(a.City, b.City) && strings.EqualFold(a.Country, b.Country)
}

// updateConnectionHistory opens a history entry for newLoc when the app was
// not connected before, or when the location changed (the previous entry is
// finalized first). A repeated report of the same location changes nothing.
// startedAt is the start time of the entry that may be opened.
func (v *VPNManager) updateConnectionHistory(wasConnected bool, prevLoc, newLoc locations.Location, startedAt time.Time) {
	v.historyMx.Lock()
	defer v.historyMx.Unlock()

	if wasConnected && !locationsEqual(prevLoc, newLoc) {
		v.finalizeActiveConnectionLocked()
		v.startActiveConnectionLocked(newLoc, startedAt)
		return
	}
	if !wasConnected {
		v.startActiveConnectionLocked(newLoc, startedAt)
	}
}

// startActiveConnectionLocked opens a new active history entry. The caller
// holds historyMx and passes the session start time explicitly: it is the
// application start for a VPN found already running, otherwise the current
// moment.
func (v *VPNManager) startActiveConnectionLocked(loc locations.Location, startedAt time.Time) {
	entry := ConnectionHistoryEntry{
		City:      loc.City,
		Country:   loc.Country,
		Ping:      loc.Ping,
		StartedAt: startedAt,
	}
	v.activeConnection = &entry
}

func (v *VPNManager) finalizeActiveConnection() {
	v.historyMx.Lock()
	defer v.historyMx.Unlock()
	v.finalizeActiveConnectionLocked()
}

func (v *VPNManager) finalizeActiveConnectionLocked() {
	if v.activeConnection == nil {
		return
	}
	now := time.Now()
	v.activeConnection.EndedAt = &now
	v.history = prependHistoryEntry(v.history, *v.activeConnection)
	if len(v.history) > maxHistoryEntries {
		v.history = v.history[:maxHistoryEntries]
	}
	v.activeConnection = nil
	if err := SaveConnectionHistory(v.history); err != nil {
		fmt.Printf("save connections history error: %v\n", err)
	}
}

func prependHistoryEntry(entries []ConnectionHistoryEntry, entry ConnectionHistoryEntry) []ConnectionHistoryEntry {
	result := make([]ConnectionHistoryEntry, 0, len(entries)+1)
	result = append(result, entry)
	result = append(result, entries...)
	return result
}

func (v *VPNManager) resolveLocation(cityName string) locations.Location {
	if cityName == "" {
		return locations.Location{}
	}

	v.statemx.Lock()
	cached := v.locationsCache
	cacheTime := v.locationsCacheTime
	v.statemx.Unlock()

	if len(cached) == 0 || time.Since(cacheTime) > 5*time.Minute {
		cached = v.ListLocations()
		v.statemx.Lock()
		v.locationsCache = cached
		v.locationsCacheTime = time.Now()
		v.statemx.Unlock()
	}

	if found := locations.FindByCity(cached, cityName); found != nil {
		return *found
	}
	return locations.Location{City: cityName, Ping: -1}
}

var ansiStripRegex = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func (v *VPNManager) CLIVersion() string {
	cmdPath := resolveCommandPath()
	cmd := exec.Command(cmdPath, "--version")
	v.applySudoWrap(cmd)
	prepareCLICommand(cmd)
	outFile, err := attachOutputFile(cmd)
	if err != nil {
		fmt.Printf("CLI version error: %v\n", err)
		return "unavailable"
	}
	defer outFile.Close()
	if err := cmd.Run(); err != nil {
		fmt.Printf("CLI version error: %v\n", err)
		return "unavailable"
	}
	output, err := readOutputFile(outFile)
	if err != nil {
		fmt.Printf("CLI version error: %v\n", err)
		return "unavailable"
	}
	output = ansiStripRegex.ReplaceAllString(output, "")
	output = strings.TrimSpace(output)
	if output == "" {
		return "unavailable"
	}
	return output
}

func (v *VPNManager) Disconnect() {
	if err := v.EnsureSudoPassword(); err != nil {
		fmt.Printf("sudo auth error: %v\n", err)
		return
	}
	seq := v.connectionSeq()
	output, err := v.executeCommand("disconnect")
	if err != nil {
		fmt.Printf("Disconnect error: %v\nOutput: %s\n", err, output)
		return
	}
	newSeq, ok := v.tryBump(seq)
	if !ok {
		return
	}

	v.statemx.Lock()
	v.status = statusDisconnected
	v.statemx.Unlock()
	v.applyDisconnected()
	v.restoreDNS(newSeq)
}

func (v *VPNManager) License() string {
	output, err := v.executeCommand("license")
	if err != nil {
		fmt.Printf("Show license error: %v\nOutput: %s\n", err, output)
		return ""
	}
	return output
}

// GetSiteExclusions retrieves current exclusion mode and domain list from CLI output.
func (v *VPNManager) GetSiteExclusions() (SiteExclusionMode, []string, error) {
	output, err := v.executeCommand("site-exclusions", "show")
	if err != nil {
		return SiteExclusionModeGeneral, nil, fmt.Errorf("site-exclusions show failed: %w, output: %s", err, output)
	}

	lines := strings.Split(output, "\n")
	mode := SiteExclusionModeGeneral
	var exclusions []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		// Parse header lines like "Exclusions for GENERAL mode:"
		if strings.Contains(strings.ToLower(trimmed), "exclusions for") {
			mode = parseSiteExclusionMode(trimmed)
			continue
		}
		// Treat any remaining non-empty line as a domain entry.
		exclusions = append(exclusions, trimmed)
	}
	v.statemx.Lock()
	v.siteExclusionsMode = mode
	v.statemx.Unlock()
	return mode, exclusions, nil
}

// AddSiteExclusion appends a domain to the exclusions list via CLI.
func (v *VPNManager) AddSiteExclusion(domain string) error {
	output, err := v.executeCommand("site-exclusions", "add", domain)
	if err != nil {
		return fmt.Errorf("site-exclusions add failed: %w, output: %s", err, output)
	}
	return nil
}

// RemoveSiteExclusion removes a domain from the exclusions list via CLI.
func (v *VPNManager) RemoveSiteExclusion(domain string) error {
	output, err := v.executeCommand("site-exclusions", "remove", domain)
	if err != nil {
		return fmt.Errorf("site-exclusions remove failed: %w, output: %s", err, output)
	}
	return nil
}

// SetSiteExclusionsMode switches the site exclusions mode in AdGuard VPN.
// Detailed explanation: It saves the domains of the previous mode to its corresponding file,
// executes the CLI mode switch command, loads the domains for the new target mode from its file,
// and applies them to the CLI.
func (v *VPNManager) SetSiteExclusionsMode(mode SiteExclusionMode, domains []string) error {
	prevMode := v.SiteExclusionsMode()

	if err := SaveExclusionsForMode(prevMode, domains); err != nil {
		return fmt.Errorf("failed to save exclusions for previous mode %s: %w", prevMode, err)
	}

	output, err := v.executeCommand("site-exclusions", "mode", mode.String())
	if err != nil {
		return fmt.Errorf("site-exclusions mode %s failed: %w, output: %s", mode, err, output)
	}

	newDomains, err := LoadExclusionsForMode(mode)
	if err != nil {
		return fmt.Errorf("failed to load exclusions for target mode %s: %w", mode, err)
	}

	for _, domain := range newDomains {
		if strings.TrimSpace(domain) == "" {
			continue
		}
		if err := v.AddSiteExclusion(domain); err != nil {
			return fmt.Errorf("re-applying domain %s failed: %w", domain, err)
		}
	}

	v.statemx.Lock()
	v.siteExclusionsMode = mode
	v.statemx.Unlock()
	return nil
}

// statusCheckLoop is the only status poller. The first check runs at once:
// when the app starts with the VPN already up, the running session has to be
// found and recorded without waiting for the user to connect explicitly. The
// loop runs in its own goroutine, so New returns before the CLI is invoked.
func (v *VPNManager) statusCheckLoop() {
	v.checkStatusAt(v.startedAt)

	// Regular checks
	v.statusTicker = time.NewTicker(60 * time.Second)
	defer v.statusTicker.Stop()
	for {
		select {
		case <-v.checkReqs:
			time.Sleep(startDelay)
			v.checkStatus()
		case <-v.statusTicker.C:
			v.checkStatus()
		}
	}
}

func (v *VPNManager) shouldLogStatusCheck(key string) bool {
	v.statemx.Lock()
	defer v.statemx.Unlock()
	if v.lastStatusLog == key {
		return false
	}
	v.lastStatusLog = key
	return true
}

// checkStatus polls the CLI once. A session it finds running starts now.
func (v *VPNManager) checkStatus() {
	v.checkStatusAt(time.Now())
}

// checkStatusAt is checkStatus with the start time used for a session that
// this poll finds running for the first time.
func (v *VPNManager) checkStatusAt(startedAt time.Time) {
	seq := v.connectionSeq()
	output, err := v.executeCommand("status")
	if err != nil {
		if v.shouldLogStatusCheck("error:" + err.Error()) {
			fmt.Printf("Status check error: %v\n", err)
		}
		return
	}

	// A connect or disconnect that landed while this poll was running owns DNS.
	if v.connectionSeq() != seq {
		return
	}

	v.statemx.Lock()
	v.status = output
	v.statemx.Unlock()

	// Проверяем статус
	if strings.Contains(output, statusDisconnected) {
		if v.shouldLogStatusCheck("disconnected") {
			fmt.Printf("status check: disconnected\n")
		}
		v.applyDisconnected()
		v.restoreDNS(seq)
		return
	}
	if strings.Contains(output, "Connected to") {
		locationName := ParseLocationFromStatus(output)
		loc := v.resolveLocation(locationName)
		if v.connectionSeq() != seq {
			return
		}
		if v.shouldLogStatusCheck("connected:" + locationName) {
			fmt.Printf("status check: connected to %s\n", locationName)
		}
		v.applyConnectedAt(loc, startedAt)
		if v.syncDNS(output, seq) {
			v.notifyStatusChange()
		}
	}
}

func (v *VPNManager) initDNS() {
	base, err := GetDataDir()
	if err != nil {
		fmt.Printf("dns state dir error: %v\n", err)
		return
	}
	dir := filepath.Join(base, "dns")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Printf("dns state dir error: %v\n", err)
		return
	}
	v.dns = &resolvconf.Manager{
		Target:   resolvconf.DefaultTarget,
		StateDir: dir,
		Run:      v.runPrivileged,
	}
}

func (v *VPNManager) connectionSeq() uint64 {
	v.statemx.Lock()
	defer v.statemx.Unlock()
	return v.connSeq
}

func (v *VPNManager) tryBump(seen uint64) (uint64, bool) {
	v.statemx.Lock()
	defer v.statemx.Unlock()
	if v.connSeq != seen {
		return 0, false
	}
	v.connSeq++
	return v.connSeq, true
}

func (v *VPNManager) syncDNS(output string, seq uint64) bool {
	v.dnsMx.Lock()
	defer v.dnsMx.Unlock()
	if v.dns == nil || v.connectionSeq() != seq {
		return false
	}
	enabled, err := config.AdguardManageDNSEnabled()
	if err != nil {
		v.logDNS("config:"+err.Error(), "dns config read error: %v\n", err)
		return false
	}
	if !enabled {
		return false
	}
	needed, path := ParseDNSWarning(output)
	if !needed {
		return false
	}
	if path == "" {
		path, err = adguardResolvConfPath()
		if err != nil {
			v.logDNS("path:"+err.Error(), "dns path error: %v\n", err)
			return false
		}
	}
	wasPending := v.dns.Pending()
	if err := v.dns.Apply(path); err != nil {
		v.logDNS("apply:"+err.Error(), "dns apply error: %v\n", err)
		return false
	}
	return !wasPending && v.dns.Pending()
}

func (v *VPNManager) restoreDNS(seq uint64) {
	v.dnsMx.Lock()
	defer v.dnsMx.Unlock()
	if v.dns == nil || !v.dns.Pending() || v.connectionSeq() != seq {
		return
	}
	if err := v.dns.Restore(); err != nil {
		v.logDNS("restore:"+err.Error(), "dns restore error: %v\n", err)
	}
}

func (v *VPNManager) logDNS(key, format string, args ...any) {
	if v.shouldLogStatusCheck("dns:" + key) {
		fmt.Printf(format, args...)
	}
}

func adguardResolvConfPath() (string, error) {
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "adguardvpn-cli", "resolv.conf"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve adguard resolv.conf path: %w", err)
	}
	return filepath.Join(home, ".local", "share", "adguardvpn-cli", "resolv.conf"), nil
}

// runPrivileged executes a privileged helper (install, mv, ln, rm) through the
// sudo wrapper. It goes through the same EnsureSudoPassword gate as the VPN
// connect/disconnect operations, so the password dialog is shown whenever the
// helper needs elevation. When sudo rejects the credentials (expired ticket or
// a password changed since it was cached), the stored password is dropped and
// the user is asked again before the command is retried once.
func (v *VPNManager) runPrivileged(name string, args ...string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("privileged command name is required")
	}
	if v.sudoEnv == nil {
		return errors.New("sudo environment is not initialized")
	}

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			// The cached password no longer works: forget it so the next
			// EnsureSudoPassword call prompts for a fresh one.
			v.sudoEnv.ClearPassword()
		}
		if err := v.EnsureSudoPassword(); err != nil {
			return err
		}
		output, err := v.runPrivilegedOnce(name, args)
		if err == nil {
			return nil
		}
		lastErr = err
		if !sudowrap.IsAuthFailure(output) {
			return err
		}
	}
	return lastErr
}

// runPrivilegedOnce runs the helper once and returns the combined sudo output
// alongside any error so the caller can classify an authentication failure.
func (v *VPNManager) runPrivilegedOnce(name string, args []string) (string, error) {
	cmd, err := v.sudoEnv.Command(name, args...)
	if err != nil {
		return "", err
	}
	outFile, err := attachOutputFile(cmd)
	if err != nil {
		return "", err
	}
	defer outFile.Close()
	if err := cmd.Start(); err != nil {
		return "", err
	}
	_, done := v.registerCommand(name, args, cmd)
	defer done()
	if err := cmd.Wait(); err != nil {
		output, _ := readOutputFile(outFile)
		msg := strings.TrimSpace(output)
		if msg == "" {
			return msg, fmt.Errorf("privileged %s: %w", name, err)
		}
		return msg, fmt.Errorf("privileged %s: %w (%s)", name, err, msg)
	}
	return "", nil
}
