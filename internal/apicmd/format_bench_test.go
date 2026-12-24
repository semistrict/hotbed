package apicmd

import (
	"strings"
	"testing"
)

func TestFormatBenchmarkShowIncludesNonScalarAndExpectations(t *testing.T) {
	t.Parallel()
	out := formatBenchmarkShow(map[string]any{
		"id":      float64(7),
		"title":   "Profile run",
		"project": "cladefs",
		"cases": []any{
			map[string]any{
				"suite": "wal",
				"name":  "append",
				"metrics": []any{
					map[string]any{
						"name":      "p99",
						"value":     float64(85),
						"unit":      "us",
						"direction": "BENCHMARK_DIRECTION_LOWER_IS_BETTER",
						"expected": map[string]any{
							"passed": false,
							"target": float64(50),
						},
					},
				},
				"counters": []any{
					map[string]any{"name": "page_faults", "value": float64(12), "unit": "count"},
				},
				"histograms": []any{
					map[string]any{"name": "latency", "buckets": []any{map[string]any{"count": float64(5)}}},
				},
				"series": []any{
					map[string]any{"name": "cpu_pct", "points": []any{map[string]any{"x": float64(0), "y": float64(10)}}},
				},
			},
		},
	})
	for _, want := range []string{
		"FAIL",
		"target 50.00",
		"counters: page_faults=12.00 count",
		"histograms: latency (1 buckets)",
		"series: cpu_pct (1 pts)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("formatBenchmarkShow missing %q:\n%s", want, out)
		}
	}
}

func TestFormatBenchmarkCompareEscapesMarkdownCells(t *testing.T) {
	t.Parallel()
	out := formatBenchmarkCompare(map[string]any{
		"baseline":  map[string]any{"id": float64(1), "slug": "base"},
		"candidate": map[string]any{"id": float64(2), "slug": "cand"},
		"rows": []any{
			map[string]any{
				"suite":          "a|b",
				"caseName":       "line1\nline2",
				"metric":         "m|1",
				"unit":           "ops/s",
				"baselineValue":  float64(10),
				"candidateValue": float64(20),
				"deltaPct":       float64(100),
				"speedup":        float64(2),
				"verdict":        "BENCHMARK_COMPARE_VERDICT_IMPROVED",
			},
		},
	})
	if !strings.Contains(out, `| a\|b | line1 line2 | m\|1 |`) {
		t.Fatalf("expected escaped markdown table cells, got:\n%s", out)
	}
}
