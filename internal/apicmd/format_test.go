package apicmd

import "testing"

// signal reads each unit an admission signal has as a person reads it.
func TestSignalFormat(t *testing.T) {
	f := formatFuncs["signal"].(func(any) string)
	for _, tc := range []struct {
		sig  map[string]any
		want string
	}{
		{map[string]any{"value": 72.0, "limit": 60.0, "resume": 30.0, "unit": "%"}, "72% (holds at 60%, resumes under 30%)"},
		{map[string]any{"value": float64(3 << 30), "limit": float64(5 << 30), "floor": true, "unit": "bytes"}, "3.0 GiB (holds under 5.0 GiB)"},
		{map[string]any{"value": 90.0, "limit": 180.0, "unit": "s"}, "1m30s (holds at 3m0s)"},
	} {
		if got := f(tc.sig); got != tc.want {
			t.Errorf("signal(%v) = %q, want %q", tc.sig, got, tc.want)
		}
	}
}

// bytes reads a byte count as a person does, whatever JSON gave it as.
func TestBytesFormat(t *testing.T) {
	f := formatFuncs["bytes"].(func(any) string)
	for _, tc := range []struct {
		v    any
		want string
	}{
		{float64(1073741848), "1.0 GiB"},
		{"5242880", "5.0 MiB"},
		{float64(4096), "4.0 KiB"},
		{float64(17), "17 B"},
		{nil, "<nil>"},
	} {
		if got := f(tc.v); got != tc.want {
			t.Errorf("bytes(%v) = %q, want %q", tc.v, got, tc.want)
		}
	}
}
