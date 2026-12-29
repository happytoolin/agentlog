package prices

import (
	"math"
	"testing"
)

// The price of a call depends on its day, the length of its context, the service tier and how
// long its cache is kept. What a list leaves out is priced as input, never as free.
func TestCost(t *testing.T) {
	parse := func(input string) map[string]Price {
		p, err := Parse([]byte(`{"m-1":{"litellm_provider":"openai","mode":"chat","input_cost_per_token":`+input+`,"output_cost_per_token":0.00001,
			"cache_read_input_token_cost":0.0000001,"cache_creation_input_token_cost":0.0000025,"cache_creation_input_token_cost_above_1hr":0.000004,
			"input_cost_per_token_above_200k_tokens":0.000008,"input_cost_per_token_priority":0.00002},
			"azure/m-1":{"litellm_provider":"azure","mode":"chat","input_cost_per_token":9,"output_cost_per_token":9}}`),
			[]byte(`{"openai":{"models":{"m-1":{"cost":{"input":7,"output":7}},"m-2":{"cost":{"input":3,"output":5}}}}}`))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	h := &History{Models: map[string][]Entry{}}
	h.Add("2026-01-01", parse("0.000002"))
	h.Add("2026-02-01", parse("0.000002"))
	if n := h.Add("2026-03-01", parse("0.000001")); n != 1 || len(h.Models["m-1"]) != 2 {
		t.Fatalf("%d changes: %v", n, h.Models)
	}
	const m = 1_000_000
	for i, x := range []struct {
		model, day  string
		call        Call
		cost, saved float64
	}{
		{"openai/M-1-20260101", "2025-06-01", Call{Input: m / 10, Output: m}, 10.2, 0},
		{"m-1", "2026-02-28", Call{Input: m / 10}, 0.2, 0},
		{"m-1", "2026-03-01", Call{Input: m / 10}, 0.1, 0},
		{"m-1", "2026-02-01", Call{Input: m / 10, Written: m / 10, Written1: m / 20}, 0.325, -0.125},
		{"m-1", "2026-02-01", Call{Cached: m / 10}, 0.01, 0.19},
		{"m-1", "2026-02-01", Call{Input: m / 10, Priority: true}, 2, 0},
		{"m-1", "2026-02-01", Call{Input: m}, 8, 0},
		{"m-2", "2026-02-01", Call{Cached: m}, 3, 0},
	} {
		cost, saved := h.At(x.model, x.day).Cost(x.call)
		if math.Abs(cost-x.cost) > 1e-9 || math.Abs(saved-x.saved) > 1e-9 {
			t.Errorf("%d: cost %v, saved %v", i, cost, saved)
		}
	}
	if h.At("m-3", "2026-02-01") != nil {
		t.Error("a price for a model that has none")
	}
	if h, err := Load(t.TempDir()); err != nil || h.At("claude-opus-5-6", h.Through) == nil {
		t.Errorf("the prices that come with the program: %v", err)
	}
}
