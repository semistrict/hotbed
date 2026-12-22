package worker

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// A worker relays the controller's provider calls only to the providers'
// hosts: over https, or plain http to a host named with its port.
func TestRelayCloudRequestOnlyToProviderHosts(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" || r.Method != http.MethodPost {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")

	res, err := relayCloudRequest(t.Context(), []string{host}, &pb.RelayCloudRequestRequest{
		Method: http.MethodPost, Url: srv.URL + "/v2/bare-metals", Headers: map[string]string{"Authorization": "Bearer k"}, Body: []byte("{}"),
	})
	if err != nil || res.Status != http.StatusAccepted || string(res.Body) != `{"ok":true}` {
		t.Fatalf("relay to an allowed host = %+v, %v; want 202 {\"ok\":true}", res, err)
	}

	for _, tc := range []struct {
		hosts       []string
		url, method string
		code        api.Code
	}{
		{nil, srv.URL + "/v2/regions", http.MethodGet, api.CodeNotAuthorized},                                 // default hosts: api.vultr.com only
		{[]string{"api.vultr.com"}, "http://api.vultr.com/v2/regions", http.MethodGet, api.CodeNotAuthorized}, // plain http to a provider
		{[]string{host}, srv.URL + "/v2/regions", http.MethodPut, api.CodeInvalidArgs},
	} {
		_, err := relayCloudRequest(t.Context(), tc.hosts, &pb.RelayCloudRequestRequest{Method: tc.method, Url: tc.url})
		var ae *api.Error
		if !errors.As(err, &ae) || ae.Code != tc.code {
			t.Errorf("relay %s %s with hosts %v = %v, want %s", tc.method, tc.url, tc.hosts, err, tc.code)
		}
	}
}
