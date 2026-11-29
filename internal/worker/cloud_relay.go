package worker

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// DefaultRelayHosts are the cloud providers' API hosts a worker relays the
// controller's calls to: Vultr refuses every request from Cloudflare
// Workers, where the controller runs, so its cloud nodes are managed through
// a worker.
var DefaultRelayHosts = []string{"api.vultr.com"}

const (
	relayTimeout  = 60 * time.Second
	relayMaxBytes = 8 << 20
)

// relayClient makes relayed calls: no cookies, no redirects followed (a
// provider's API answers, it does not send us elsewhere).
var relayClient = &http.Client{
	Timeout: relayTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// RelayCloudRequest makes one of the controller's calls to a cloud
// provider's API from this worker's network.
func (s *Service) RelayCloudRequest(ctx context.Context, req *pb.RelayCloudRequestRequest) (*pb.RelayCloudRequestResponse, error) {
	if !s.isController(ctx) {
		return nil, api.Errorf(api.CodeNotAuthorized, "only the controller relays cloud provider calls through this worker")
	}
	return relayCloudRequest(ctx, s.E.cfg.RelayHosts, req)
}

func relayCloudRequest(ctx context.Context, hosts []string, req *pb.RelayCloudRequestRequest) (*pb.RelayCloudRequestResponse, error) {
	if len(hosts) == 0 {
		hosts = DefaultRelayHosts
	}
	u, err := url.Parse(req.GetUrl())
	if err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "relay URL %q: %v", req.GetUrl(), err)
	}
	// https to the providers' hosts; plain http only to a host named
	// explicitly with its port (a test's fake provider).
	if !slices.Contains(hosts, u.Host) || (u.Scheme != "https" && !(u.Scheme == "http" && u.Port() != "")) {
		return nil, api.Errorf(api.CodeNotAuthorized, "this worker relays only to %v over https, not %s", hosts, u.Redacted())
	}
	switch req.GetMethod() {
	case http.MethodGet, http.MethodPost, http.MethodDelete, http.MethodPatch:
	default:
		return nil, api.Errorf(api.CodeInvalidArgs, "relay method %q: GET, POST, PATCH or DELETE", req.GetMethod())
	}
	ctx, cancel := context.WithTimeout(ctx, relayTimeout)
	defer cancel()
	var body io.Reader
	if len(req.GetBody()) > 0 {
		body = bytes.NewReader(req.GetBody())
	}
	hr, err := http.NewRequestWithContext(ctx, req.GetMethod(), u.String(), body)
	if err != nil {
		return nil, api.Errorf(api.CodeInvalidArgs, "relay request: %v", err)
	}
	for k, v := range req.GetHeaders() {
		hr.Header.Set(k, v)
	}
	hr.Header.Set("User-Agent", "hotbed-worker")
	resp, err := relayClient.Do(hr)
	if err != nil {
		return nil, unanswered(api.Errorf(api.CodeProviderFailed, "%s %s: %v", req.GetMethod(), u.Redacted(), err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, relayMaxBytes+1))
	if err != nil {
		return nil, unanswered(api.Errorf(api.CodeProviderFailed, "%s %s: read the answer: %v", req.GetMethod(), u.Redacted(), err))
	}
	if len(data) > relayMaxBytes {
		return nil, api.Errorf(api.CodeProviderFailed, "%s %s: answered more than %d bytes", req.GetMethod(), u.Redacted(), relayMaxBytes)
	}
	return &pb.RelayCloudRequestResponse{Status: int32(resp.StatusCode), Body: data}, nil
}

// unanswered marks a call the provider may or may not have acted on as
// retryable: the controller then treats an order as unconfirmed, not refused.
func unanswered(e *api.Error) *api.Error {
	e.Retryable = true
	return e
}
