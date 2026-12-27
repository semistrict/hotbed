package main

import (
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestD7Unlinked(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)
	for _, op := range []string{"status", "disconnect"} {
		link := &pb.D7Link{}
		c.ok(link, "d7", op)
		if link.Status != "disconnected" {
			t.Fatalf("%s: %v", op, link)
		}
	}
	if _, e := c.fails("d7", "status", "--check-workload"); e.Code != api.CodeNotAuthorized {
		t.Fatalf("verify without an organization: %v", e)
	}
	thread := &pb.D7Thread{}
	c.ok(thread, "d7", "thread", "thread-a", "--environment-id", "machine")
	if thread.Id != "thread-a" || thread.Provider != "legacy" || thread.Url != "" {
		t.Fatalf("unlinked thread: %v", thread)
	}
	if _, e := c.fails("d7", "connect"); e.Code != api.CodeNotAuthorized {
		t.Fatalf("connect without a Bouncer org: %v", e)
	}
}
