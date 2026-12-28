package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/klauspost/compress/zstd"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/filearchive"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/worker"
)

type sliceChunkStream struct {
	chunks []*pb.FileArchiveChunk
	endErr error
	idx    int
}

func (s *sliceChunkStream) Receive() (*pb.FileArchiveChunk, error) {
	if s.idx < len(s.chunks) {
		c := s.chunks[s.idx]
		s.idx++
		return c, nil
	}
	if s.endErr != nil {
		return nil, s.endErr
	}
	return nil, io.EOF
}

func (s *sliceChunkStream) Close() error { return nil }

func buildTestTarArchive(t *testing.T) ([]byte, map[string][]byte) {
	t.Helper()
	srcRoot := t.TempDir()
	files := map[string][]byte{
		"bundle/alpha.bin": bytes.Repeat([]byte("alpha-section-0123456789\n"), 8000),
		"bundle/beta.bin":  bytes.Repeat([]byte("beta-section-abcdefghijk\n"), 12000),
	}
	for rel, content := range files {
		full := filepath.Join(srcRoot, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(srcRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var buf bytes.Buffer
	err = filearchive.Stream(t.Context(), root, []filearchive.Source{{Name: "bundle", Path: "bundle"}}, func(c *pb.FileArchiveChunk) error {
		buf.Write(c.Data)
		return nil
	})
	if err != nil {
		t.Fatalf("filearchive.Stream: %v", err)
	}
	return buf.Bytes(), files
}

func zstdCompress(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestStreamDownloadFilesResumesZstdAcrossTCPResets(t *testing.T) {
	origBase, origMax := downloadRetryBaseDelay, downloadRetryMaxDelay
	downloadRetryBaseDelay = time.Millisecond
	downloadRetryMaxDelay = 2 * time.Millisecond
	t.Cleanup(func() {
		downloadRetryBaseDelay = origBase
		downloadRetryMaxDelay = origMax
	})

	rawTar, wantFiles := buildTestTarArchive(t)

	// Simulate two mid-stream failures matching #20732:
	//   Attempt 1: zstd-compressed stream cut short with Connect CodeCanceled + TCP reset.
	//   Attempt 2: resumed zstd stream truncated mid-frame with clean EOF (io.ErrUnexpectedEOF).
	//   Attempt 3: resumed zstd stream completes cleanly.
	var attempts int
	var seenOffsets []uint64
	open := func(_ context.Context, req *pb.DownloadFilesRequest) (downloadChunkStream, error) {
		attempts++
		seenOffsets = append(seenOffsets, req.Offset)
		if req.Encoding != worker.DownloadEncodingZstd {
			t.Errorf("attempt %d requested encoding %q, want %q", attempts, req.Encoding, worker.DownloadEncodingZstd)
		}
		if req.Offset > 0 {
			wantHash := sha256.Sum256(rawTar[:req.Offset])
			if req.PrefixSha256 != hex.EncodeToString(wantHash[:]) {
				return nil, api.Errorf(api.CodeConflict, "prefix sha256 mismatch at offset %d", req.Offset)
			}
		}
		switch attempts {
		case 1:
			// Emit first 220 KiB uncompressed (compressed as a flushed zstd prefix),
			// then reset the connection like Cloudflare edge at 8m (#20732).
			var part bytes.Buffer
			zw, _ := zstd.NewWriter(&part)
			_, _ = zw.Write(rawTar[:220<<10])
			_ = zw.Flush()
			return &sliceChunkStream{
				chunks: []*pb.FileArchiveChunk{{
					Data:          part.Bytes(),
					Encoding:      worker.DownloadEncodingZstd,
					ResumedOffset: 0,
				}},
				endErr: connect.NewError(connect.CodeCanceled, "read tcp 1.2.3.4:5678->104.26.14.44:443: read: connection reset by peer"),
			}, nil
		case 2:
			// Emit compressed suffix but drop the last 20 bytes (mid-frame EOF).
			comp := zstdCompress(t, rawTar[req.Offset:])
			cut := comp[:max(1, len(comp)-20)]
			return &sliceChunkStream{
				chunks: []*pb.FileArchiveChunk{{
					Data:          cut,
					Encoding:      worker.DownloadEncodingZstd,
					ResumedOffset: req.Offset,
				}},
			}, nil
		default:
			comp := zstdCompress(t, rawTar[req.Offset:])
			return &sliceChunkStream{
				chunks: []*pb.FileArchiveChunk{{
					Data:          comp,
					Encoding:      worker.DownloadEncodingZstd,
					ResumedOffset: req.Offset,
				}},
			}, nil
		}
	}

	outDir := t.TempDir()
	var stderr bytes.Buffer
	var skipped []string
	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- streamDownloadFiles(t.Context(), deps{stderr: &stderr}, open, "ws-1", "vultr", []string{"bundle"}, pw, &skipped)
	}()
	got, unpackErr := filearchive.Unpack(pr, outDir)
	if err := <-errCh; err != nil {
		t.Fatalf("streamDownloadFiles: %v", err)
	}
	if unpackErr != nil {
		t.Fatalf("Unpack: %v", unpackErr)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3 (offsets=%v)", attempts, seenOffsets)
	}
	if seenOffsets[0] != 0 || seenOffsets[1] == 0 || seenOffsets[2] < seenOffsets[1] {
		t.Fatalf("unexpected resume offsets: %v", seenOffsets)
	}
	if got.Files != len(wantFiles) {
		t.Fatalf("unpacked files = %d, want %d", got.Files, len(wantFiles))
	}
	for rel, want := range wantFiles {
		actual, err := os.ReadFile(filepath.Join(outDir, rel))
		if err != nil {
			t.Fatalf("read unpacked %s: %v", rel, err)
		}
		if !bytes.Equal(actual, want) {
			t.Fatalf("unpacked %s mismatch: got %d bytes, want %d", rel, len(actual), len(want))
		}
	}
	if !strings.Contains(stderr.String(), "resuming...") {
		t.Errorf("expected resume notice on stderr, got %q", stderr.String())
	}
}

func TestStreamDownloadFilesRefusesUnslicedLegacyResume(t *testing.T) {
	origBase, origMax := downloadRetryBaseDelay, downloadRetryMaxDelay
	downloadRetryBaseDelay = time.Millisecond
	downloadRetryMaxDelay = 2 * time.Millisecond
	t.Cleanup(func() {
		downloadRetryBaseDelay = origBase
		downloadRetryMaxDelay = origMax
	})

	rawTar, _ := buildTestTarArchive(t)
	attempts := 0
	open := func(_ context.Context, req *pb.DownloadFilesRequest) (downloadChunkStream, error) {
		attempts++
		if attempts == 1 {
			// Legacy worker: raw tar, drops mid-stream.
			return &sliceChunkStream{
				chunks: []*pb.FileArchiveChunk{{Data: rawTar[:10000]}},
				endErr: connect.NewError(connect.CodeCanceled, "read tcp 1.2.3.4:5678->104.26.14.44:443: read: connection reset by peer"),
			}, nil
		}
		// Legacy worker ignores req.Offset and responds with ResumedOffset=0.
		return &sliceChunkStream{
			chunks: []*pb.FileArchiveChunk{{Data: rawTar, ResumedOffset: 0}},
		}, nil
	}

	outDir := t.TempDir()
	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		var skipped []string
		errCh <- streamDownloadFiles(t.Context(), deps{}, open, "ws-1", "old-node", []string{"bundle"}, pw, &skipped)
	}()
	_, _ = filearchive.Unpack(pr, outDir)
	err := <-errCh
	if api.CodeOf(err) != api.CodePlatformNotSupported {
		t.Fatalf("legacy worker resume err = %v (code=%s), want PLATFORM_NOT_SUPPORTED", err, api.CodeOf(err))
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2 (must not spin)", attempts)
	}
}
