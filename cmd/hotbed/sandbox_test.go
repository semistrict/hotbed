package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSandboxCommand(t *testing.T) {
	key, id := strings.Repeat("d", 64), strings.Repeat("e", 32)
	where := newTestHere(t, map[string]string{"HOTBED_SANDBOX_KEY": key, "HOTBED_TOKEN": "never-send"})
	for _, op := range []string{"create", "renew", "inspect", "exec", "migrate", "stop"} {
		t.Run(op, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/sandboxes/"+id+"/"+op || r.Header.Get("X-Sandbox-Key") != key || r.Header.Get("Authorization") != "" {
					t.Error("unexpected route or credentials")
				}
				if (r.Method == "GET") != (op == "inspect") {
					t.Error(r.Method)
				}
				body, _ := io.ReadAll(r.Body)
				if op != "stop" && op != "inspect" && string(body) != `{"stdin":"secret"}` {
					t.Error("missing input")
				}
				if op == "exec" {
					io.WriteString(w, `{"stdout":"one","stderr":"two","exitCode":7}`)
					return
				}
				if op == "stop" {
					w.WriteHeader(204)
					return
				}
				io.WriteString(w, `{"state":"running"}`)
			}))
			defer srv.Close()
			var out, stderr bytes.Buffer
			d := deps{here: where.here(), controller: func() (string, error) { return srv.URL, nil }, http: srv.Client(), stdin: strings.NewReader(`{"stdin":"secret"}`), stdout: &out, stderr: &stderr}
			code := run(t.Context(), []string{"sandbox", op, id}, d)
			if op == "exec" {
				if code != 7 || out.String() != "one" || stderr.String() != "two" {
					t.Fatalf("exec: %d %q %q", code, out.String(), stderr.String())
				}
			} else if code != 0 || stderr.Len() != 0 || strings.Contains(out.String(), "secret") {
				t.Fatalf("%d %q %q", code, out.String(), stderr.String())
			}
		})
	}
}
