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
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/onsi/gomega"

	"adgui/locations"
)

// The app starts with the VPN already up: the first status poll has to find
// the running session and record it from the moment the app was started, not
// from the moment the poll finished.

var (
	startupParis = locations.Location{ISO: "FR", Country: "France", City: "PARIS", Ping: 46}
	startupRiga  = locations.Location{ISO: "LV", Country: "Latvia", City: "RIGA", Ping: 29}
)

const (
	statusConnectedParis = "Connected to PARIS in TUN mode, running on tun0\n"
	statusConnectedRiga  = "Connected to RIGA in TUN mode, running on tun0\n"
)

// newStartupManager builds a manager by hand, the way New() does, but without
// the status loop: the test drives the poll itself. The locations cache is
// primed so the poll needs no list-locations call.
func newStartupManager() *VPNManager {
	return &VPNManager{
		startedAt:          time.Now(),
		runningCmds:        make(map[uint64]*exec.Cmd),
		cmdInfos:           make(map[uint64]RunningCommand),
		locationsCache:     []locations.Location{startupParis, startupRiga},
		locationsCacheTime: time.Now(),
	}
}

// statusCLI replaces the CLI with a script that answers every invocation with
// the given status output.
func statusCLI(t *testing.T, output string) {
	t.Helper()
	script := filepath.Join(t.TempDir(), "adguardvpn-cli")
	body := "#!/bin/sh\ncat <<'EOF'\n" + output + "EOF\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write fake CLI: %v", err)
	}
	t.Setenv("ADGUARD_CMD", script)
	t.Setenv("ADGUARD_MANAGE_DNS", "0")
}

func TestStartupDetectsRunningSessionFromAppStart(t *testing.T) {
	g := gomega.NewWithT(t)
	isolateDataDir(t)
	statusCLI(t, statusConnectedParis)

	appStart := time.Now().Add(-2 * time.Hour).UTC()
	mgr := newStartupManager()
	mgr.startedAt = appStart

	// The poll itself completes long after the app started.
	mgr.checkStatusAt(mgr.startedAt)

	g.Expect(mgr.IsConnected()).To(gomega.BeTrue())
	g.Expect(mgr.Location()).To(gomega.Equal("PARIS"))

	history := mgr.ConnectionHistory()
	g.Expect(history).To(gomega.HaveLen(1))
	g.Expect(history[0].City).To(gomega.Equal("PARIS"))
	g.Expect(history[0].Country).To(gomega.Equal("France"))
	g.Expect(history[0].StartedAt.Equal(appStart)).To(gomega.BeTrue())
	g.Expect(history[0].EndedAt).To(gomega.BeNil())
}

func TestStartupSameLocationPollKeepsOriginalStart(t *testing.T) {
	g := gomega.NewWithT(t)
	isolateDataDir(t)
	statusCLI(t, statusConnectedParis)

	appStart := time.Now().Add(-2 * time.Hour).UTC()
	mgr := newStartupManager()
	mgr.startedAt = appStart
	mgr.checkStatusAt(mgr.startedAt)

	// Regular 60s polls: the same location again and again.
	for range 3 {
		mgr.checkStatus()
	}

	history := mgr.ConnectionHistory()
	g.Expect(history).To(gomega.HaveLen(1))
	g.Expect(history[0].StartedAt.Equal(appStart)).To(gomega.BeTrue())
	g.Expect(history[0].EndedAt).To(gomega.BeNil())
}

func TestStartupLocationChangeFinalizesFirstSession(t *testing.T) {
	g := gomega.NewWithT(t)
	isolateDataDir(t)
	statusCLI(t, statusConnectedParis)

	appStart := time.Now().Add(-2 * time.Hour).UTC()
	mgr := newStartupManager()
	mgr.startedAt = appStart
	mgr.checkStatusAt(mgr.startedAt)

	// The session moves to another location while the app keeps running.
	statusCLI(t, statusConnectedRiga)
	before := time.Now()
	mgr.checkStatus()
	after := time.Now()

	g.Expect(mgr.Location()).To(gomega.Equal("RIGA"))

	previous := mgr.PreviousConnectionHistory()
	g.Expect(previous).To(gomega.HaveLen(1))
	g.Expect(previous[0].City).To(gomega.Equal("PARIS"))
	g.Expect(previous[0].StartedAt.Equal(appStart)).To(gomega.BeTrue())
	g.Expect(previous[0].EndedAt).NotTo(gomega.BeNil())
	g.Expect(*previous[0].EndedAt).To(gomega.BeTemporally(">", previous[0].StartedAt))
	g.Expect(*previous[0].EndedAt).To(gomega.BeTemporally(">=", before))
	g.Expect(*previous[0].EndedAt).To(gomega.BeTemporally("<=", after))

	history := mgr.ConnectionHistory()
	g.Expect(history).To(gomega.HaveLen(2))
	g.Expect(history[0].City).To(gomega.Equal("RIGA"))
	g.Expect(history[0].StartedAt).To(gomega.BeTemporally(">=", before))
	g.Expect(history[0].StartedAt).To(gomega.BeTemporally("<=", after))
	g.Expect(history[0].StartedAt.After(appStart)).To(gomega.BeTrue())
	g.Expect(history[0].EndedAt).To(gomega.BeNil())

	// The finished session is already on disk.
	loaded, err := LoadConnectionHistory()
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(loaded).To(gomega.HaveLen(1))
	g.Expect(loaded[0].City).To(gomega.Equal("PARIS"))
}

