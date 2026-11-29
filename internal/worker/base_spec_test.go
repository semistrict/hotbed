package worker

import (
	"testing"

	"github.com/semistrict/hotbed/internal/statedir"
)

// Workers whose commands run as different host users build the same OS base
// image, and so share project bases, unless they run host-FUSE, whose
// commands run as the host user in a cell mounted on the host.
func TestWorkersShareTheirBaseImageWhateverTheirHostUser(t *testing.T) {
	vm := statedir.WorkerConfig{VM: &statedir.VMConfig{Enabled: true}}
	ubu1, cloud, mac := vm, vm, vm
	ubu1.User, cloud.User, mac.User = "ramon", "hotbed", "ramon"
	k1 := workerBaseSpec(ubu1, 1000, 1000).Key()
	if k2 := workerBaseSpec(cloud, 1001, 1001).Key(); k2 != k1 {
		t.Fatalf("base image keys differ across host users: %s (ramon 1000) vs %s (hotbed 1001)", k1, k2)
	}
	if k3 := workerBaseSpec(mac, 501, 20).Key(); k3 != k1 {
		t.Fatalf("base image keys differ across host users: %s vs %s (ramon 501)", k1, k3)
	}
	fuse := ubu1
	fuse.CladefsFUSE = &statedir.CladefsFUSEConfig{Enabled: true}
	if got := workerBaseSpec(fuse, 1234, 1234); got.User != "ramon" || got.UID != 1234 {
		t.Fatalf("a host-FUSE worker's base spec = %+v, want its host user", got)
	}
}
