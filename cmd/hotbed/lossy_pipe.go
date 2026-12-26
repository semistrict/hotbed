package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/apicmd"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/kept"
)

// refuseLossyPipes refuses, before anything is asked of the controller, a
// command whose script drops output for good, its errors with it: what shows
// why a rare failure failed is then nowhere (board 20007). It says what to run
// instead, which keeps all of it and changes nothing else.
func refuseLossyPipes(args []string) error {
	lossy, keeping := kept.LossyPipes(args)
	if len(lossy) == 0 {
		return nil
	}
	var drops, keeps strings.Builder
	for _, l := range lossy {
		fmt.Fprintf(&drops, "\n    %s drops the rest of: %s", l.Filter, l.Pipe)
	}
	for _, l := range keeping {
		keeps.WriteString("\n    ")
		if l.Number > 0 {
			fmt.Fprintf(&keeps, "line %d: ", l.Number)
		}
		keeps.WriteString(l.Text)
	}
	return api.Errorf(api.CodePipeDropsOutput, "its script drops output for good, errors too:%s", drops.String()).
		WithSuggestion(fmt.Sprintf("keep all of it, to read with hotbed output ID --kept N, whatever the filter shows, with this in the script instead:%s\n"+
			"  or pass --allow-lossy-pipe if no one will want the rest", keeps.String()))
}

// ScheduleKeepsOutput refuses a scheduled command whose script drops output
// for good: no one is there to see its rare failure, or to run it again.
func (cliHooks) ScheduleKeepsOutput(_ context.Context, _ *apicmd.Call, req *pb.PutScheduleRequest) error {
	if req.AllowLossyPipe {
		return nil
	}
	return refuseLossyPipes(req.GetSchedule().GetCommand().GetArgs())
}
