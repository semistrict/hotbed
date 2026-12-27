package guestd

import (
	"context"

	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
)

// CopyDisk implements GuestdService.CopyDisk.
func (s *Server) CopyDisk(ctx context.Context, req *guestdv1.CopyDiskRequest) (*guestdv1.CopyDiskResponse, error) {
	return s.copyDisk(ctx, req)
}
