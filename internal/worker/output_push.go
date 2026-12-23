package worker

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cmdlog"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
)

const (
	outputPushPollInterval = 2 * time.Second
	outputPushBatchBytes   = 256 << 10
	outputPushMaxChunks    = 256
	outputPushRPCTimeout   = 15 * time.Second
)

type outputStream struct {
	offset     int64
	eofSent    bool
	tsIdx      *cmdlog.TimestampIndex
	failures   int
	retryAfter time.Time
}

// outputPusher incrementally pushes command output chunks (with per-chunk
// receive timestamps and logical byte offsets) to each command's CommandDO
// via ClusterService.PushCommandOutput as output arrives and on completion.
type outputPusher struct {
	eng         *Engine
	cluster     hotbedv1connect.ClusterServiceClient
	streams     map[string]*outputStream
	buf         []byte
	now         func() time.Time
	unsupported bool
	active      bool
}

func newOutputPusher(eng *Engine, cluster hotbedv1connect.ClusterServiceClient) *outputPusher {
	return &outputPusher{
		eng:     eng,
		cluster: cluster,
		streams: map[string]*outputStream{},
		buf:     make([]byte, outputPushBatchBytes),
		now:     time.Now,
	}
}

func (p *outputPusher) nowTime() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// clearBackoff clears per-command failure backoff timers after a sibling loop
// proves the controller has recovered from an outage.
func (p *outputPusher) clearBackoff() {
	for _, st := range p.streams {
		st.retryAfter = time.Time{}
	}
}

// hasActiveWork reports whether any tracked command is still running or has
// pending output/EOF to push.
func (p *outputPusher) hasActiveWork() bool {
	targets := p.eng.outputTargets()
	for _, t := range targets {
		st := p.streams[t.id]
		if !t.ended || st == nil || !st.eofSent {
			return true
		}
	}
	return false
}

