package router

import (
	"slices"
	"testing"
)

func TestPickLeastLoaded(t *testing.T) {
	addrs := []string{"a", "b", "c"}
	tests := []struct {
		name  string
		loads map[string]int
		start int
		want  int
	}{
		{name: "all idle picks start", start: 0, want: 0},
		{name: "all idle rotates", start: 2, want: 2},
		{name: "start wraps", start: 4, want: 1},
		{name: "least loaded wins", loads: map[string]int{"a": 2, "b": 1, "c": 3}, want: 1},
		{name: "tie after start", loads: map[string]int{"a": 0, "b": 1, "c": 0}, start: 1, want: 2},
		{name: "tie wraps around", loads: map[string]int{"a": 0, "b": 1, "c": 1}, start: 1, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := pickLeastLoaded(addrs, func(a string) int { return tt.loads[a] }, tt.start)
			if got != tt.want {
				t.Fatalf("got %d, want %d", got, tt.want)
			}
		})
	}
}

func TestBalancerRoundRobinsWhenIdle(t *testing.T) {
	b := NewBalancer()
	addrs := []string{"a", "b", "c"}
	got := make([]string, 0, 6)
	for range 6 {
		addr, release := b.Acquire("pool", addrs)
		got = append(got, addr)
		release()
	}
	if want := []string{"a", "b", "c", "a", "b", "c"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestBalancerPrefersFewestInFlight(t *testing.T) {
	b := NewBalancer()
	addrs := []string{"a", "b"}
	first, releaseFirst := b.Acquire("pool", addrs)
	second, releaseSecond := b.Acquire("pool", addrs)
	if first == second {
		t.Fatalf("both requests went to %s", first)
	}
	releaseSecond()
	releaseSecond()
	third, releaseThird := b.Acquire("pool", addrs)
	if third != second {
		t.Fatalf("got %s, want the idle endpoint %s", third, second)
	}
	if n := b.InFlight(first); n != 1 {
		t.Fatalf("in flight to %s = %d, want 1", first, n)
	}
	releaseFirst()
	releaseThird()
	if n := b.InFlight(first) + b.InFlight(second); n != 0 {
		t.Fatalf("in flight after release = %d, want 0", n)
	}
}
