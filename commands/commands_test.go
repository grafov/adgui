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

package commands_test

import (
	"adgui/commands"
	"adgui/commands/sudowrap"
	"errors"
	"os"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Location Parsing from Status", func() {
	Context("when parsing location with ANSI codes", func() {
		It("should correctly extract location FRANKFURT from status output", func() {
			testOutput := "Connected to \x1b[1mFRANKFURT\x1b[0m in \x1b[1mTUN\x1b[0m mode, running on \x1b[1mtun0\x1b[0m\n" +
				"Warning: System DNS could not be configured. DNS queries may bypass the VPN tunnel\n" +
				"You can disconnect by running `/opt/adguardvpn_cli/adguardvpn-cli disconnect`\n"

			Expect(commands.ParseLocationFromStatus(testOutput)).To(Equal("FRANKFURT"))
		})

		It("should correctly extract location NEW YORK from status output", func() {
			testOutput := "Connected to \x1b[1mNEW YORK\x1b[0m in \x1b[1mTUN\x1b[0m mode, running on \x1b[1mtun0\x1b[0m\n" +
				"Warning: System DNS could not be configured. DNS queries may bypass the VPN tunnel\n"

			Expect(commands.ParseLocationFromStatus(testOutput)).To(Equal("NEW YORK"))
		})
	})
})

