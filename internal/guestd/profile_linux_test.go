//go:build linux && (amd64 || arm64)

package guestd

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/flame"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/profiler"
)

// A command whose every process waits once, the last until the command ends:
// ebpf-profiler knows none of them in time and says nothing of those waits by
// then, but the command's profile, read as it ends, has them all.
func TestProfileHasTheOnlyWaitOfAProcess(t *testing.T) {
	if os.Geteuid() != 0 || !hasCgroupV2() {
		t.Skip("needs root, to load eBPF programs, and cgroups")
	}
	p := profiler.NewOTel(profiler.DefaultSampleHz, "")
	if err := p.Start(t.Context()); err != nil {
		t.Skipf("this machine loads no eBPF profiler: %v", err)
	}
	defer p.Stop()
	const waits = pb.ProfileKind_PROFILE_KIND_WAIT
	if st := p.StatusOf(waits); !st.Active {
		t.Fatalf("waits are not sampled: %s", st.Error)
	}
	srv, err := NewServer(ServerConfig{WorkDir: t.TempDir(), StateDir: t.TempDir(), Profiler: p})
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("waits-%d-%d", os.Getpid(), time.Now().UnixNano())
	if _, err := srv.StartCommand(context.Background(), &guestdv1.StartCommandRequest{
		Id:   id,
		Argv: []string{"/bin/sh", "-c", "sleep 0.5; sleep 0.7; :"},
	}); err != nil {
		t.Fatal(err)
	}
	mc, _ := srv.getCmd(id)
	<-mc.done

	ask := func(fn, comm string) *pb.CommandProfile {
		t.Helper()
		got, err := srv.GetProfile(t.Context(), &pb.GetProfileRequest{
			Target: &pb.GetProfileRequest_CommandId{CommandId: id}, Kind: waits, Query: fn, Comm: comm,
		})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	check := func(when string) {
		t.Helper()
		for _, tc := range []struct{ fn, comm string }{{"nanosleep", "sleep"}, {"do_wait", "sh"}} {
			if ms := ask(tc.fn, tc.comm).MatchedSamples; ms < 1150 || ms > 1500 {
				all := ask("", "")
				var lines []string
				for _, st := range all.Stacks {
					lines = append(lines, fmt.Sprintf("%s: %s %d", st.Comm, flame.Fold(all.Frames, st), st.Samples))
				}
				t.Errorf("%s: %s waited %d ms in %s, want 1200; all that was sampled:\n%s", when, tc.comm, ms, tc.fn, strings.Join(lines, "\n"))
			}
		}
	}
	check("as it ended")
	// What ebpf-profiler did sample comes only now, and is no news.
	time.Sleep(time.Second)
	check("a second later")
}
