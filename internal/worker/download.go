package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/filearchive"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
)

// DownloadEncodingZstd selects streaming zstd compression for DownloadFiles.
const DownloadEncodingZstd = "zstd"

// DownloadOptions controls optional compression and verified resume on
// Engine.DownloadFilesWithOptions.
type DownloadOptions struct {
	Encoding     string
	Offset       uint64
	PrefixSHA256 string
}

// DownloadFiles streams a raw tar archive of files and directories of the
// workspace (equivalent to DownloadFilesWithOptions with zero options).
func (e *Engine) DownloadFiles(ctx context.Context, id string, paths []string, send func(*pb.FileArchiveChunk) error) error {
	return e.DownloadFilesWithOptions(ctx, id, paths, DownloadOptions{}, send)
}

// DownloadFilesWithOptions streams a tar archive of files and directories of
// the workspace, optionally resuming at an uncompressed byte offset (verified
// against PrefixSHA256) and/or zstd-compressing the stream on the worker before
// it traverses the controller tunnel (#20732).
func (e *Engine) DownloadFilesWithOptions(ctx context.Context, id string, paths []string, opts DownloadOptions, send func(*pb.FileArchiveChunk) error) error {
	enc := strings.ToLower(strings.TrimSpace(opts.Encoding))
	if enc != "" && enc != DownloadEncodingZstd {
		return api.Errorf(api.CodeInvalidArgs, "unsupported download encoding %q (supported: %q)", opts.Encoding, DownloadEncodingZstd)
	}
	wantPrefix := strings.ToLower(strings.TrimSpace(opts.PrefixSHA256))
	if opts.Offset > 0 && wantPrefix != "" && len(wantPrefix) != sha256.Size*2 {
		return api.Errorf(api.CodeInvalidArgs, "invalid prefix_sha256 length %d (want %d hex chars)", len(wantPrefix), sha256.Size*2)
	}
	if enc == "" && opts.Offset == 0 {
		return e.downloadRawArchive(ctx, id, paths, send)
	}
	return streamEncodedDownload(
		func(rawSend func(*pb.FileArchiveChunk) error) error {
			return e.downloadRawArchive(ctx, id, paths, rawSend)
		},
		DownloadOptions{Encoding: enc, Offset: opts.Offset, PrefixSHA256: wantPrefix},
		send,
	)
}

func streamEncodedDownload(
	streamRaw func(func(*pb.FileArchiveChunk) error) error,
	opts DownloadOptions,
	send func(*pb.FileArchiveChunk) error,
) error {
	out := &downloadChunkWriter{
		send:          send,
		encoding:      opts.Encoding,
		resumedOffset: opts.Offset,
		buf:           make([]byte, 0, filearchive.ChunkSize),
	}
	var (
		zw  *zstd.Encoder
		err error
	)
	if opts.Encoding == DownloadEncodingZstd {
		zw, err = zstd.NewWriter(out,
			zstd.WithEncoderLevel(zstd.SpeedDefault),
			zstd.WithEncoderConcurrency(2),
			zstd.WithLowerEncoderMem(true),
		)
		if err != nil {
			return fmt.Errorf("create zstd encoder: %w", err)
		}
		defer func() {
			if zw != nil {
				zw.Reset(io.Discard)
				_ = zw.Close()
			}
		}()
	}

	writePayload := func(p []byte) error {
		if len(p) == 0 {
			return nil
		}
		if zw != nil {
			_, err := zw.Write(p)
			return err
		}
		_, err := out.Write(p)
		return err
	}

	var (
		skipped    uint64
		prefixHash hash.Hash
	)
	if opts.Offset > 0 {
		prefixHash = sha256.New()
	}

	err = streamRaw(func(chunk *pb.FileArchiveChunk) error {
		data := chunk.GetData()
		if skipped < opts.Offset {
			need := opts.Offset - skipped
			take := min(uint64(len(data)), need)
			if take > 0 {
				_, _ = prefixHash.Write(data[:take])
				skipped += take
			}
			rem := data[take:]
			if skipped < opts.Offset {
				return nil
			}
			if opts.PrefixSHA256 != "" {
				got := hex.EncodeToString(prefixHash.Sum(nil))
				if got != opts.PrefixSHA256 {
					return api.Errorf(api.CodeConflict, "workspace files changed while resuming download at offset %d", opts.Offset).
						WithSuggestion("retry the download from the beginning")
				}
			}
			out.addSkipped(chunk.GetSkipped())
			return writePayload(rem)
		}
		out.addSkipped(chunk.GetSkipped())
		return writePayload(data)
	})
	if err != nil {
		return err
	}
	if opts.Offset > 0 && skipped < opts.Offset {
		return api.Errorf(api.CodeConflict, "workspace archive shrank from %d to %d bytes while resuming download", opts.Offset, skipped).
			WithSuggestion("retry the download from the beginning")
	}
	if zw != nil {
		err := zw.Close()
		zw = nil
		if err != nil {
			return err
		}
	}
	if err := out.flush(); err != nil {
		return err
	}
	return out.ensureFirstSent()
}

