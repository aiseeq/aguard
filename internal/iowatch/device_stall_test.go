package iowatch

import (
	"testing"
	"time"
)

func TestDeviceStallEndIsExclusive(t *testing.T) {
	start := time.Date(2026, 12, 2, 18, 34, 7, 0, time.UTC)
	end := start.Add(time.Second)
	for _, current := range []bool{false, true} {
		s := NewSeries(time.Minute)
		if current {
			s.step(&Step{At: end, WIOS: 1, WMS: 900, InFlight: 8}, 0, time.Second)
		} else {
			s.Add(MachineSecond{At: end, WAwaitMS: 900, InFlightMax: 8})
		}
		marked, peak := deviceStallForCase(s, start, end)
		if marked || peak != 0 {
			t.Fatalf("current=%v: second at end counted: %v %d", current, marked, peak)
		}
		marked, peak = deviceStallForCase(s, start, end.Add(time.Nanosecond))
		if !marked || peak != 900 {
			t.Fatalf("current=%v: overlapping second omitted: %v %d", current, marked, peak)
		}
	}
}