var _ = Describe("Command Queue Tracking and Killing", func() {
	var (
		tempScriptPath string
		oldAdguardCmd  string
	)

	// newSettledManager creates a manager and waits until its initial status
	// poll is over. New() runs that poll at once in the background, and the
	// tests below count the queue, so they must start from a manager that is
	// past its first poll. The recorded status line is the completion sign:
	// checkStatus stores it after the CLI call returned, so by then the poll
	// has left the queue.
	newSettledManager := func() *commands.VPNManager {
		mgr := commands.New()
		DeferCleanup(func() { _ = mgr.Close() })

		Eventually(mgr.Status, 5*time.Second, 10*time.Millisecond).Should(ContainSubstring("disconnected"))
		Expect(mgr.RunningCommands()).To(BeEmpty())
		return mgr
	}

	BeforeEach(func() {
		// Create a temporary executable shell script: status answers at
		// once, because New() polls it in the background right away and
		// that poll must not sit in the queue; other commands sleep.
		f, err := os.CreateTemp("", "fake-adguard-*.sh")
		Expect(err).NotTo(HaveOccurred())
		_, err = f.WriteString("#!/bin/sh\n" +
			"case \"$1\" in status) echo 'VPN is disconnected'; exit 0 ;; esac\n" +
			"exec sleep 10\n")
		Expect(err).NotTo(HaveOccurred())
		err = f.Close()
		Expect(err).NotTo(HaveOccurred())

		err = os.Chmod(f.Name(), 0755)
		Expect(err).NotTo(HaveOccurred())

		tempScriptPath = f.Name()

		// Save old ADGUARD_CMD env and set to our temp script
		oldAdguardCmd = os.Getenv("ADGUARD_CMD")
		err = os.Setenv("ADGUARD_CMD", tempScriptPath)
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		// Clean up env and temporary script
		if oldAdguardCmd != "" {
			_ = os.Setenv("ADGUARD_CMD", oldAdguardCmd)
		} else {
			_ = os.Unsetenv("ADGUARD_CMD")
		}
		_ = os.Remove(tempScriptPath)
	})

	Context("when executing long-running CLI command", func() {
		It("should register command in queue, notify callbacks, and remove on completion after kill", func() {
			mgr := newSettledManager()

			var callbackCount int32
			mgr.SetCommandQueueChangeCallback(func() {
				atomic.AddInt32(&callbackCount, 1)
			})

			// Initially queue should be empty
			Expect(mgr.RunningCommands()).To(BeEmpty())

			// Run License() in a goroutine because our fake script sleeps
			errChan := make(chan error, 1)
			go func() {
				_ = mgr.License()
				errChan <- nil
			}()

			// Give process a small amount of time to start and register
			Eventually(func() []commands.RunningCommand {
				return mgr.RunningCommands()
			}, 2*time.Second, 10*time.Millisecond).Should(HaveLen(1))

			running := mgr.RunningCommands()
			Expect(running).To(HaveLen(1))
			cmd := running[0]
			Expect(cmd.Path).To(Equal(tempScriptPath))
			Expect(cmd.Args).To(ConsistOf("license"))
			Expect(cmd.PID).To(BeNumerically(">", 0))

			// Verify callback was triggered at least once
			Expect(atomic.LoadInt32(&callbackCount)).To(BeNumerically(">", 0))

			// Kill the command
			err := mgr.KillCommand(cmd.ID)
			Expect(err).NotTo(HaveOccurred())

			// Wait for process to terminate and clean up from registry
			Eventually(func() []commands.RunningCommand {
				return mgr.RunningCommands()
			}, 2*time.Second, 10*time.Millisecond).Should(BeEmpty())

			// Make sure License goroutine has exited
			Eventually(errChan, 2*time.Second).Should(Receive())
		})

		It("should terminate all commands when KillAllCommands is called", func() {
			mgr := newSettledManager()

			// Run License() in a goroutine
			go func() { _ = mgr.License() }()

			Eventually(func() []commands.RunningCommand {
				return mgr.RunningCommands()
			}, 2*time.Second, 10*time.Millisecond).Should(HaveLen(1))

			mgr.KillAllCommands()

			Eventually(func() []commands.RunningCommand {
				return mgr.RunningCommands()
			}, 2*time.Second, 10*time.Millisecond).Should(BeEmpty())
		})
	})

	Context("when sudo wrapper is enabled", func() {
		var (
			tempScriptPath string
			tempHome       string
			oldAdguardCmd  string
			oldSudoWrap    string
			oldSudoAskpass string
			oldHome        string
		)

		BeforeEach(func() {
			var err error
			tempHome, err = os.MkdirTemp("", "adgui-sudo-wrap-home-*")
			Expect(err).NotTo(HaveOccurred())
			oldHome = os.Getenv("HOME")
			Expect(os.Setenv("HOME", tempHome)).To(Succeed())

			f, err := os.CreateTemp("", "fake-adguard-wrap-*.sh")
			Expect(err).NotTo(HaveOccurred())
			script := "#!/bin/sh\n" +
				"printf 'PATH:%s\\n' \"$PATH\"\n" +
				"printf 'ASKPASS:%s\\n' \"$SUDO_ASKPASS\"\n" +
				"printf 'TERM:%s\\n' \"$TERM\"\n" +
				"command -v sudo\n"
			_, err = f.WriteString(script)
			Expect(err).NotTo(HaveOccurred())
			err = f.Close()
			Expect(err).NotTo(HaveOccurred())
			err = os.Chmod(f.Name(), 0o755)
			Expect(err).NotTo(HaveOccurred())
			tempScriptPath = f.Name()

			oldAdguardCmd = os.Getenv("ADGUARD_CMD")
			oldSudoWrap = os.Getenv("ADGUARD_SUDO_WRAP")
			oldSudoAskpass = os.Getenv("ADGUARD_SUDO_ASKPASS")
			Expect(os.Setenv("ADGUARD_CMD", tempScriptPath)).To(Succeed())
			Expect(os.Setenv("ADGUARD_SUDO_WRAP", "1")).To(Succeed())
			Expect(os.Setenv("ADGUARD_SUDO_ASKPASS", "1")).To(Succeed())
		})

		AfterEach(func() {
			if oldAdguardCmd != "" {
				_ = os.Setenv("ADGUARD_CMD", oldAdguardCmd)
			} else {
				_ = os.Unsetenv("ADGUARD_CMD")
			}
			if oldSudoWrap != "" {
				_ = os.Setenv("ADGUARD_SUDO_WRAP", oldSudoWrap)
			} else {
				_ = os.Unsetenv("ADGUARD_SUDO_WRAP")
			}
			if oldSudoAskpass != "" {
				_ = os.Setenv("ADGUARD_SUDO_ASKPASS", oldSudoAskpass)
			} else {
				_ = os.Unsetenv("ADGUARD_SUDO_ASKPASS")
			}
			if oldHome != "" {
				_ = os.Setenv("HOME", oldHome)
			} else {
				_ = os.Unsetenv("HOME")
			}
			_ = os.Remove(tempScriptPath)
			_ = os.RemoveAll(tempHome)
		})

		It("should inject private sudo wrapper only into child CLI environment", func() {
			originalPath := os.Getenv("PATH")
			_ = os.Setenv("TERM", "xterm-test")
			mgr := commands.New()
			defer func() { _ = mgr.Close() }()

			output := mgr.License()
			Expect(os.Getenv("PATH")).To(Equal(originalPath))
			Expect(output).To(ContainSubstring("ASKPASS:"))
			Expect(output).To(Or(
				ContainSubstring("/adgui/"),
				ContainSubstring("adgui-sudo"),
			))
			Expect(output).To(ContainSubstring("sudo"))
			Expect(output).To(ContainSubstring("TERM:\n"))
		})
	})
})