type downloadChunkWriter struct {
	mu             sync.Mutex
	send           func(*pb.FileArchiveChunk) error
	encoding       string
	resumedOffset  uint64
	firstSent      bool
	buf            []byte
	pendingSkipped []string
}

func (w *downloadChunkWriter) addSkipped(items []string) {
	if len(items) == 0 {
		return
	}
	w.mu.Lock()
	w.pendingSkipped = append(w.pendingSkipped, items...)
	w.mu.Unlock()
}

func (w *downloadChunkWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		k := min(len(p), filearchive.ChunkSize-len(w.buf))
		w.buf = append(w.buf, p[:k]...)
		p = p[k:]
		if len(w.buf) == filearchive.ChunkSize {
			if err := w.flushLocked(); err != nil {
				return 0, err
			}
		}
	}
	return n, nil
}

func (w *downloadChunkWriter) flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.flushLocked()
}

func (w *downloadChunkWriter) flushLocked() error {
	if len(w.buf) == 0 && len(w.pendingSkipped) == 0 {
		return nil
	}
	data := make([]byte, len(w.buf))
	copy(data, w.buf)
	w.buf = w.buf[:0]
	return w.emitLocked(data)
}

func (w *downloadChunkWriter) ensureFirstSent() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.firstSent {
		return nil
	}
	// Emit a confirmation chunk (e.g. resumed at exact uncompressed EOF or
	// empty raw archive) so the caller sees resumed_offset and encoding.
	return w.emitLocked(nil)
}

func (w *downloadChunkWriter) emitLocked(data []byte) error {
	chunk := &pb.FileArchiveChunk{
		Data:    data,
		Skipped: w.pendingSkipped,
	}
	w.pendingSkipped = nil
	if !w.firstSent {
		chunk.Encoding = w.encoding
		chunk.ResumedOffset = w.resumedOffset
		w.firstSent = true
	}
	return w.send(chunk)
}

// PullRepoChanges diffs a workspace's repo checkout against HEAD and streams
// changed/added files (with repo-relative tar paths) alongside deleted paths,
// optionally zstd-compressing the tar stream.
func (e *Engine) PullRepoChanges(ctx context.Context, id, repo string, paths []string, encoding string, send func(*pb.PullRepoChangesChunk) error) error {
	enc := strings.ToLower(strings.TrimSpace(encoding))
	if enc != "" && enc != DownloadEncodingZstd {
		return api.Errorf(api.CodeInvalidArgs, "unsupported pull encoding %q (supported: %q)", encoding, DownloadEncodingZstd)
	}
	if repo == "" || strings.ContainsAny(repo, "/\\") || repo == "." || repo == ".." {
		return api.Errorf(api.CodeInvalidArgs, "invalid repo %q", repo)
	}
	volPath, repos, err := e.checkouts(id)
	if err != nil {
		return err
	}
	foundRepo := false
	for _, r := range repos {
		if r.Repo == repo {
			foundRepo = true
			break
		}
	}
	if !foundRepo {
		return api.Errorf(api.CodeInvalidArgs, "workspace %s has no checkout of repo %q", id, repo)
	}

	rawStream := func(rawSend func(*pb.PullRepoChangesChunk) error) error {
		if e.usesRuntime(id) {
			releaseVM, err := e.useVM(id)
			if err != nil {
				return err
			}
			defer releaseVM()
			e.touchWorkspaceActive(id)
			return e.cfg.Runtime.PullRepoChanges(ctx, id, repo, paths, rawSend)
		}
		isHost := e.isNativeHostWorkspace(id)
		var repoRoot *os.Root
		var dir string
		if isHost {
			wsDir := e.nativeHostWorkspaceDir(id)
			workRoot, werr := os.OpenRoot(wsDir)
			if werr != nil {
				return fmt.Errorf("open workspace root: %w", werr)
			}
			repoRoot, dir, err = openRepoFromWorkRoot(workRoot, wsDir, repo)
			workRoot.Close()
		} else {
			repoRoot, dir, err = openRepoRoot(volPath, repo)
		}
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return api.Errorf(api.CodeNotFound, "repo %s: %v", repo, err)
			}
			return api.Errorf(api.CodeInvalidArgs, "open repo %s: %v", repo, err)
		}
		defer repoRoot.Close()

		var g gitops.Git
		if isHost {
			g = e.nativeHostGit(dir)
		} else {
			if err := verifyCheckoutPath(volPath, repoRoot, dir); err != nil {
				return api.Errorf(api.CodeInvalidArgs, "repo %s: %v", repo, err)
			}
			g, err = e.gitIn(volPath, dir)
			if err != nil {
				return err
			}
		}
		changes, err := gitops.CollectRepoChanges(ctx, g, repoRoot, paths)
		if err != nil {
			return err
		}
		if len(changes.ChangedPaths) == 0 {
			return rawSend(&pb.PullRepoChangesChunk{
				Head:         changes.Head,
				DeletedPaths: changes.DeletedPaths,
			})
		}
		srcs := make([]filearchive.Source, len(changes.ChangedPaths))
		for i, p := range changes.ChangedPaths {
			srcs[i] = filearchive.Source{Name: p, Path: filepath.FromSlash(p)}
		}
		first := true
		return filearchive.Stream(ctx, repoRoot, srcs, func(ch *pb.FileArchiveChunk) error {
			out := &pb.PullRepoChangesChunk{
				Data:    ch.Data,
				Skipped: ch.Skipped,
			}
			if first {
				out.Head = changes.Head
				out.ChangedPaths = changes.ChangedPaths
				out.DeletedPaths = changes.DeletedPaths
				first = false
			}
			return rawSend(out)
		})
	}

	if enc == "" {
		return rawStream(send)
	}
	return streamCompressedPull(rawStream, enc, send)
}

