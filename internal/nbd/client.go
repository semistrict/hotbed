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
	"sync"
	"sync/atomic"
)

// Client is a minimal read-only NBD client speaking fixed newstyle NBD_OPT_GO
// over a Unix domain socket (used for integration tests and self-checks).
type Client struct {
	conn       net.Conn
	rw         *bufio.ReadWriter
	size       int64
	readOnly   bool
	nextHandle atomic.Uint64
	mu         sync.Mutex
}

// DialUnix connects to an NBD Unix socket and negotiates exportName via NBD_OPT_GO.
func DialUnix(ctx context.Context, sockPath, exportName string) (*Client, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return nil, err
	}
	c, err := negotiateClient(conn, exportName)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return c, nil
}

func negotiateClient(conn net.Conn, exportName string) (*Client, error) {
	rw := bufio.NewReadWriter(bufio.NewReaderSize(conn, 64<<10), bufio.NewWriterSize(conn, 64<<10))
	var greet [18]byte
	if _, err := io.ReadFull(rw, greet[:]); err != nil {
		return nil, fmt.Errorf("nbd client: read greeting: %w", err)
	}
	if binary.BigEndian.Uint64(greet[0:8]) != nbdMagic || binary.BigEndian.Uint64(greet[8:16]) != ihaveOptMagic {
		return nil, errors.New("nbd client: invalid server greeting magic")
	}
	srvFlags := binary.BigEndian.Uint16(greet[16:18])
	if srvFlags&flagFixedNewstyle == 0 {
		return nil, errors.New("nbd client: server does not support fixed newstyle")
	}

	var cFlags [4]byte
	binary.BigEndian.PutUint32(cFlags[:], uint32(flagFixedNewstyle|flagNoZeroes))
	if _, err := rw.Write(cFlags[:]); err != nil {
		return nil, err
	}

	// Send NBD_OPT_GO with exportName and 0 info requests.
	optPayload := make([]byte, 4+len(exportName)+2)
	binary.BigEndian.PutUint32(optPayload[0:4], uint32(len(exportName)))
	copy(optPayload[4:4+len(exportName)], exportName)
	binary.BigEndian.PutUint16(optPayload[4+len(exportName):], 0)

	var optHdr [16]byte
	binary.BigEndian.PutUint64(optHdr[0:8], ihaveOptMagic)
	binary.BigEndian.PutUint32(optHdr[8:12], optGo)
	binary.BigEndian.PutUint32(optHdr[12:16], uint32(len(optPayload)))
	if _, err := rw.Write(optHdr[:]); err != nil {
		return nil, err
	}
	if _, err := rw.Write(optPayload); err != nil {
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		return nil, err
	}

	var size int64 = -1
	var readOnly bool
	for {
		var repHdr [20]byte
		if _, err := io.ReadFull(rw, repHdr[:]); err != nil {
			return nil, fmt.Errorf("nbd client: read opt reply: %w", err)
		}
		if binary.BigEndian.Uint64(repHdr[0:8]) != optReplyMagic {
			return nil, errors.New("nbd client: invalid opt reply magic")
		}
		repType := binary.BigEndian.Uint32(repHdr[12:16])
		repLen := binary.BigEndian.Uint32(repHdr[16:20])
		var payload []byte
		if repLen > 0 {
			payload = make([]byte, repLen)
			if _, err := io.ReadFull(rw, payload); err != nil {
				return nil, err
			}
		}
		if repType&(1<<31) != 0 {
			return nil, fmt.Errorf("nbd client: NBD_OPT_GO failed (reply=%#x)", repType)
		}
		if repType == repInfo && len(payload) >= 2 {
			infoType := binary.BigEndian.Uint16(payload[0:2])
			if infoType == infoExport && len(payload) >= 12 {
				size = int64(binary.BigEndian.Uint64(payload[2:10]))
				txFlags := binary.BigEndian.Uint16(payload[10:12])
				readOnly = txFlags&txFlagReadOnly != 0
			}
			continue
		}
		if repType == repAck {
			break
		}
	}
	if size < 0 {
		return nil, errors.New("nbd client: server sent no NBD_INFO_EXPORT")
	}
	return &Client{conn: conn, rw: rw, size: size, readOnly: readOnly}, nil
}

func (c *Client) Size() int64    { return c.size }
func (c *Client) ReadOnly() bool { return c.readOnly }

func (c *Client) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("nbd client: negative offset")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	handle := c.nextHandle.Add(1)
	var req [28]byte
	binary.BigEndian.PutUint32(req[0:4], requestMagic)
	binary.BigEndian.PutUint16(req[6:8], cmdRead)
	binary.BigEndian.PutUint64(req[8:16], handle)
	binary.BigEndian.PutUint64(req[16:24], uint64(off))
	binary.BigEndian.PutUint32(req[24:28], uint32(len(p)))
	if _, err := c.rw.Write(req[:]); err != nil {
		return 0, err
	}
	if err := c.rw.Flush(); err != nil {
		return 0, err
	}
	var rep [16]byte
	if _, err := io.ReadFull(c.rw, rep[:]); err != nil {
		return 0, err
	}
	if binary.BigEndian.Uint32(rep[0:4]) != simpleReplyMagic {
		return 0, errors.New("nbd client: invalid reply magic")
	}
	errno := binary.BigEndian.Uint32(rep[4:8])
	if errno != 0 {
		return 0, fmt.Errorf("nbd client: read error %d", errno)
	}
	if _, err := io.ReadFull(c.rw, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// WriteAt sends NBD_CMD_WRITE (used in tests to verify the server refuses
// writes with NBD_EPERM and keeps framing intact).
func (c *Client) WriteAt(p []byte, off int64) (uint32, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	handle := c.nextHandle.Add(1)
	var req [28]byte
	binary.BigEndian.PutUint32(req[0:4], requestMagic)
	binary.BigEndian.PutUint16(req[6:8], cmdWrite)
	binary.BigEndian.PutUint64(req[8:16], handle)
	binary.BigEndian.PutUint64(req[16:24], uint64(off))
	binary.BigEndian.PutUint32(req[24:28], uint32(len(p)))
	if _, err := c.rw.Write(req[:]); err != nil {
		return 0, err
	}
	if len(p) > 0 {
		if _, err := c.rw.Write(p); err != nil {
			return 0, err
		}
	}
	if err := c.rw.Flush(); err != nil {
		return 0, err
	}
	var rep [16]byte
	if _, err := io.ReadFull(c.rw, rep[:]); err != nil {
		return 0, err
	}
	if binary.BigEndian.Uint32(rep[0:4]) != simpleReplyMagic {
		return 0, errors.New("nbd client: invalid reply magic")
	}
	return binary.BigEndian.Uint32(rep[4:8]), nil
}

func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var req [28]byte
	binary.BigEndian.PutUint32(req[0:4], requestMagic)
	binary.BigEndian.PutUint16(req[6:8], cmdDisc)
	binary.BigEndian.PutUint64(req[8:16], c.nextHandle.Add(1))
	_, _ = c.rw.Write(req[:])
	_ = c.rw.Flush()
	return c.conn.Close()
}

// FileReader adapts an immutable local regular file as a BlockReader.
type FileReader struct {
	f    *os.File
	size int64
}

// OpenFileReader opens path read-only as a BlockReader.
func OpenFileReader(path string) (*FileReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &FileReader{f: f, size: fi.Size()}, nil
}

func (r *FileReader) Size() int64 { return r.size }
func (r *FileReader) ReadAt(_ context.Context, p []byte, off int64) (int, error) {
	return r.f.ReadAt(p, off)
}
func (r *FileReader) Close() error { return r.f.Close() }
