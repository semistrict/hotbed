// Package nbd implements a read-only NBD (Network Block Device) server over
// Unix domain sockets for serving immutable CladeFS disk snapshots to L0
// Falsim processes without host FUSE mounts or kernel block modules.
package nbd

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
)

const (
	nbdMagic            uint64 = 0x4e42444d41474943 // "NBDMAGIC"
	ihaveOptMagic       uint64 = 0x49484156454f5054 // "IHAVEOPT"
	optReplyMagic       uint64 = 0x0003e889045565a9
	requestMagic        uint32 = 0x25609513
	simpleReplyMagic    uint32 = 0x67446698
	flagFixedNewstyle   uint16 = 1 << 0
	flagNoZeroes        uint16 = 1 << 1
	txFlagHasFlags      uint16 = 1 << 0
	txFlagReadOnly      uint16 = 1 << 1
	txFlagSendFlush     uint16 = 1 << 2
	optExportName       uint32 = 1
	optAbort            uint32 = 2
	optList             uint32 = 3
	optInfo             uint32 = 6
	optGo               uint32 = 7
	repAck              uint32 = 1
	repServer           uint32 = 2
	repInfo             uint32 = 3
	repErrUnsup         uint32 = (1 << 31) | 1
	repErrInvalid       uint32 = (1 << 31) | 3
	repErrUnknown       uint32 = (1 << 31) | 6
	infoExport          uint16 = 0
	infoName            uint16 = 1
	infoBlockSize       uint16 = 3
	cmdRead             uint16 = 0
	cmdWrite            uint16 = 1
	cmdDisc             uint16 = 2
	cmdFlush            uint16 = 3
	cmdTrim             uint16 = 4
	cmdWriteZeroes      uint16 = 6
	errPerm             uint32 = 1
	errIO               uint32 = 5
	errInval            uint32 = 22
	errOverflow         uint32 = 75
	maxReadLen          uint32 = 4 << 20 // 4 MiB max single NBD read
	maxOptDataLen       uint32 = 64 << 10
	minBlockSize        uint32 = 512
	preferredBlockSize  uint32 = 4096
)

// BlockReader provides immutable, positional read-only access to a block image.
type BlockReader interface {
	Size() int64
	ReadAt(ctx context.Context, p []byte, off int64) (int, error)
}

// Export binds an export name ("" for the default export) to a BlockReader.
type Export struct {
	Name   string
	Reader BlockReader
}

// Server serves one or more immutable read-only block exports over NBD.
type Server struct {
	exports  map[string]BlockReader
	defName  string
	ln       net.Listener
	sockPath string

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	closeOnce sync.Once
}

// NewServer constructs a read-only NBD server for the given exports.
// The first export is also served when a client requests the default ("") name.
func NewServer(exports ...Export) (*Server, error) {
	if len(exports) == 0 {
		return nil, errors.New("nbd: at least one export is required")
	}
	m := make(map[string]BlockReader, len(exports))
	var defName string
	for i, exp := range exports {
		if exp.Reader == nil {
			return nil, fmt.Errorf("nbd: export %q has nil reader", exp.Name)
		}
		if exp.Reader.Size() < 0 {
			return nil, fmt.Errorf("nbd: export %q has negative size %d", exp.Name, exp.Reader.Size())
		}
		if i == 0 {
			defName = exp.Name
		}
		m[exp.Name] = exp.Reader
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		exports: m,
		defName: defName,
		ctx:     ctx,
		cancel:  cancel,
	}, nil
}

