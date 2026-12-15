package vm

// ProcessStatus reports whether a VM is currently running or exited.
type ProcessStatus struct {
	helperPID    int // machined helper, for diagnostics after a stop timeout
	Loaded       bool
	Running      bool
	Deactivating bool
	Exited       bool
	ExitCode     int
	Signal       int
	Result       string
	OOMKilled    bool
	// Detail is how an exited VM ended, when its VMM says so in words
	// (machined's); else its ExitCode is Firecracker's.
	Detail string
	// CPUFingerprint is the live VM's machined CPU compatibility fingerprint
	// (e.g. "linux-x86_64:vendor_id=AuthenticAMD:cpu_family=25:model=117:stepping=2").
	CPUFingerprint string
}

// Why is how an exited VM ended, for people.
func (s ProcessStatus) Why() string {
	if s.Detail != "" {
		return s.Detail
	}
	return ExitReason(s.ExitCode)
}

// Alive reports whether the VM may still be executing (active, starting,
// suspended, or stopping).
func (s ProcessStatus) Alive() bool {
	return s.Running || s.Deactivating
}

// DiedAbnormally reports whether the VM exited due to a signal, OOM kill,
// core dump, or non-zero exit code.
func (s ProcessStatus) DiedAbnormally() bool {
	if !s.Exited {
		return false
	}
	return s.Signal != 0 || s.OOMKilled || s.ExitCode != 0 ||
		s.Result == "signal" || s.Result == "core-dump" || s.Result == "oom-kill" || s.Result == "exit-code"
}
