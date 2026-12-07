package cmdlog

import (
	"errors"
	"fmt"
	"os"

	"google.golang.org/protobuf/encoding/protojson"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func filterPath(path string) string { return path + ".filter" }

// WriteFilter records the filter its run gave the output logged at path, so
// queries read it filtered even after the worker has forgotten the ended
// command. A nil f records none.
func WriteFilter(path string, f *pb.OutputFilter) error {
	if path == "" || f == nil {
		return nil
	}
	b, err := protojson.Marshal(f)
	if err != nil {
		return err
	}
	return os.WriteFile(filterPath(path), append(b, '\n'), 0o644)
}

// ReadFilter is the filter recorded for the output logged at path; nil for
// none.
func ReadFilter(path string) (*pb.OutputFilter, error) {
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(filterPath(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f pb.OutputFilter
	if err := protojson.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", filterPath(path), err)
	}
	return &f, nil
}
