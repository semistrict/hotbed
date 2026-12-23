package fake

import "testing"

func TestSystemResourcesDefaultsToLinux(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		sys  *System
		want string
	}{
		{name: "NewSystem", sys: NewSystem(), want: "linux"},
		{name: "zero OS", sys: &System{Arch: "amd64"}, want: "linux"},
		{name: "explicit darwin", sys: &System{OS: "darwin", Arch: "arm64"}, want: "darwin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := tc.sys.Resources()
			if err != nil {
				t.Fatalf("Resources(): %v", err)
			}
			if res.GetOs() != tc.want {
				t.Fatalf("Resources().Os = %q, want %q", res.GetOs(), tc.want)
			}
		})
	}
}