func TestStartupConnectAfterDisconnectStartsNow(t *testing.T) {
	g := gomega.NewWithT(t)
	isolateDataDir(t)
	statusCLI(t, "VPN is disconnected\n")

	appStart := time.Now().Add(-2 * time.Hour).UTC()
	mgr := newStartupManager()
	mgr.startedAt = appStart
	mgr.checkStatusAt(mgr.startedAt)
	g.Expect(mgr.IsConnected()).To(gomega.BeFalse())
	g.Expect(mgr.ConnectionHistory()).To(gomega.BeEmpty())

	// The app start time is not reused for a connection found by a later
	// poll: that session did not run the whole time.
	statusCLI(t, statusConnectedParis)
	before := time.Now()
	mgr.checkStatus()
	after := time.Now()

	history := mgr.ConnectionHistory()
	g.Expect(history).To(gomega.HaveLen(1))
	g.Expect(history[0].City).To(gomega.Equal("PARIS"))
	g.Expect(history[0].StartedAt).To(gomega.BeTemporally(">=", before))
	g.Expect(history[0].StartedAt).To(gomega.BeTemporally("<=", after))
	g.Expect(history[0].EndedAt).To(gomega.BeNil())
}

func TestStartupExplicitConnectStartsNow(t *testing.T) {
	g := gomega.NewWithT(t)
	isolateDataDir(t)

	appStart := time.Now().Add(-2 * time.Hour).UTC()
	mgr := newStartupManager()
	mgr.startedAt = appStart

	// The user connects explicitly. The entry is opened for "now" even
	// though the app has been running for two hours.
	before := time.Now()
	mgr.applyConnected(startupParis)
	after := time.Now()

	history := mgr.ConnectionHistory()
	g.Expect(history).To(gomega.HaveLen(1))
	g.Expect(history[0].City).To(gomega.Equal("PARIS"))
	g.Expect(history[0].StartedAt).To(gomega.BeTemporally(">=", before))
	g.Expect(history[0].StartedAt).To(gomega.BeTemporally("<=", after))
	g.Expect(history[0].EndedAt).To(gomega.BeNil())
}

func TestStartupCloseSavesSessionWithOriginalStart(t *testing.T) {
	g := gomega.NewWithT(t)
	isolateDataDir(t)
	statusCLI(t, statusConnectedParis)

	appStart := time.Now().Add(-2 * time.Hour).UTC()
	mgr := newStartupManager()
	mgr.startedAt = appStart
	mgr.checkStatusAt(mgr.startedAt)

	before := time.Now()
	g.Expect(mgr.Close()).To(gomega.Succeed())
	after := time.Now()

	previous := mgr.PreviousConnectionHistory()
	g.Expect(previous).To(gomega.HaveLen(1))
	g.Expect(previous[0].City).To(gomega.Equal("PARIS"))
	g.Expect(previous[0].StartedAt.Equal(appStart)).To(gomega.BeTrue())
	g.Expect(previous[0].EndedAt).NotTo(gomega.BeNil())
	g.Expect(*previous[0].EndedAt).To(gomega.BeTemporally(">=", before))
	g.Expect(*previous[0].EndedAt).To(gomega.BeTemporally("<=", after))

	// Close() is safe to repeat and adds no duplicate.
	g.Expect(mgr.Close()).To(gomega.Succeed())

	loaded, err := LoadConnectionHistory()
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(loaded).To(gomega.HaveLen(1))
	g.Expect(loaded[0].StartedAt.Equal(appStart)).To(gomega.BeTrue())
	g.Expect(loaded[0].EndedAt).NotTo(gomega.BeNil())
}
