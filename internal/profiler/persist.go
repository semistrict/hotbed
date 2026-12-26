package profiler

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/flame"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// maxStoredProfileBytes bounds a stored profile once decompressed.
const maxStoredProfileBytes = 16 << 20

// EncodeProfile is a profile as it is stored, on a worker's disk and in the
// controller's database: gzip-compressed protobuf.
func EncodeProfile(p *pb.CommandProfile) ([]byte, error) {
	raw, err := proto.Marshal(p)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(raw); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// DecodeProfile reads a profile EncodeProfile stored, by this build or an
// older one, admitted (Admit).
func DecodeProfile(stored []byte) (*pb.CommandProfile, error) {
	gz, err := gzip.NewReader(bytes.NewReader(stored))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	raw, err := io.ReadAll(io.LimitReader(gz, maxStoredProfileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxStoredProfileBytes {
		return nil, errors.New("stored profile is over 16 MiB")
	}
	p := &pb.CommandProfile{}
	if err := proto.Unmarshal(raw, p); err != nil {
		return nil, err
	}
	if err := Admit(p); err != nil {
		return nil, err
	}
	return p, nil
}

// SaveProfile writes a profile to path atomically.
func SaveProfile(path string, p *pb.CommandProfile) error {
	if p == nil {
		return nil
	}
	b, err := EncodeProfile(p)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// LoadProfile reads a profile SaveProfile wrote.
func LoadProfile(path string) (*pb.CommandProfile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return DecodeProfile(b)
}

// IsNotExist reports whether err is a missing profile file.
func IsNotExist(err error) bool { return errors.Is(err, os.ErrNotExist) }

// Structural bounds enforced by Admit on profiles from untrusted guests or
// stored payloads (#20268).
const (
	MaxProfileFrames    = 100_000
	MaxProfileStacks    = 50_000
	MaxStackDepth       = 1024
	MaxTotalStackFrames = 1_000_000
)

// Admit checks a profile from elsewhere (stored, in a worker's event or its
// reply) is one this build can read, or says why it is not: every frame and
// stack index must name an entry of its table, stack depth and total frame
// references stay within hard bounds, and no sample count is negative.
func Admit(p *pb.CommandProfile) error {
	if p == nil {
		return errors.New("profile is nil")
	}
	if p.Waits != nil {
		if p.Waits.Waits != nil {
			return fmt.Errorf("profile %s: its waits have waits of their own", p.CommandId)
		}
		if err := Admit(p.Waits); err != nil {
			return fmt.Errorf("its waits: %w", err)
		}
	}
	if len(p.Frames) > MaxProfileFrames {
		return fmt.Errorf("profile %s: has %d frames (max %d)", p.CommandId, len(p.Frames), MaxProfileFrames)
	}
	if len(p.Stacks) > MaxProfileStacks {
		return fmt.Errorf("profile %s: has %d stacks (max %d)", p.CommandId, len(p.Stacks), MaxProfileStacks)
	}
	var totalStackFrames int
	for i, st := range p.Stacks {
		if len(st.Frames) > MaxStackDepth {
			return fmt.Errorf("profile %s: stack %d has depth %d (max %d)", p.CommandId, i, len(st.Frames), MaxStackDepth)
		}
		totalStackFrames += len(st.Frames)
		if totalStackFrames > MaxTotalStackFrames {
			return fmt.Errorf("profile %s: exceeds %d total stack frame references", p.CommandId, MaxTotalStackFrames)
		}
	}
	if err := flame.Check(p.Frames, p.Stacks, p.TopFunctions); err != nil {
		return fmt.Errorf("profile %s: %w", p.CommandId, err)
	}
	nFrames := uint32(len(p.Frames))
	nStacks := uint32(len(p.Stacks))
	for i, b := range p.Buckets {
		if b.TopFrame != noTopFrame && b.TopFrame >= nFrames {
			return fmt.Errorf("profile %s: bucket %d names frame %d of %d", p.CommandId, i, b.TopFrame, nFrames)
		}
		if len(b.StackIndexes) != len(b.StackSamples) {
			return fmt.Errorf("profile %s: bucket %d has %d stack indexes and %d sample counts", p.CommandId, i, len(b.StackIndexes), len(b.StackSamples))
		}
		for j, idx := range b.StackIndexes {
			if idx >= nStacks {
				return fmt.Errorf("profile %s: bucket %d stack %d names stack %d of %d", p.CommandId, i, j, idx, nStacks)
			}
			if b.StackSamples[j] < 0 {
				return fmt.Errorf("profile %s: bucket %d stack %d has negative samples %d", p.CommandId, i, j, b.StackSamples[j])
			}
		}
		if b.DurationMs == 0 {
			// Buckets were all 5 seconds long before they said how long.
			b.DurationMs = bucketDurationMs
		}
	}
	return nil
}