// once scans active/recently-ended commands and pushes up to one batch per
// command with new output or a pending EOF. Returns more=true if any command
// still has unread bytes remaining on disk.
func (p *outputPusher) once(ctx context.Context) (more bool, err error) {
	targets := p.eng.outputTargets()
	if len(targets) == 0 {
		clear(p.streams)
		p.active = false
		return false, nil
	}
	active := make(map[string]struct{}, len(targets))
	for _, t := range targets {
		active[t.id] = struct{}{}
	}
	for id := range p.streams {
		if _, ok := active[id]; !ok {
			delete(p.streams, id)
		}
	}

	type cmdFailure struct {
		id  string
		st  *outputStream
		err error
	}
	var firstErr error
	var failedCmds []cmdFailure
	succeeded := 0
	hasActive := false
	now := p.nowTime()
	for _, t := range targets {
		st := p.streams[t.id]
		if st == nil {
			st = &outputStream{}
			p.streams[t.id] = st
		}
		if st.eofSent {
			continue
		}
		if !st.retryAfter.IsZero() && now.Before(st.retryAfter) {
			hasActive = true
			continue
		}
		pushed, cmdMore, err := p.pushCommand(ctx, t, st)
		if !t.ended || !st.eofSent {
			hasActive = true
		}
		if err != nil {
			if ctx.Err() != nil {
				p.active = true
				return false, err
			}
			e := api.FromConnect(err)
			if e.Code == api.CodeNotJoined || e.Code == api.CodeClusterMismatch {
				p.active = true
				return false, err
			}
			failedCmds = append(failedCmds, cmdFailure{id: t.id, st: st, err: err})
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		st.failures = 0
		st.retryAfter = time.Time{}
		if p.unsupported {
			p.active = hasActive
			return false, nil
		}
		if pushed {
			succeeded++
		}
		if cmdMore {
			more = true
		}
	}
	p.active = hasActive
	// If at least one command pushed output cleanly, the controller is reachable
	// and the failing command(s) are isolated (e.g. one wedged CommandDO): arm
	// per-command backoff and let healthy commands stream without global backoff.
	// When no command succeeded, leave retryAfter unset so runOutputPusher's
	// global backoff owns retries without double-backing off.
	if succeeded > 0 {
		failNow := p.nowTime()
		for _, f := range failedCmds {
			f.st.failures++
			wait := min(time.Second<<min(f.st.failures-1, 6), maxRetryWait)
			f.st.retryAfter = failNow.Add(wait)
			if f.st.failures == 1 || f.st.failures%10 == 1 {
				slog.Warn("push command output failed; backing off command", "command", f.id, "err", api.FromConnect(f.err), "failures", f.st.failures)
			}
		}
		return more, nil
	}
	return more, firstErr
}

var errOutputPushChunkLimit = errors.New("output push chunk limit")

func (p *outputPusher) pushCommand(ctx context.Context, t outputTarget, st *outputStream) (pushed, more bool, err error) {
	var chunks []*pb.CommandOutputChunk
	var fileSize int64
	offset := st.offset

	// Stat before opening so quiet live commands skip open/ReadDropped/ReadAt/close
	// syscalls on every 2s poll (Compact never reduces logical file size or drops
	// bytes within the final tail window, so offset >= fileSize guarantees 0 unread bytes).
	if info, serr := os.Stat(t.logPath); errors.Is(serr, fs.ErrNotExist) {
		// Command has written no output file yet.
	} else if serr != nil {
		return false, false, serr
	} else {
		fileSize = info.Size()
	}

	if fileSize > offset {
		f, err := os.Open(t.logPath)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			fileSize = 0
		case err != nil:
			return false, false, err
		default:
			defer f.Close()
			if info, serr := f.Stat(); serr == nil {
				fileSize = info.Size()
			}
			data, next, dropped, rerr := cmdlog.ReadChunk(f, t.logPath, offset, p.buf)
			if rerr != nil {
				return false, false, rerr
			}
			if len(data) > 0 {
				if !dropped {
					if st.tsIdx == nil {
						if idx, terr := cmdlog.ReadTimestampsFrom(t.logPath, offset); terr == nil {
							st.tsIdx = idx
						} else {
							st.tsIdx = &cmdlog.TimestampIndex{}
						}
					} else if next > st.tsIdx.MaxOffset() {
						_ = st.tsIdx.Refresh(t.logPath)
					}
					if !t.ended {
						// Every recorder writes a byte before its timestamp
						// (TimestampWriter, the host's RecordIfGrown poller):
						// bytes past the index wait for theirs, as CommandDO
						// keeps a chunk's timestamp for good. Once it ended,
						// its output was read to the end and stamped
						// (finishOutput), so what is left goes as it is.
						covered := max(0, st.tsIdx.MaxOffset()-offset)
						data = data[:min(int64(len(data)), covered)]
						next = offset + int64(len(data))
					}
					hitLimit := false
					_ = st.tsIdx.SplitChunks(offset, data, func(chunkOff int64, chunk []byte, ts int64) error {
						if len(chunks) >= outputPushMaxChunks {
							hitLimit = true
							return errOutputPushChunkLimit
						}
						cp := append([]byte(nil), chunk...)
						chunks = append(chunks, &pb.CommandOutputChunk{
							Offset:     chunkOff,
							NextOffset: chunkOff + int64(len(chunk)),
							ReceivedAt: ts,
							Data:       cp,
						})
						return nil
					})
					if hitLimit {
						// Keep prefix that fits within chunk count limit; next pass reads the rest.
						next = chunks[len(chunks)-1].NextOffset
					}
				} else {
					cp := append([]byte(nil), data...)
					chunks = append(chunks, &pb.CommandOutputChunk{
						Offset:     offset,
						NextOffset: next,
						ReceivedAt: 0,
						Data:       cp,
					})
				}
				offset = next
			}
		}
	}

	reachedEOF := offset >= fileSize
	sendEOF := t.ended && reachedEOF
	if len(chunks) == 0 && !sendEOF {
		return false, false, nil
	}

	rpcCtx, cancel := context.WithTimeout(ctx, outputPushRPCTimeout)
	defer cancel()
	resp, err := p.cluster.PushCommandOutput(rpcCtx, &pb.PushCommandOutputRequest{
		CommandId: t.id,
		Chunks:    chunks,
		Eof:       sendEOF,
	})
	if err != nil {
		if connect.CodeOf(err) == connect.CodeUnimplemented {
			if !p.unsupported {
				slog.Info("controller does not support PushCommandOutput yet; skipping live output push")
				p.unsupported = true
			}
			return false, false, nil
		}
		return false, false, err
	}
	p.unsupported = false
	if ack := resp.GetAckedOffset(); ack > offset {
		offset = ack
	}
	st.offset = offset
	if sendEOF {
		st.eofSent = true
		st.tsIdx = nil
	} else if st.tsIdx != nil {
		st.tsIdx.TrimBefore(st.offset)
	}
	return true, !reachedEOF, nil
}

// runOutputPusher runs p until ctx ends: pushing output within
// outputPushPollInterval while commands are active (immediately while more
// bytes remain or on kick), and sleeping until kicked when no commands have
// pending output. Peer wake signals only interrupt failure backoff so healthy
// heartbeats do not cause redundant idle scans.
func runOutputPusher(ctx context.Context, p *outputPusher, kicked, wake <-chan struct{}, onFail func(error)) error {
	failures := 0
	timer := time.NewTimer(outputPushPollInterval)
	timer.Stop()
	defer timer.Stop()
	for {
		if wake != nil {
			select {
			case <-wake:
				p.clearBackoff()
			default:
			}
		}
		more, err := p.once(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			e := api.FromConnect(err)
			switch {
			case e.Code == api.CodeNotJoined || e.Code == api.CodeClusterMismatch:
				return e
			case failures == 0 || failures%10 == 0:
				slog.Warn("push output failed; retrying", "err", e, "failures", failures+1)
			}
			if onFail != nil {
				onFail(err)
			}
			failures++
			wait := min(time.Second<<min(failures-1, 6), maxRetryWait)
			timer.Reset(wait)
			select {
			case <-ctx.Done():
				return nil
			case <-wake:
				timer.Stop()
				p.clearBackoff()
			case <-timer.C:
			}
			continue
		}
		failures = 0
		if more {
			continue
		}
		if !p.active {
			select {
			case <-ctx.Done():
				return nil
			case <-kicked:
			}
			continue
		}
		wait := outputPushPollInterval
		if p.unsupported {
			wait = api.ReportInterval
		}
		timer.Reset(wait)
		select {
		case <-ctx.Done():
			return nil
		case <-kicked:
			timer.Stop()
		case <-timer.C:
		}
	}
}
