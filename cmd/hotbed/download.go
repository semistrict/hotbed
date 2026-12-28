package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/klauspost/compress/zstd"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/worker"
)

const (
	maxConsecutiveDownloadRetries = 8
	downloadProgressInterval      = 5 * time.Second
)

var (
	downloadRetryBaseDelay = time.Second
	downloadRetryMaxDelay  = 5 * time.Second
	errDownloadUnpackStop  = errors.New("unpack stopped reading")
)

type downloadChunkStream interface {
	Receive() (*pb.FileArchiveChunk, error)
	Close() error
}

type downloadOpener func(ctx context.Context, req *pb.DownloadFilesRequest) (downloadChunkStream, error)

// streamDownloadFiles requests a zstd-compressed DownloadFiles archive and
// writes uncompressed tar bytes into pw, automatically resuming with
// verified (offset, prefix_sha256) across transient stream resets (#20732).
func streamDownloadFiles(
	ctx context.Context,
	d deps,
	open downloadOpener,
	wsID, nodeHost string,
	paths []string,
	pw *io.PipeWriter,
	skippedOut *[]string,
) error {
	var (
		uncompressedWritten uint64
		wireBytes           atomic.Uint64
		consecutiveErrs     int
	)
	prefixHash := sha256.New()
	skippedSeen := map[string]bool{}
	addSkipped := func(items []string) {
		for _, s := range items {
			if !skippedSeen[s] {
				skippedSeen[s] = true
				*skippedOut = append(*skippedOut, s)
			}
		}
	}

	started := time.Now()
	lastProgress := started
	maybeProgress := func() {
		if d.stderr == nil || uncompressedWritten == 0 {
			return
		}
		now := time.Now()
		if now.Sub(started) < downloadProgressInterval || now.Sub(lastProgress) < downloadProgressInterval {
			return
		}
		lastProgress = now
		secs := now.Sub(started).Seconds()
		rate := float64(uncompressedWritten) / max(secs, 0.001)
		wb := wireBytes.Load()
		if wb > 0 && wb < uncompressedWritten {
			fmt.Fprintf(d.stderr, "hotbed: downloading %s (%s on wire, %s/s)...\n",
				formatBytes(int64(uncompressedWritten)),
				formatBytes(int64(wb)),
				formatBytes(int64(rate)),
			)
		} else {
			fmt.Fprintf(d.stderr, "hotbed: downloading %s (%s/s)...\n",
				formatBytes(int64(uncompressedWritten)),
				formatBytes(int64(rate)),
			)
		}
	}

	sink := &downloadResumeSink{
		pw:      pw,
		hash:    prefixHash,
		written: &uncompressedWritten,
		onWrite: maybeProgress,
	}

	retryDelay := downloadRetryBaseDelay
	for {
		before := uncompressedWritten
		req := &pb.DownloadFilesRequest{
			WorkspaceId: wsID,
			Paths:       paths,
			Encoding:    worker.DownloadEncodingZstd,
		}
		if uncompressedWritten > 0 {
			req.Offset = uncompressedWritten
			req.PrefixSha256 = hex.EncodeToString(prefixHash.Sum(nil))
		}

		err := runDownloadAttempt(ctx, open, req, nodeHost, sink, &wireBytes, addSkipped)
		if err == nil {
			_ = pw.Close()
			return nil
		}
		if errors.Is(err, errDownloadUnpackStop) {
			return nil
		}
		if !isRetryableDownloadErr(ctx, err) {
			_ = pw.CloseWithError(err)
			return err
		}
		if uncompressedWritten > before {
			consecutiveErrs = 0
			retryDelay = downloadRetryBaseDelay
		}
		consecutiveErrs++
		if consecutiveErrs > maxConsecutiveDownloadRetries {
			_ = pw.CloseWithError(err)
			return err
		}
		if d.stream != nil {
			api.ResetClientTransport(d.stream)
		}
		if d.stderr != nil {
			if uncompressedWritten > 0 {
				fmt.Fprintf(d.stderr, "hotbed: download interrupted at %s (%s); resuming...\n",
					formatBytes(int64(uncompressedWritten)), api.FromConnect(err).Message)
			} else {
				fmt.Fprintf(d.stderr, "hotbed: download interrupted (%s); retrying...\n",
					api.FromConnect(err).Message)
			}
			lastProgress = time.Now()
		}
		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = pw.CloseWithError(ctx.Err())
			return ctx.Err()
		case <-timer.C:
		}
		retryDelay = min(retryDelay*2, downloadRetryMaxDelay)
	}
}

