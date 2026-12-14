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
	"path/filepath"
	"testing"
	"time"

	"github.com/onsi/gomega"

	"adgui/commands/resolvconf"
	"adgui/commands/sudowrap"
	"adgui/locations"
)

var closeTestLocation = locations.Location{ISO: "FR", Country: "France", City: "PARIS", Ping: 42}

// isolateDataDir sends the connections history file to a throwaway HOME.
// XDG_DATA_HOME is cleared so it cannot redirect the file elsewhere.
func isolateDataDir(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", "")
}

// newActiveSessionManager builds a manager that mirrors a live VPN session:
// the connected state plus an open connection history entry started now. It is
// created by hand rather than through New so no status loop runs and no CLI
// command is issued behind the test's back.
func newActiveSessionManager(loc locations.Location) *VPNManager {
	return newActiveSessionManagerAt(loc, time.Now())
}

// newActiveSessionManagerAt is newActiveSessionManager with an explicit start
// time of the open history entry.
func newActiveSessionManagerAt(loc locations.Location, startedAt time.Time) *VPNManager {
	mgr := &VPNManager{}

	mgr.historyMx.Lock()
	mgr.startActiveConnectionLocked(loc, startedAt)
	mgr.historyMx.Unlock()

	mgr.statemx.Lock()
	mgr.isConnected = true
	mgr.location = loc.City
	mgr.connectedLocation = loc
	mgr.status = "Connected to " + loc.City + " in TUN mode, running on tun0"
	mgr.statemx.Unlock()
	return mgr
}

func TestCloseFinalizesActiveConnection(t *testing.T) {
	g := gomega.NewWithT(t)
	isolateDataDir(t)

	mgr := newActiveSessionManager(closeTestLocation)
	g.Expect(mgr.ConnectionHistory()).To(gomega.HaveLen(1))
	g.Expect(mgr.PreviousConnectionHistory()).To(gomega.BeEmpty())

	before := time.Now()
	g.Expect(mgr.Close()).To(gomega.Succeed())
	after := time.Now()

	// The session is closed out in memory: the open entry became a
	// completed one and is no longer reported as active.
	g.Expect(mgr.PreviousConnectionHistory()).To(gomega.HaveLen(1))
	g.Expect(mgr.ConnectionHistory()).To(gomega.HaveLen(1))
	entry := mgr.PreviousConnectionHistory()[0]
	g.Expect(entry.City).To(gomega.Equal("PARIS"))
	g.Expect(entry.Country).To(gomega.Equal("France"))
	g.Expect(entry.Ping).To(gomega.Equal(42))
	g.Expect(entry.EndedAt).NotTo(gomega.BeNil())
	g.Expect(*entry.EndedAt).To(gomega.BeTemporally(">=", before))
	g.Expect(*entry.EndedAt).To(gomega.BeTemporally("<=", after))

	// ...and it is in the saved history file.
	loaded, err := LoadConnectionHistory()
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(loaded).To(gomega.HaveLen(1))
	g.Expect(loaded[0].City).To(gomega.Equal("PARIS"))
	g.Expect(loaded[0].Country).To(gomega.Equal("France"))
	g.Expect(loaded[0].EndedAt).NotTo(gomega.BeNil())
	g.Expect(loaded[0].StartedAt.Equal(entry.StartedAt)).To(gomega.BeTrue())
	g.Expect(loaded[0].EndedAt.Equal(*entry.EndedAt)).To(gomega.BeTrue())
}

func TestCloseTwiceDoesNotDuplicateEntry(t *testing.T) {
	g := gomega.NewWithT(t)
	isolateDataDir(t)

	mgr := newActiveSessionManager(closeTestLocation)
	g.Expect(mgr.Close()).To(gomega.Succeed())
	g.Expect(mgr.Close()).To(gomega.Succeed())

	g.Expect(mgr.PreviousConnectionHistory()).To(gomega.HaveLen(1))
	g.Expect(mgr.ConnectionHistory()).To(gomega.HaveLen(1))
	loaded, err := LoadConnectionHistory()
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(loaded).To(gomega.HaveLen(1))
}

func TestCloseWithoutActiveConnectionAddsNothing(t *testing.T) {
	isolateDataDir(t)

	t.Run("no session at all", func(t *testing.T) {
		g := gomega.NewWithT(t)
		mgr := &VPNManager{}

		g.Expect(mgr.Close()).To(gomega.Succeed())
		g.Expect(mgr.PreviousConnectionHistory()).To(gomega.BeEmpty())
		g.Expect(mgr.ConnectionHistory()).To(gomega.BeEmpty())
		loaded, err := LoadConnectionHistory()
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(loaded).To(gomega.BeEmpty())
	})

	t.Run("finished sessions only", func(t *testing.T) {
		g := gomega.NewWithT(t)
		ended := time.Now().Add(-time.Hour).UTC()
		mgr := &VPNManager{history: []ConnectionHistoryEntry{{
			City:      "RIGA",
			Country:   "Latvia",
			Ping:      7,
			StartedAt: ended.Add(-time.Hour),
			EndedAt:   &ended,
		}}}

		g.Expect(mgr.Close()).To(gomega.Succeed())
		g.Expect(mgr.ConnectionHistory()).To(gomega.HaveLen(1))
		g.Expect(mgr.ConnectionHistory()[0].City).To(gomega.Equal("RIGA"))
	})
}