func streamCompressedPull(
	rawStream func(func(*pb.PullRepoChangesChunk) error) error,
	encoding string,
	send func(*pb.PullRepoChangesChunk) error,
) error {
	var (
		head         string
		changedPaths []string
		deletedPaths []string
		firstSent    bool
		pendingSkip  []string
		buf          = make([]byte, 0, filearchive.ChunkSize)
	)
	emit := func(data []byte) error {
		ch := &pb.PullRepoChangesChunk{
			Data:    data,
			Skipped: pendingSkip,
		}
		pendingSkip = nil
		if !firstSent {
			ch.Head = head
			ch.ChangedPaths = changedPaths
			ch.DeletedPaths = deletedPaths
			ch.Encoding = encoding
			firstSent = true
		}
		return send(ch)
	}
	flush := func() error {
		if len(buf) == 0 && len(pendingSkip) == 0 {
			return nil
		}
		data := make([]byte, len(buf))
		copy(data, buf)
		buf = buf[:0]
		return emit(data)
	}
	zw, err := zstd.NewWriter(writerFunc(func(p []byte) (int, error) {
		n := len(p)
		for len(p) > 0 {
			k := min(len(p), filearchive.ChunkSize-len(buf))
			buf = append(buf, p[:k]...)
			p = p[k:]
			if len(buf) == filearchive.ChunkSize {
				if err := flush(); err != nil {
					return 0, err
				}
			}
		}
		return n, nil
	}), zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(2), zstd.WithLowerEncoderMem(true))
	if err != nil {
		return fmt.Errorf("create zstd encoder: %w", err)
	}
	defer func() {
		if zw != nil {
			zw.Reset(io.Discard)
			_ = zw.Close()
		}
	}()

	gotMeta := false
	err = rawStream(func(ch *pb.PullRepoChangesChunk) error {
		if !gotMeta {
			head = ch.GetHead()
			changedPaths = ch.GetChangedPaths()
			deletedPaths = ch.GetDeletedPaths()
			gotMeta = true
		}
		if len(ch.GetSkipped()) > 0 {
			pendingSkip = append(pendingSkip, ch.GetSkipped()...)
		}
		if len(ch.GetData()) > 0 {
			_, werr := zw.Write(ch.GetData())
			return werr
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(changedPaths) > 0 {
		err = zw.Close()
		zw = nil
		if err != nil {
			return err
		}
	} else {
		zw.Reset(io.Discard)
		_ = zw.Close()
		zw = nil
	}
	if err := flush(); err != nil {
		return err
	}
	if !firstSent {
		return emit(nil)
	}
	return nil
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
