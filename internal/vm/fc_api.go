package vm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// PersistedMemory is the JSON reply from Firecracker's PUT /snapshot/create
// when guest memory is persisted directly by cladefsd's Mappings memory
// backend (mem_file_path omitted).
type PersistedMemory struct {
	Tenant    uint64 `json:"tenant"`
	Cell      uint64 `json:"cell"`
	Version   uint64 `json:"version"`
	Committed uint64 `json:"committed,omitempty"`
	Ephemeral bool   `json:"ephemeral"`
	Error     string `json:"error,omitempty"`
}

// fcAPIError is a structured error returned by Firecracker's HTTP-over-UDS API.
type fcAPIError struct {
	Method       string
	Path         string
	StatusCode   int
	FaultMessage string
	RawBody      string
}

func (e *fcAPIError) Error() string {
	msg := e.FaultMessage
	if msg == "" {
		msg = strings.TrimSpace(e.RawBody)
	}
	if msg == "" {
		return fmt.Sprintf("firecracker %s %s: HTTP %d", e.Method, e.Path, e.StatusCode)
	}
	return fmt.Sprintf("firecracker %s %s: HTTP %d: %s", e.Method, e.Path, e.StatusCode, msg)
}

// fcAPIClient speaks Firecracker's REST API over its Unix domain socket.
type fcAPIClient struct {
	sockPath string
	http     *http.Client
}

func newFCAPIClient(sockPath string) *fcAPIClient {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
		DisableKeepAlives: true,
	}
	return &fcAPIClient{
		sockPath: sockPath,
		http:     &http.Client{Transport: tr},
	}
}

func (c *fcAPIClient) doJSON(ctx context.Context, method, path string, reqBody, respOut any) error {
	var body io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("firecracker %s %s: encode body: %w", method, path, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost"+path, body)
	if err != nil {
		return fmt.Errorf("firecracker %s %s: build request: %w", method, path, err)
	}
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("firecracker %s %s (%s): %w", method, path, c.sockPath, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("firecracker %s %s: read body: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var fault struct {
			FaultMessage string `json:"fault_message"`
		}
		_ = json.Unmarshal(raw, &fault)
		return &fcAPIError{
			Method:       method,
			Path:         path,
			StatusCode:   resp.StatusCode,
			FaultMessage: fault.FaultMessage,
			RawBody:      string(raw),
		}
	}
	if respOut != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, respOut); err != nil {
			return fmt.Errorf("firecracker %s %s: decode body %q: %w", method, path, string(raw), err)
		}
	}
	return nil
}

// WaitReady waits until Firecracker's API socket exists and accepts connections.
func (c *fcAPIClient) WaitReady(ctx context.Context) error {
	for {
		if _, err := os.Stat(c.sockPath); err == nil {
			var d net.Dialer
			dctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
			conn, derr := d.DialContext(dctx, "unix", c.sockPath)
			cancel()
			if derr == nil {
				_ = conn.Close()
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for firecracker API socket %s: %w", c.sockPath, ctx.Err())
		case <-time.After(15 * time.Millisecond):
		}
	}
}

func (c *fcAPIClient) PauseVM(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodPatch, "/vm", map[string]string{"state": "Paused"}, nil)
}

func (c *fcAPIClient) ResumeVM(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodPatch, "/vm", map[string]string{"state": "Resumed"}, nil)
}

// CreateMigrationSnapshot asks a paused Firecracker VM using cladefsd's
// Mappings memory backend to persist its microVM state to snapshotPath and its
// dirty/private guest RAM + DAX window record directly into its memory cell
// with for_migration=true (no guest fsfreeze and no disk cell version).
func (c *fcAPIClient) CreateMigrationSnapshot(ctx context.Context, snapshotPath string) (PersistedMemory, error) {
	req := struct {
		SnapshotType string `json:"snapshot_type"`
		SnapshotPath string `json:"snapshot_path"`
		ForMigration bool   `json:"for_migration"`
	}{
		SnapshotType: "Full",
		SnapshotPath: snapshotPath,
		ForMigration: true,
	}
	var out PersistedMemory
	if err := c.doJSON(ctx, http.MethodPut, "/snapshot/create", req, &out); err != nil {
		return PersistedMemory{}, err
	}
	if out.Error != "" {
		return PersistedMemory{}, fmt.Errorf("firecracker memory backend persist failed: %s", out.Error)
	}
	if out.Cell == 0 {
		return PersistedMemory{}, errors.New("firecracker PUT /snapshot/create returned no persisted memory cell")
	}
	return out, nil
}

func (c *fcAPIClient) ReleaseCladefs(ctx context.Context, deviceID string) error {
	return c.doJSON(ctx, http.MethodPatch, "/cladefs/"+deviceID, map[string]string{"state": "Released"}, nil)
}

func (c *fcAPIClient) ReopenCladefs(ctx context.Context, deviceID string) error {
	return c.doJSON(ctx, http.MethodPatch, "/cladefs/"+deviceID, map[string]string{"state": "Open"}, nil)
}

type fcLoadSnapshotRequest struct {
	SnapshotPath     string              `json:"snapshot_path"`
	MemBackend       fcMemoryBackend     `json:"mem_backend"`
	ResumeVM         bool                `json:"resume_vm"`
	ClockRealtime    bool                `json:"clock_realtime,omitempty"`
	VsockOverride    *fcVsockOverride    `json:"vsock_override,omitempty"`
	NetworkOverrides []fcNetworkOverride `json:"network_overrides,omitempty"`
	CladefsOverrides []fcCladefsOverride `json:"cladefs_overrides,omitempty"`
}

type fcVsockOverride struct {
	UDSPath string `json:"uds_path"`
}

type fcNetworkOverride struct {
	IfaceID     string `json:"iface_id"`
	HostDevName string `json:"host_dev_name"`
}

type fcCladefsOverride struct {
	ID             string           `json:"id"`
	PathOnHost     string           `json:"path_on_host,omitempty"`
	CladefsdSocket string           `json:"cladefsd_socket,omitempty"`
	Stream         *fcCladefsStream `json:"stream,omitempty"`
}

func (c *fcAPIClient) LoadSnapshot(ctx context.Context, req fcLoadSnapshotRequest) error {
	return c.doJSON(ctx, http.MethodPut, "/snapshot/load", req, nil)
}