// ListenUnix binds a Unix domain socket at sockPath, sets permissions (and
// optional ownership when uid/gid >= 0), and begins serving in the background.
func (s *Server) ListenUnix(sockPath string, uid, gid int, mode os.FileMode) error {
	if sockPath == "" {
		return errors.New("nbd: socket path is required")
	}
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o755); err != nil {
		return fmt.Errorf("nbd: mkdir %s: %w", filepath.Dir(sockPath), err)
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return fmt.Errorf("nbd: listen %s: %w", sockPath, err)
	}
	if mode == 0 {
		mode = 0o600
	}
	if err := os.Chmod(sockPath, mode); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return fmt.Errorf("nbd: chmod %s: %w", sockPath, err)
	}
	if uid >= 0 || gid >= 0 {
		_ = os.Chown(sockPath, uid, gid)
	}
	s.ln = ln
	s.sockPath = sockPath
	s.wg.Add(1)
	go s.acceptLoop(ln)
	return nil
}

// ServeListener serves NBD connections on an existing net.Listener in the background.
func (s *Server) ServeListener(ln net.Listener) {
	s.ln = ln
	s.wg.Add(1)
	go s.acceptLoop(ln)
}

// SockPath returns the bound Unix socket path (empty if ServeListener was used).
func (s *Server) SockPath() string { return s.sockPath }

// Close stops accepting connections, cancels in-flight reads, unlinks the Unix
// socket, and waits for active connection handlers to finish.
func (s *Server) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.cancel()
		if s.ln != nil {
			err = s.ln.Close()
		}
		s.wg.Wait()
		if s.sockPath != "" {
			_ = os.Remove(s.sockPath)
		}
	})
	return err
}

func (s *Server) acceptLoop(ln net.Listener) {
	defer s.wg.Done()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			s.serveConn(c)
		}(conn)
	}
}

func (s *Server) lookupExport(name string) (string, BlockReader, bool) {
	if r, ok := s.exports[name]; ok {
		return name, r, true
	}
	if name == "" {
		if r, ok := s.exports[s.defName]; ok {
			return s.defName, r, true
		}
	}
	return "", nil, false
}

func (s *Server) serveConn(conn net.Conn) {
	defer conn.Close()
	// Close conn immediately when server context cancels so blocked reads unblock.
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-s.ctx.Done():
			_ = conn.Close()
		case <-stopWatch:
		}
	}()

	rw := bufio.NewReadWriter(bufio.NewReaderSize(conn, 64<<10), bufio.NewWriterSize(conn, 64<<10))
	reader, ok := s.handshake(rw)
	if !ok {
		return
	}
	s.transmit(rw, reader)
}