var _ = Describe("ParseDNSWarning", func() {
	It("reads the saved path from the CLI message", func() {
		output := "Connected to RIGA in TUN mode, running on tun0\n" +
			"Warning: System DNS could not be configured. DNS queries may bypass the VPN tunnel\n" +
			"DNS configuration is saved to /home/a/.local/share/adguardvpn-cli/resolv.conf. " +
			"You can apply it manually by specifying this file as a source for your resolv.conf management software\n"

		needed, path := commands.ParseDNSWarning(output)
		Expect(needed).To(BeTrue())
		Expect(path).To(Equal("/home/a/.local/share/adguardvpn-cli/resolv.conf"))
	})

	It("accepts a path that ends the line", func() {
		output := "Warning: System DNS could not be configured. DNS queries may bypass the VPN tunnel\n" +
			"DNS configuration is saved to /tmp/resolv.conf.\n"

		needed, path := commands.ParseDNSWarning(output)
		Expect(needed).To(BeTrue())
		Expect(path).To(Equal("/tmp/resolv.conf"))
	})

	It("reports the warning without a path in the reference status", func() {
		data, err := os.ReadFile("../cli-reference-output/status")
		Expect(err).NotTo(HaveOccurred())

		needed, path := commands.ParseDNSWarning(string(data))
		Expect(needed).To(BeTrue())
		Expect(path).To(BeEmpty())
	})

	It("ignores output that does not mention DNS", func() {
		needed, path := commands.ParseDNSWarning("VPN is disconnected\n")
		Expect(needed).To(BeFalse())
		Expect(path).To(BeEmpty())
	})
})

