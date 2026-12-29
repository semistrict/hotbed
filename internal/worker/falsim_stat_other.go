//go:build !linux && !darwin

package worker

import (
	"os"
	"time"
)

func fileLatestUseTime(info os.FileInfo) time.Time {
	return info.ModTime()
}
