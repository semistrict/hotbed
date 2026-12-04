//go:build !linux

package worker

import (
	"context"

	"github.com/semistrict/hotbed/internal/statedir"
)

func reconcileManagedHost(context.Context, string, string, *statedir.ManagedHostConfig, statedir.VMConfig) error {
	return nil
}

func managedMachinedUnitFiles(*statedir.ManagedHostConfig, string) []string { return nil }
