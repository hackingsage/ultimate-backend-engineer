package main

import (
	"testing"
	"time"
)

func TestPercentile(t *testing.T) {
	var d []time.Duration
	if got := percentile(d, 50); got != 0 {
		t.Errorf("empty: %v", got)
	}
	for i := range 100 {
		d = append(d, time.Duration(i+1))
	}
	for p, want := range map[float64]time.Duration{50: 50, 99: 99, 100: 100, 0.1: 1} {
		if got := percentile(d, p); got != want {
			t.Errorf("p%v: got %v, want %v", p, got, want)
		}
	}
}
