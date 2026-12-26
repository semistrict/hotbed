//go:build !linux

package kept

import "os"

// cutOff closes from, as who reads it does once they have had enough: a write
// to it from then on fails, as it would have to the pipe it stands in. It
// returns what had been written and not yet read, and whether that is whole.
func cutOff(from *os.File) (rest []byte, whole bool) { return readLast(from) }
