package vm

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseHungTasksAsyncPFAndGeneral(t *testing.T) {
	t.Parallel()
	sample := "" +
		"[ 2401.123456] INFO: task cladefsd:37653 blocked for more than 120 seconds.\r\n" +
		"[ 2401.123890]       Tainted: G            E       6.18.62+ #2\r\n" +
		"[ 2401.124100] \"echo 0 > /proc/sys/kernel/hung_task_timeout_secs\" disables this message.\r\n" +
		"[ 2401.124300] task:cladefsd        state:D stack:0     pid:37653 tgid:36722 ppid:1234\r\n" +
		"[ 2401.124500] Call Trace:\r\n" +
		"[ 2401.124600]  <TASK>\r\n" +
		"[ 2401.124700]  __schedule+0x3e4/0x11a0\r\n" +
		"[ 2401.124800]  schedule+0x27/0xf0\r\n" +
		"[ 2401.124900]  kvm_async_pf_task_wait_schedule+0x172/0x1e0\r\n" +
		"[ 2401.125000]  __kvm_handle_async_pf+0x4f/0x90\r\n" +
		"[ 2401.125100]  exc_page_fault+0x74/0x180\r\n" +
		"[ 2401.125200]  </TASK>\r\n" +
		"[ 2522.000100] INFO: task kworker/37:14+events:201429 blocked for more than 241 seconds.\n" +
		"[ 2522.000200] Call Trace:\n" +
		"[ 2522.000300]  <TASK>\n" +
		"[ 2522.000400]  __schedule+0x10/0x20\n" +
		"[ 2522.000500]  schedule_timeout+0x30/0x40\n" +
		"[ 2522.000600]  ? xfs_ilock+0x55/0x110 [xfs]\n" +
		"[ 2522.000700]  </TASK>\n"

	got := ParseHungTasks(sample)
	if len(got) != 2 {
		t.Fatalf("ParseHungTasks returned %d reports, want 2: %+v", len(got), got)
	}
	if got[0].Task != "cladefsd" || got[0].PID != 37653 || got[0].BlockedSeconds != 120 || !got[0].AsyncPF || got[0].Frame != "kvm_async_pf_task_wait_schedule" {
		t.Fatalf("got[0] = %+v, want cladefsd:37653 120s AsyncPF=true kvm_async_pf_task_wait_schedule", got[0])
	}
	if got[1].Task != "kworker/37:14+events" || got[1].PID != 201429 || got[1].BlockedSeconds != 241 || got[1].AsyncPF || got[1].Frame != "xfs_ilock" {
		t.Fatalf("got[1] = %+v, want kworker/37:14+events:201429 241s AsyncPF=false xfs_ilock", got[1])
	}
}

func TestHungTaskScannerSkipsBootAndHandlesSplitFlushes(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "console.log")
	bootLog := "" +
		"[    1.100000] XFS (vext0): Starting recovery\n" +
		"[   61.200000] INFO: task mount:91 blocked for more than 60 seconds.\n" +
		"[   61.200100] Call Trace:\n" +
		"[   61.200200]  <TASK>\n" +
		"[   61.200300]  xlog_recover_inode_ra_pass2+0x42/0x90 [xfs]\n" +
		"[   61.200400]  </TASK>\n" +
		"[   65.000000] XFS (vext0): Ending recovery\n" +
		"{\"level\":\"INFO\",\"msg\":\"hotbed-guestd ready\"}\n"
	if err := os.WriteFile(path, []byte(bootLog), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Unix(1_700_000_000, 0)
	var s hungTaskScanner
	s.init(path, false)
	if got := s.scan(path, now); len(got) != 0 {
		t.Fatalf("fresh post-boot scan reported boot hung task: %+v", got)
	}

	// Write header first without </TASK> (simulating serial buffer split).
	appendText := func(txt string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(txt); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_ = f.Close()
	}

	appendText("[ 2401.100000] INFO: task cladefsd:37653 blocked for more than 120 seconds.\n")
	if got := s.scan(path, now); len(got) != 0 {
		t.Fatalf("incomplete split write emitted prematurely: %+v", got)
	}

	// Finish flushing the Call Trace 1s later.
	appendText("" +
		"[ 2401.200000] Call Trace:\n" +
		"[ 2401.200100]  <TASK>\n" +
		"[ 2401.200200]  kvm_async_pf_task_wait_schedule+0x172/0x1e0\n" +
		"[ 2401.200300]  </TASK>\n")
	got := s.scan(path, now.Add(time.Second))
	if len(got) != 1 || !got[0].AsyncPF || got[0].PID != 37653 {
		t.Fatalf("after trace flush = %+v, want 1 AsyncPF report for pid 37653", got)
	}
	// Re-scanning with no new bytes must return nothing.
	if again := s.scan(path, now.Add(2*time.Second)); len(again) != 0 {
		t.Fatalf("second scan with no new bytes = %+v, want none", again)
	}

	// A reconnected scanner starts after "hotbed-guestd ready", skipping the
	// boot XFS trace while still catching the post-boot async_pf hang.
	var reconnected hungTaskScanner
	reconnected.init(path, true)
	rgot := reconnected.scan(path, now.Add(3*time.Second))
	if len(rgot) != 1 || rgot[0].Task != "cladefsd" || !rgot[0].AsyncPF {
		t.Fatalf("reconnected scan = %+v, want only post-boot cladefsd AsyncPF", rgot)
	}

	// If a trailing report never gets </TASK>, it still emits once flush grace elapses.
	appendText("[ 2600.000000] INFO: task stray:999 blocked for more than 120 seconds.\n[ 2600.000100]  handle_userfault+0x10/0x50\n")
	if got := s.scan(path, now.Add(4*time.Second)); len(got) != 0 {
		t.Fatalf("trailing report without </TASK> emitted before grace: %+v", got)
	}
	got = s.scan(path, now.Add(4*time.Second+hungTaskFlushGrace))
	if len(got) != 1 || got[0].Task != "stray" || got[0].Frame != "handle_userfault" {
		t.Fatalf("after flush grace = %+v, want stray handle_userfault", got)
	}
}
