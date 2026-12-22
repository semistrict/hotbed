package worker

import (
	"slices"
	"strings"
	"testing"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestCommandEnvMeasurement(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	for _, bench := range []bool{true, false} {
		c := &command{rec: &pb.CommandRecord{Command: &pb.Command{Bench: bench}, Env: []string{"HOTBED_BENCH=0", "OTHER=value"}}}
		var markers []string
		env := e.commandEnv(c)
		if !slices.Contains(env, "OTHER=value") {
			t.Fatal("lost caller environment")
		}
		for _, v := range env {
			if strings.HasPrefix(v, "HOTBED_BENCH=") {
				markers = append(markers, v)
			}
		}
		if (bench && (len(markers) != 1 || markers[0] != "HOTBED_BENCH=1")) || (!bench && len(markers) != 0) {
			t.Errorf("bench=%t: markers %q", bench, markers)
		}
	}
}
