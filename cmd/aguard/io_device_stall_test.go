package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
)

// Seconds reconstructed from ser.json at 19:34:07–10; operation counts are
// synthetic, while the per-second await and maximum inflight are recorded values.
func TestDeviceStallObserved(t *testing.T) {
	for _, tc := range []struct {
		name    string
		seconds [][2]int64
		want    bool
	}{
		{"trace9", [][2]int64{{815, 95}, {967, 59}, {252, 530}, {312, 876}}, true},
		{"fast busy device", [][2]int64{{21, 252}, {13, 255}, {3, 83}, {7, 124}}, false},
		{"slow without queue", [][2]int64{{815, 7}, {967, 1}, {252, 5}, {312, 0}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := iowatch.Default()
			cfg.QuietBytes = 0
			series := iowatch.NewSeries(time.Minute)
			rec := iowatch.NewRecorder(cfg)
			rec.Attach(series, nil)
			base := time.Date(2026, 12, 2, 18, 34, 7, 0, time.UTC)
			for second, sample := range tc.seconds {
				for step := range 10 {
					at := base.Add(time.Duration(second)*time.Second + time.Duration(step)*100*time.Millisecond)
					rec.Step(iowatch.Step{At: at, IOFullUS: 100_000, WIOS: 1, WMS: sample[0], InFlight: sample[1]})
				}
			}
			rec.Step(iowatch.Step{At: base.Add(5 * time.Second)})
			cases := rec.Close()
			if len(cases) != 1 || cases[0].DeviceStall != tc.want {
				t.Fatalf("cases = %+v; want device stall %v", cases, tc.want)
			}
			c := cases[0]
			c.Culprits = &iowatch.Culprit{Main: "/system.slice/clickhouse.service", DeviceWrite: 100}
			data, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			var decoded iowatch.Case
			if err := json.Unmarshal(data, &decoded); err != nil || decoded.DeviceStall != tc.want {
				t.Fatalf("round trip %s: %v", data, err)
			}
			if strings.Contains(ioCaseLine(&c), "остановка устройства") != tc.want {
				t.Fatal(ioCaseLine(&c))
			}
			if tc.want && c.DeviceStallAwaitMS != 967 {
				t.Fatalf("peak: %+v", c)
			}
		})
	}
	var old iowatch.Case
	if err := json.Unmarshal([]byte(`{"dur_ms":1000}`), &old); err != nil || old.DeviceStall {
		t.Fatalf("old case: %+v, %v", old, err)
	}
	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
	sum := iowatch.Summarize([]iowatch.Case{{Start: now, DeviceStall: true}, {Start: now}}, now, now.Add(time.Hour), 0)
	var output bytes.Buffer
	writeIOReport(&output, &sum)
	if !strings.Contains(output.String(), "остановка устройства: 1 из 2") {
		t.Fatal(output.String())
	}
}

func TestDeviceStallAtShutdown(t *testing.T) {
	cfg := iowatch.Default()
	r := iowatch.NewRecorder(cfg)
	r.Attach(iowatch.NewSeries(time.Minute), nil)
	base := time.Date(2026, 12, 2, 18, 34, 7, 0, time.UTC)
	for i := range 8 {
		r.Step(iowatch.Step{At: base.Add(time.Duration(i) * 100 * time.Millisecond), IOFullUS: 100_000, WIOS: 1, WMS: 815, InFlight: 95})
	}
	cases := r.Close()
	if len(cases) != 1 || !cases[0].DeviceStall {
		t.Fatalf("closing current second: %+v", cases)
	}
}
