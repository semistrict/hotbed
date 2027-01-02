package setup

import (
	"fmt"
	"strings"

	"github.com/semistrict/hotbed/internal/hostunit"
)

// SystemdWorkerSlice renders hotbedworker.slice for hotbed-worker.service.
func SystemdWorkerSlice() string {
	return hostunit.SystemdWorkerSlice()
}

// SystemdWorkerUnit renders the systemd unit file for hotbed-worker.service.
func SystemdWorkerUnit(binaryPath, stateDir string) string {
	return hostunit.SystemdWorkerUnit(binaryPath, stateDir)
}

// SystemdCladefsSlice renders cladefs.slice protecting machined (and its
// embedded cladefs daemon) from memory pressure without setting MemoryMax
// (cladefsd's memory governor manages its own page cache and zram reclaim).
func SystemdCladefsSlice() string {
	return hostunit.SystemdCladefsSlice()
}

// SetupHostScript returns the idempotent root pre-start script that enables
// MGLRU and ensures at least MemTotal/2 of zram swap is active for machined's
// embedded cladefsd memory governor.
func SetupHostScript() string {
	return hostunit.SetupHostScript()
}

// MachinedUnitOptions configures the Linux machined.service systemd unit.
// Zero fields use standard Linux host defaults.
type MachinedUnitOptions = hostunit.MachinedUnitOptions

// SystemdMachinedUnit renders machined.service for a Linux worker host.
// machined embeds cladefsd and spawns Firecracker VMs directly with TAP +
// AF_PACKET userspace networking (machine_net) and per-VM cgroup v2 leaves.
func SystemdMachinedUnit(opts MachinedUnitOptions) string {
	return hostunit.SystemdMachinedUnit(opts)
}

// launchAgentExitTimeout is how many seconds launchd gives hotbed's daemon
// to exit before it kills it: more than it takes to stop the Mac's worker
// and machined (macworker.Supervisor: 30 s, then 90 s).
const launchAgentExitTimeout = 150

// LaunchAgentPlist renders the macOS LaunchAgent plist that runs program
// with args from login on, and again whenever it exits: hotbed's daemon.
func LaunchAgentPlist(label, program string, args []string, logPath string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n<dict>\n")
	fmt.Fprintf(&b, "  <key>Label</key>\n  <string>%s</string>\n", xmlEscape(label))
	b.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	fmt.Fprintf(&b, "    <string>%s</string>\n", xmlEscape(program))
	for _, a := range args {
		fmt.Fprintf(&b, "    <string>%s</string>\n", xmlEscape(a))
	}
	b.WriteString("  </array>\n")
	b.WriteString("  <key>RunAtLoad</key>\n  <true/>\n")
	b.WriteString("  <key>KeepAlive</key>\n  <true/>\n")
	// What it runs is in process groups of its own, which it stops itself
	// as it exits; launchd leaves them to it.
	b.WriteString("  <key>AbandonProcessGroup</key>\n  <true/>\n")
	// Told to exit while it stops the worker and machined, it finishes first.
	fmt.Fprintf(&b, "  <key>ExitTimeOut</key>\n  <integer>%d</integer>\n", launchAgentExitTimeout)
	fmt.Fprintf(&b, "  <key>StandardOutPath</key>\n  <string>%s</string>\n", xmlEscape(logPath))
	fmt.Fprintf(&b, "  <key>StandardErrorPath</key>\n  <string>%s</string>\n", xmlEscape(logPath))
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(s)
}

// LinuxSetupMeta is persisted in root-owned /etc/hotbed/worker-*.json on Linux
// so status, start, stop, and destroy know how the worker was configured.
type LinuxSetupMeta struct {
	StateDir    string   `json:"stateDir"`
	User        string   `json:"user"`
	Controller  string   `json:"controller"`
	StorageMode string   `json:"storageMode,omitempty"` // "cladefs"
	ServiceName string   `json:"serviceName"`
	DataRoots   []string `json:"dataRoots,omitempty"`
	Managed     bool     `json:"managed,omitempty"`
}