var _ = Describe("EnsureSudoPassword", func() {
	var (
		oldHome        string
		oldSudoWrap    string
		oldSudoAskpass string
	)

	BeforeEach(func() {
		var err error
		tempHome, err := os.MkdirTemp("", "adgui-ensure-home-*")
		Expect(err).NotTo(HaveOccurred())
		oldHome = os.Getenv("HOME")
		Expect(os.Setenv("HOME", tempHome)).To(Succeed())

		oldSudoWrap = os.Getenv("ADGUARD_SUDO_WRAP")
		oldSudoAskpass = os.Getenv("ADGUARD_SUDO_ASKPASS")
		Expect(os.Setenv("ADGUARD_SUDO_WRAP", "1")).To(Succeed())
		Expect(os.Setenv("ADGUARD_SUDO_ASKPASS", "1")).To(Succeed())

		DeferCleanup(func() {
			if oldHome != "" {
				_ = os.Setenv("HOME", oldHome)
			} else {
				_ = os.Unsetenv("HOME")
			}
			if oldSudoWrap != "" {
				_ = os.Setenv("ADGUARD_SUDO_WRAP", oldSudoWrap)
			} else {
				_ = os.Unsetenv("ADGUARD_SUDO_WRAP")
			}
			if oldSudoAskpass != "" {
				_ = os.Setenv("ADGUARD_SUDO_ASKPASS", oldSudoAskpass)
			} else {
				_ = os.Unsetenv("ADGUARD_SUDO_ASKPASS")
			}
		})
	})

	newManager := func(ticketValid func() bool, accept func(password []byte) bool) *commands.VPNManager {
		mgr := commands.New()
		DeferCleanup(func() { _ = mgr.Close() })
		mgr.SudoEnvForTest().SetAuthSeamForTest(ticketValid, func(password []byte) error {
			if accept(password) {
				return nil
			}
			return sudowrap.ErrInvalidPassword
		})
		return mgr
	}

	It("prompts for the password once and caches it for the rest of the session", func() {
		mgr := newManager(func() bool { return false }, func(password []byte) bool { return true })

		promptCalls := 0
		mgr.SetPasswordPrompt(func(retry bool) ([]byte, error) {
			promptCalls++
			Expect(retry).To(BeFalse())
			return []byte("secret"), nil
		})

		Expect(mgr.EnsureSudoPassword()).To(Succeed())
		Expect(promptCalls).To(Equal(1))

		// The second privileged action in the same session must not prompt again.
		Expect(mgr.EnsureSudoPassword()).To(Succeed())
		Expect(promptCalls).To(Equal(1))
	})

	It("asks again with a retry hint after a rejected password", func() {
		var retryFlags []bool
		mgr := newManager(func() bool { return false }, func(password []byte) bool {
			return string(password) == "correct"
		})

		mgr.SetPasswordPrompt(func(retry bool) ([]byte, error) {
			retryFlags = append(retryFlags, retry)
			if len(retryFlags) == 1 {
				return []byte("wrong"), nil
			}
			return []byte("correct"), nil
		})

		Expect(mgr.EnsureSudoPassword()).To(Succeed())
		Expect(retryFlags).To(Equal([]bool{false, true}))
	})

	It("stops asking after repeated rejections", func() {
		mgr := newManager(func() bool { return false }, func(password []byte) bool { return false })

		promptCalls := 0
		mgr.SetPasswordPrompt(func(retry bool) ([]byte, error) {
			promptCalls++
			return []byte("wrong"), nil
		})

		err := mgr.EnsureSudoPassword()
		Expect(err).To(MatchError(sudowrap.ErrInvalidPassword))
		Expect(promptCalls).To(Equal(3))
	})

	It("returns the prompt error when the user cancels the dialog", func() {
		mgr := newManager(func() bool { return false }, func(password []byte) bool { return true })

		mgr.SetPasswordPrompt(func(retry bool) ([]byte, error) {
			return nil, errors.New("cancelled")
		})

		err := mgr.EnsureSudoPassword()
		Expect(err).To(MatchError("cancelled"))
	})

	It("does not prompt when the sudo ticket is already valid", func() {
		mgr := newManager(func() bool { return true }, func(password []byte) bool { return true })

		mgr.SetPasswordPrompt(func(retry bool) ([]byte, error) {
			Fail("prompt must not be called with a valid sudo ticket")
			return nil, nil
		})

		Expect(mgr.EnsureSudoPassword()).To(Succeed())
	})

	It("does not prompt when askpass is disabled", func() {
		Expect(os.Setenv("ADGUARD_SUDO_ASKPASS", "0")).To(Succeed())
		mgr := commands.New()
		DeferCleanup(func() { _ = mgr.Close() })

		mgr.SetPasswordPrompt(func(retry bool) ([]byte, error) {
			Fail("prompt must not be called when askpass is disabled")
			return nil, nil
		})

		Expect(mgr.EnsureSudoPassword()).To(Succeed())
	})
})

var _ = Describe("RequestStatusCheck", func() {
	BeforeEach(func() {
		Expect(os.Setenv("ADGUARD_MANAGE_DNS", "0")).To(Succeed())
	})

	AfterEach(func() {
		Expect(os.Unsetenv("ADGUARD_MANAGE_DNS")).To(Succeed())
	})

	It("does not block when a check is already queued", func() {
		mgr := commands.New()
		defer func() { _ = mgr.Close() }()

		done := make(chan struct{})
		go func() {
			for i := 0; i < 64; i++ {
				mgr.RequestStatusCheck()
			}
			close(done)
		}()
		Eventually(done, "1s").Should(BeClosed())
	})
})