func runDownloadAttempt(
	ctx context.Context,
	open downloadOpener,
	req *pb.DownloadFilesRequest,
	nodeHost string,
	sink *downloadResumeSink,
	wireBytes *atomic.Uint64,
	addSkipped func([]string),
) error {
	attemptCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	in, err := open(attemptCtx, req)
	if err != nil {
		return err
	}
	defer in.Close()

	first, err := in.Receive()
	if errors.Is(err, io.EOF) {
		if req.Offset > 0 {
			return io.ErrUnexpectedEOF
		}
		return nil
	}
	if err != nil {
		return err
	}
	if req.Offset > 0 && first.GetResumedOffset() != req.Offset {
		host := nodeHost
		if host == "" {
			host = "worker"
		}
		return api.Errorf(api.CodePlatformNotSupported, "%s does not support resumable downloads yet (upgrade worker)", host)
	}
	enc := strings.ToLower(strings.TrimSpace(first.GetEncoding()))
	switch enc {
	case "":
		return drainRawDownload(in, first, sink, wireBytes, addSkipped)
	case worker.DownloadEncodingZstd:
		return drainZstdDownload(cancel, in, first, sink, wireBytes, addSkipped)
	default:
		return api.Errorf(api.CodeInternal, "unsupported download stream encoding %q", enc)
	}
}

func drainRawDownload(
	in downloadChunkStream,
	first *pb.FileArchiveChunk,
	sink *downloadResumeSink,
	wireBytes *atomic.Uint64,
	addSkipped func([]string),
) error {
	handle := func(chunk *pb.FileArchiveChunk) error {
		addSkipped(chunk.GetSkipped())
		data := chunk.GetData()
		wireBytes.Add(uint64(len(data)))
		if len(data) == 0 {
			return nil
		}
		_, err := sink.Write(data)
		return err
	}
	if err := handle(first); err != nil {
		return err
	}
	for {
		chunk, err := in.Receive()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := handle(chunk); err != nil {
			return err
		}
	}
}

func drainZstdDownload(
	cancel context.CancelFunc,
	in downloadChunkStream,
	first *pb.FileArchiveChunk,
	sink *downloadResumeSink,
	wireBytes *atomic.Uint64,
	addSkipped func([]string),
) error {
	zpr, zpw := io.Pipe()
	dec, err := zstd.NewReader(zpr, zstd.WithDecoderConcurrency(1))
	if err != nil {
		_ = zpr.Close()
		_ = zpw.Close()
		return fmt.Errorf("create zstd decoder: %w", err)
	}
	defer dec.Close()

	recvErr := make(chan error, 1)
	go func() {
		feed := func(chunk *pb.FileArchiveChunk) error {
			addSkipped(chunk.GetSkipped())
			data := chunk.GetData()
			wireBytes.Add(uint64(len(data)))
			if len(data) == 0 {
				return nil
			}
			_, err := zpw.Write(data)
			return err
		}
		if err := feed(first); err != nil {
			recvErr <- nil
			return
		}
		for {
			chunk, err := in.Receive()
			if errors.Is(err, io.EOF) {
				_ = zpw.Close()
				recvErr <- nil
				return
			}
			if err != nil {
				_ = zpw.CloseWithError(err)
				recvErr <- err
				return
			}
			if err := feed(chunk); err != nil {
				recvErr <- nil
				return
			}
		}
	}()

	_, copyErr := io.Copy(sink, dec)
	if copyErr != nil {
		_ = zpr.CloseWithError(copyErr)
		cancel()
	}
	rerr := <-recvErr
	if errors.Is(copyErr, errDownloadUnpackStop) {
		return errDownloadUnpackStop
	}
	if rerr != nil {
		return rerr
	}
	if copyErr != nil {
		// A clean HTTP EOF mid-zstd-frame surfaces as io.ErrUnexpectedEOF (or
		// zstd truncation); wrap as io.ErrUnexpectedEOF so the outer loop resumes.
		if errors.Is(copyErr, io.ErrUnexpectedEOF) || strings.Contains(strings.ToLower(copyErr.Error()), "unexpected eof") {
			return fmt.Errorf("truncated zstd stream: %w", io.ErrUnexpectedEOF)
		}
		return copyErr
	}
	return nil
}

type downloadResumeSink struct {
	pw      *io.PipeWriter
	hash    hash.Hash
	written *uint64
	onWrite func()
}

func (s *downloadResumeSink) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n, err := s.pw.Write(p)
	if n > 0 {
		_, _ = s.hash.Write(p[:n])
		*s.written += uint64(n)
		if s.onWrite != nil {
			s.onWrite()
		}
	}
	if err != nil {
		return n, errDownloadUnpackStop
	}
	return n, nil
}

func isRetryableDownloadErr(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, errDownloadUnpackStop) {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	ae := api.FromConnect(err)
	if ae != nil {
		switch ae.Code {
		case api.CodeNotFound, api.CodeInvalidArgs, api.CodeConflict, api.CodeNotAuthorized, api.CodePlatformNotSupported:
			return false
		case api.CodeWorkerUnreachable, api.CodeControllerUnreachable:
			return true
		}
		if ae.Retryable {
			return true
		}
	}
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded:
		return true
	case connect.CodeCanceled:
		// Server/proxy TCP resets surface through Connect as CodeCanceled even
		// though the caller's own context was not cancelled (#20732).
		return ctx.Err() == nil
	}
	lower := strings.ToLower(err.Error())
	for _, needle := range []string{
		"connection reset by peer",
		"broken pipe",
		"unexpected eof",
		"network connection lost",
		"stream error:",
		"http2:",
		"use of closed network connection",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}