func (s *Server) handshake(rw *bufio.ReadWriter) (BlockReader, bool) {
	// Server greeting: NBDMAGIC (8) + IHAVEOPT (8) + handshake flags (2).
	var greet [18]byte
	binary.BigEndian.PutUint64(greet[0:8], nbdMagic)
	binary.BigEndian.PutUint64(greet[8:16], ihaveOptMagic)
	binary.BigEndian.PutUint16(greet[16:18], flagFixedNewstyle|flagNoZeroes)
	if _, err := rw.Write(greet[:]); err != nil {
		return nil, false
	}
	if err := rw.Flush(); err != nil {
		return nil, false
	}

	// Client flags (4 bytes).
	var clientFlagsBuf [4]byte
	if _, err := io.ReadFull(rw, clientFlagsBuf[:]); err != nil {
		return nil, false
	}
	clientFlags := binary.BigEndian.Uint32(clientFlagsBuf[:])
	noZeroes := (clientFlags & uint32(flagNoZeroes)) != 0

	// Option haggling loop.
	for {
		var hdr [16]byte
		if _, err := io.ReadFull(rw, hdr[:]); err != nil {
			return nil, false
		}
		if binary.BigEndian.Uint64(hdr[0:8]) != ihaveOptMagic {
			return nil, false
		}
		opt := binary.BigEndian.Uint32(hdr[8:12])
		dataLen := binary.BigEndian.Uint32(hdr[12:16])
		if dataLen > maxOptDataLen {
			_ = writeOptReply(rw, opt, repErrInvalid, nil)
			return nil, false
		}
		var data []byte
		if dataLen > 0 {
			data = make([]byte, dataLen)
			if _, err := io.ReadFull(rw, data); err != nil {
				return nil, false
			}
		}

		switch opt {
		case optAbort:
			_ = writeOptReply(rw, opt, repAck, nil)
			return nil, false

		case optList:
			if dataLen != 0 {
				if err := writeOptReply(rw, opt, repErrInvalid, nil); err != nil {
					return nil, false
				}
				continue
			}
			for name := range s.exports {
				payload := make([]byte, 4+len(name))
				binary.BigEndian.PutUint32(payload[0:4], uint32(len(name)))
				copy(payload[4:], name)
				if err := writeOptReply(rw, opt, repServer, payload); err != nil {
					return nil, false
				}
			}
			if err := writeOptReply(rw, opt, repAck, nil); err != nil {
				return nil, false
			}

		case optExportName:
			name := string(data)
			_, reader, ok := s.lookupExport(name)
			if !ok {
				return nil, false
			}
			var resp [10]byte
			binary.BigEndian.PutUint64(resp[0:8], uint64(reader.Size()))
			binary.BigEndian.PutUint16(resp[8:10], txFlagHasFlags|txFlagReadOnly|txFlagSendFlush)
			if _, err := rw.Write(resp[:]); err != nil {
				return nil, false
			}
			if !noZeroes {
				var zeroes [124]byte
				if _, err := rw.Write(zeroes[:]); err != nil {
					return nil, false
				}
			}
			if err := rw.Flush(); err != nil {
				return nil, false
			}
			return reader, true

		case optInfo, optGo:
			name, ok := parseInfoGoExportName(data)
			if !ok {
				if err := writeOptReply(rw, opt, repErrInvalid, nil); err != nil {
					return nil, false
				}
				continue
			}
			resolvedName, reader, found := s.lookupExport(name)
			if !found {
				if err := writeOptReply(rw, opt, repErrUnknown, nil); err != nil {
					return nil, false
				}
				continue
			}
			// NBD_INFO_EXPORT: type(2) + size(8) + txFlags(2)
			var infoExp [12]byte
			binary.BigEndian.PutUint16(infoExp[0:2], infoExport)
			binary.BigEndian.PutUint64(infoExp[2:10], uint64(reader.Size()))
			binary.BigEndian.PutUint16(infoExp[10:12], txFlagHasFlags|txFlagReadOnly|txFlagSendFlush)
			if err := writeOptReply(rw, opt, repInfo, infoExp[:]); err != nil {
				return nil, false
			}
			// NBD_INFO_NAME
			infoNm := make([]byte, 2+len(resolvedName))
			binary.BigEndian.PutUint16(infoNm[0:2], infoName)
			copy(infoNm[2:], resolvedName)
			if err := writeOptReply(rw, opt, repInfo, infoNm); err != nil {
				return nil, false
			}
			// NBD_INFO_BLOCK_SIZE: type(2) + min(4) + pref(4) + max(4)
			var infoBS [14]byte
			binary.BigEndian.PutUint16(infoBS[0:2], infoBlockSize)
			binary.BigEndian.PutUint32(infoBS[2:6], minBlockSize)
			binary.BigEndian.PutUint32(infoBS[6:10], preferredBlockSize)
			binary.BigEndian.PutUint32(infoBS[10:14], maxReadLen)
			if err := writeOptReply(rw, opt, repInfo, infoBS[:]); err != nil {
				return nil, false
			}
			if err := writeOptReply(rw, opt, repAck, nil); err != nil {
				return nil, false
			}
			if opt == optGo {
				return reader, true
			}

		default:
			if err := writeOptReply(rw, opt, repErrUnsup, nil); err != nil {
				return nil, false
			}
		}
	}
}

func parseInfoGoExportName(data []byte) (string, bool) {
	if len(data) < 6 {
		return "", false
	}
	nameLen := int(binary.BigEndian.Uint32(data[0:4]))
	if 4+nameLen+2 > len(data) {
		return "", false
	}
	name := string(data[4 : 4+nameLen])
	nReqs := int(binary.BigEndian.Uint16(data[4+nameLen : 6+nameLen]))
	if 6+nameLen+2*nReqs != len(data) {
		return "", false
	}
	return name, true
}

