//go:build !linux

package guestd

import (
	"context"

	"github.com/semistrict/hotbed/internal/api"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
)

// CopyDisk implements GuestdService.CopyDisk, for Linux guests alone.
func (s *Server) CopyDisk(context.Context, *guestdv1.CopyDiskRequest) (*guestdv1.CopyDiskResponse, error) {
	return nil, api.Errorf(api.CodeInvalidArgs, "CopyDisk needs a Linux guest")
}
