//go:build !linux

package guestd

import (
	"context"
	"io"

	"github.com/semistrict/hotbed/internal/api"
	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
)

func applyAttachedRootfsDelta(context.Context, *guestdv1.ApplyRootfsDeltaHeader, io.Reader) (*guestdv1.ApplyRootfsDeltaResponse, error) {
	return nil, api.Errorf(api.CodeInvalidArgs, "ApplyRootfsDelta needs a Linux guest")
}