func writeOptReply(rw *bufio.ReadWriter, opt, replyType uint32, payload []byte) error {
	var hdr [20]byte
	binary.BigEndian.PutUint64(hdr[0:8], optReplyMagic)
	binary.BigEndian.PutUint32(hdr[8:12], opt)
	binary.BigEndian.PutUint32(hdr[12:16], replyType)
	binary.BigEndian.PutUint32(hdr[16:20], uint32(len(payload)))
	if _, err := rw.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := rw.Write(payload); err != nil {
			return err
		}
	}
	return rw.Flush()
}

func (s *Server) transmit(rw *bufio.ReadWriter, reader BlockReader) {
	size := reader.Size()
	var reqHdr [28]byte
	var buf []byte

	for {
		if _, err := io.ReadFull(rw, reqHdr[:]); err != nil {
			return
		}
		if binary.BigEndian.Uint32(reqHdr[0:4]) != requestMagic {
			return
		}
		// cmdFlags := binary.BigEndian.Uint16(reqHdr[4:6])
		cmdType := binary.BigEndian.Uint16(reqHdr[6:8])
		handle := binary.BigEndian.Uint64(reqHdr[8:16])
		offset := binary.BigEndian.Uint64(reqHdr[16:24])
		length := binary.BigEndian.Uint32(reqHdr[24:28])

		switch cmdType {
		case cmdDisc:
			return

		case cmdRead:
			if length > maxReadLen {
				if err := writeSimpleReply(rw, errOverflow, handle, nil); err != nil {
					return
				}
				continue
			}
			if int64(offset) < 0 || int64(offset)+int64(length) > size || int64(offset)+int64(length) < int64(offset) {
				if err := writeSimpleReply(rw, errInval, handle, nil); err != nil {
					return
				}
				continue
			}
			if length == 0 {
				if err := writeSimpleReply(rw, 0, handle, nil); err != nil {
					return
				}
				continue
			}
			if cap(buf) < int(length) {
				buf = make([]byte, length)
			} else {
				buf = buf[:length]
			}
			n, err := reader.ReadAt(s.ctx, buf, int64(offset))
			if err != nil && !(errors.Is(err, io.EOF) && n == int(length)) {
				if err := writeSimpleReply(rw, errIO, handle, nil); err != nil {
					return
				}
				continue
			}
			if n < int(length) {
				clear(buf[n:])
			}
			if err := writeSimpleReply(rw, 0, handle, buf); err != nil {
				return
			}

		case cmdFlush:
			if err := writeSimpleReply(rw, 0, handle, nil); err != nil {
				return
			}

		case cmdWrite:
			// Drain write payload before replying EPERM so stream stays framed.
			if length > 0 {
				if _, err := io.CopyN(io.Discard, rw, int64(length)); err != nil {
					return
				}
			}
			if err := writeSimpleReply(rw, errPerm, handle, nil); err != nil {
				return
			}

		case cmdTrim, cmdWriteZeroes:
			if err := writeSimpleReply(rw, errPerm, handle, nil); err != nil {
				return
			}

		default:
			if err := writeSimpleReply(rw, errInval, handle, nil); err != nil {
				return
			}
		}
	}
}

func writeSimpleReply(rw *bufio.ReadWriter, errno uint32, handle uint64, data []byte) error {
	var hdr [16]byte
	binary.BigEndian.PutUint32(hdr[0:4], simpleReplyMagic)
	binary.BigEndian.PutUint32(hdr[4:8], errno)
	binary.BigEndian.PutUint64(hdr[8:16], handle)
	if _, err := rw.Write(hdr[:]); err != nil {
		return err
	}
	if len(data) > 0 {
		if _, err := rw.Write(data); err != nil {
			return err
		}
	}
	return rw.Flush()
}
