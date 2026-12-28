package worker

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestStreamEncodedDownloadZstdAndResume(t *testing.T) {
	t.Parallel()
	// Highly compressible payload (~1 MiB) split across irregular chunks.
	payload := bytes.Repeat([]byte("hotbed-release-binary-section-0123456789abcdef\n"), 22000)
	feedRaw := func(data []byte, skippedAt int, skipped []string) func(func(*pb.FileArchiveChunk) error) error {
		return func(send func(*pb.FileArchiveChunk) error) error {
			step := 37 * 1024
			for off := 0; off < len(data); off += step {
				end := min(off+step, len(data))
				chunk := &pb.FileArchiveChunk{Data: data[off:end]}
				if skippedAt >= off && skippedAt < end {
					chunk.Skipped = skipped
				}
				if err := send(chunk); err != nil {
					return err
				}
			}
			return nil
		}
	}

	// 1. Full zstd stream compresses significantly and round-trips identically.
	var chunks []*pb.FileArchiveChunk
	if err := streamEncodedDownload(feedRaw(payload, 100, []string{"sock"}), DownloadOptions{Encoding: DownloadEncodingZstd}, func(c *pb.FileArchiveChunk) error {
		chunks = append(chunks, c)
		return nil
	}); err != nil {
		t.Fatalf("full zstd download: %v", err)
	}
	if len(chunks) == 0 {
		t.Fatal("expected at least 1 chunk")
	}
	if chunks[0].GetEncoding() != DownloadEncodingZstd || chunks[0].GetResumedOffset() != 0 {
		t.Fatalf("first chunk header = (enc=%q, offset=%d), want (zstd, 0)", chunks[0].GetEncoding(), chunks[0].GetResumedOffset())
	}
	var wire bytes.Buffer
	var skipped []string
	for i, c := range chunks {
		if i > 0 && c.GetEncoding() != "" {
			t.Errorf("chunk %d repeated encoding %q", i, c.GetEncoding())
		}
		wire.Write(c.GetData())
		skipped = append(skipped, c.GetSkipped()...)
	}
	if wire.Len() >= len(payload)/10 {
		t.Fatalf("zstd wire size = %d bytes for %d byte compressible payload (expected >10x ratio)", wire.Len(), len(payload))
	}
	if !slices.Equal(skipped, []string{"sock"}) {
		t.Fatalf("skipped = %v, want [sock]", skipped)
	}
	dec, err := zstd.NewReader(&wire)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(dec)
	dec.Close()
	if err != nil {
		t.Fatalf("zstd decode: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("decoded length = %d, want %d", len(got), len(payload))
	}

	// 2. Resumed zstd stream at mid-archive offset with verified prefix SHA-256.
	resumeAt := uint64(456789)
	sum := sha256.Sum256(payload[:resumeAt])
	prefixHex := hex.EncodeToString(sum[:])
	var resumedChunks []*pb.FileArchiveChunk
	if err := streamEncodedDownload(feedRaw(payload, int(resumeAt)+100, []string{"fifo"}), DownloadOptions{
		Encoding:     DownloadEncodingZstd,
		Offset:       resumeAt,
		PrefixSHA256: prefixHex,
	}, func(c *pb.FileArchiveChunk) error {
		resumedChunks = append(resumedChunks, c)
		return nil
	}); err != nil {
		t.Fatalf("resumed zstd download: %v", err)
	}
	if len(resumedChunks) == 0 || resumedChunks[0].GetResumedOffset() != resumeAt || resumedChunks[0].GetEncoding() != DownloadEncodingZstd {
		t.Fatalf("resumed first chunk = %+v, want encoding=zstd resumedOffset=%d", resumedChunks[0], resumeAt)
	}
	var resumedWire bytes.Buffer
	for _, c := range resumedChunks {
		resumedWire.Write(c.GetData())
	}
	dec2, err := zstd.NewReader(&resumedWire)
	if err != nil {
		t.Fatal(err)
	}
	gotSuffix, err := io.ReadAll(dec2)
	dec2.Close()
	if err != nil {
		t.Fatalf("decode resumed suffix: %v", err)
	}
	if !bytes.Equal(gotSuffix, payload[resumeAt:]) {
		t.Fatalf("resumed suffix length = %d, want %d", len(gotSuffix), len(payload)-int(resumeAt))
	}

	// 3. Resume at exact EOF emits a valid empty zstd frame with resumed_offset echoed.
	fullSum := sha256.Sum256(payload)
	var eofChunks []*pb.FileArchiveChunk
	if err := streamEncodedDownload(feedRaw(payload, -1, nil), DownloadOptions{
		Encoding:     DownloadEncodingZstd,
		Offset:       uint64(len(payload)),
		PrefixSHA256: hex.EncodeToString(fullSum[:]),
	}, func(c *pb.FileArchiveChunk) error {
		eofChunks = append(eofChunks, c)
		return nil
	}); err != nil {
		t.Fatalf("resume at exact EOF: %v", err)
	}
	if len(eofChunks) == 0 || eofChunks[0].GetResumedOffset() != uint64(len(payload)) || eofChunks[0].GetEncoding() != DownloadEncodingZstd {
		t.Fatalf("EOF resume chunk = %+v", eofChunks)
	}
	var eofWire bytes.Buffer
	for _, c := range eofChunks {
		eofWire.Write(c.GetData())
	}
	dec3, err := zstd.NewReader(&eofWire)
	if err != nil {
		t.Fatal(err)
	}
	empty, err := io.ReadAll(dec3)
	dec3.Close()
	if err != nil || len(empty) != 0 {
		t.Fatalf("EOF resume decoded = (%d bytes, %v), want (0, nil)", len(empty), err)
	}

	// 4. Mismatched prefix SHA-256 rejects with CodeConflict before emitting any chunk.
	badChunks := 0
	err = streamEncodedDownload(feedRaw(payload, -1, nil), DownloadOptions{
		Encoding:     DownloadEncodingZstd,
		Offset:       resumeAt,
		PrefixSHA256: hex.EncodeToString(fullSum[:]),
	}, func(*pb.FileArchiveChunk) error {
		badChunks++
		return nil
	})
	if api.CodeOf(err) != api.CodeConflict || badChunks != 0 {
		t.Fatalf("mismatched prefix err=%v (code=%s) chunks=%d, want CONFLICT and 0 chunks", err, api.CodeOf(err), badChunks)
	}

	// 5. Shrank archive rejects with CodeConflict.
	err = streamEncodedDownload(feedRaw(payload[:1000], -1, nil), DownloadOptions{
		Encoding:     DownloadEncodingZstd,
		Offset:       resumeAt,
		PrefixSHA256: prefixHex,
	}, func(*pb.FileArchiveChunk) error {
		return nil
	})
	if api.CodeOf(err) != api.CodeConflict {
		t.Fatalf("shrank archive err=%v (code=%s), want CONFLICT", err, api.CodeOf(err))
	}

	// 6. Multi-chunk incompressible payload (>1 MiB) exercises concurrent zstd
	// block flushes while streamRaw records skipped entries (race regression).
	incompressible := make([]byte, 2<<20)
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range incompressible {
		incompressible[i] = byte(rng.UintN(256))
	}
	var bigWire bytes.Buffer
	var bigSkipped []string
	var bigChunks int
	if err := streamEncodedDownload(func(send func(*pb.FileArchiveChunk) error) error {
		for off := 0; off < len(incompressible); off += 64 << 10 {
			end := min(off+(64<<10), len(incompressible))
			if err := send(&pb.FileArchiveChunk{Data: incompressible[off:end], Skipped: []string{"s"}}); err != nil {
				return err
			}
		}
		return nil
	}, DownloadOptions{Encoding: DownloadEncodingZstd}, func(c *pb.FileArchiveChunk) error {
		bigChunks++
		bigWire.Write(c.GetData())
		bigSkipped = append(bigSkipped, c.GetSkipped()...)
		return nil
	}); err != nil {
		t.Fatalf("multi-chunk incompressible zstd: %v", err)
	}
	if bigChunks < 4 {
		t.Fatalf("expected >=4 chunks for 2 MiB incompressible stream, got %d", bigChunks)
	}
	if len(bigSkipped) != len(incompressible)/(64<<10) {
		t.Fatalf("skipped count = %d, want %d", len(bigSkipped), len(incompressible)/(64<<10))
	}
	decBig, err := zstd.NewReader(&bigWire)
	if err != nil {
		t.Fatal(err)
	}
	gotBig, err := io.ReadAll(decBig)
	decBig.Close()
	if err != nil || !bytes.Equal(gotBig, incompressible) {
		t.Fatalf("incompressible round-trip failed: len=%d err=%v", len(gotBig), err)
	}
}