func TestCloseFinalizesHistoryWithoutSudoEnv(t *testing.T) {
	g := gomega.NewWithT(t)
	isolateDataDir(t)

	// New() leaves sudoEnv nil when the wrapper setup fails. Close() used
	// to return right there, before the history was written.
	mgr := newActiveSessionManager(closeTestLocation)
	g.Expect(mgr.SudoEnvForTest()).To(gomega.BeNil())

	g.Expect(mgr.Close()).To(gomega.Succeed())
	g.Expect(mgr.PreviousConnectionHistory()).To(gomega.HaveLen(1))
	loaded, err := LoadConnectionHistory()
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(loaded).To(gomega.HaveLen(1))
	g.Expect(loaded[0].EndedAt).NotTo(gomega.BeNil())
}

func TestCloseFinalizesHistoryThenClosesSudoEnv(t *testing.T) {
	g := gomega.NewWithT(t)
	isolateDataDir(t)
	// A private temp wrapper directory instead of the user's runtime dir.
	t.Setenv("XDG_RUNTIME_DIR", "")

	env, err := sudowrap.Setup(true, false)
	if err != nil {
		t.Skipf("sudo wrapper is unavailable: %v", err)
	}

	mgr := newActiveSessionManager(closeTestLocation)
	mgr.sudoEnv = env
	wrapperDir := env.Dir()
	g.Expect(wrapperDir).NotTo(gomega.BeEmpty())

	g.Expect(mgr.Close()).To(gomega.Succeed())

	// The history is saved first, then the wrapper directory is removed
	// as before.
	g.Expect(mgr.PreviousConnectionHistory()).To(gomega.HaveLen(1))
	loaded, err := LoadConnectionHistory()
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(loaded).To(gomega.HaveLen(1))
	g.Expect(env.Dir()).To(gomega.BeEmpty())
	g.Expect(wrapperDir).NotTo(gomega.BeADirectory())
}

func TestCloseKeepsVPNAndDNSUntouched(t *testing.T) {
	g := gomega.NewWithT(t)
	isolateDataDir(t)
	t.Setenv("ADGUARD_MANAGE_DNS", "1")

	// Any CLI invocation (disconnect in particular) is recorded here.
	marker := filepath.Join(t.TempDir(), "cli-calls")
	script := filepath.Join(t.TempDir(), "adguardvpn-cli")
	g.Expect(os.WriteFile(script, []byte("#!/bin/sh\necho \"$*\" >> '"+marker+"'\n"), 0o755)).To(gomega.Succeed())
	t.Setenv("ADGUARD_CMD", script)

	// A pending resolv.conf backup is what Disconnect would restore. The
	// runner records every privileged helper call.
	var privileged []string
	dnsDir := t.TempDir()
	mgr := newActiveSessionManager(closeTestLocation)
	mgr.dns = &resolvconf.Manager{
		Target:   filepath.Join(t.TempDir(), "resolv.conf"),
		StateDir: dnsDir,
		Run: func(name string, args ...string) error {
			privileged = append(privileged, name)
			return nil
		},
	}
	g.Expect(os.WriteFile(filepath.Join(dnsDir, "resolv.conf.original"), []byte("nameserver 1.1.1.1\n"), 0o600)).To(gomega.Succeed())
	g.Expect(mgr.DNSSubstituted()).To(gomega.BeTrue())

	seq := mgr.connectionSeq()
	g.Expect(mgr.Close()).To(gomega.Succeed())

	// Connection state is exactly as it was: quitting keeps the tunnel up.
	g.Expect(mgr.IsConnected()).To(gomega.BeTrue())
	g.Expect(mgr.Location()).To(gomega.Equal("PARIS"))
	gotLoc, ok := mgr.ConnectedLocation()
	g.Expect(ok).To(gomega.BeTrue())
	g.Expect(gotLoc).To(gomega.Equal(closeTestLocation))
	g.Expect(mgr.Status()).To(gomega.Equal("Connected to PARIS in TUN mode, running on tun0"))
	g.Expect(mgr.connectionSeq()).To(gomega.Equal(seq))

	// DNS is left alone: the backup stays pending, no helper and no CLI
	// command ran.
	g.Expect(mgr.DNSSubstituted()).To(gomega.BeTrue())
	g.Expect(mgr.dns.Pending()).To(gomega.BeTrue())
	g.Expect(privileged).To(gomega.BeEmpty())
	g.Expect(marker).NotTo(gomega.BeAnExistingFile())

	// The session itself is still recorded as closed.
	g.Expect(mgr.PreviousConnectionHistory()).To(gomega.HaveLen(1))
}
