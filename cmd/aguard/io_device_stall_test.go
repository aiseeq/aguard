package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/ioroute"
	"github.com/aiseeq/aguard/internal/iowatch"
)

// Seconds reconstructed from ser.json at 19:34:07–10; operation counts are
// synthetic, while the per-second await and maximum inflight are recorded values.
func TestDeviceStallObservedAndRouted(t *testing.T) {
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
			rec.Attach(series, nil, nil)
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
			owners := &ioOwnerFinder{units: map[string]string{"clickhouse.service": "owner"}}
			rc, err := owners.routeCase(&c)
			if err != nil {
				t.Fatal(err)
			}
			router := ioroute.New(cfg.Route())
			acts := router.Route(rc, func(string) bool { return true })
			tickets := 0
			for _, a := range acts {
				if a.Kind == ioroute.Ticket && a.Owner == "owner" {
					tickets++
				}
			}
			if (tickets == 0) != tc.want {
				t.Fatalf("actions = %+v", acts)
			}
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
			if tc.want && (c.DeviceStallAwaitMS != 967 || !strings.Contains(rc.Text, "устройство NVMe стояло (задержка записи до 967 мс)")) {
				t.Fatalf("peak or text: %+v; %s", c, rc.Text)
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

func TestDeviceStallKeepsAttributionAndThreshold(t *testing.T) {
	owners := &ioOwnerFinder{units: map[string]string{"clickhouse.service": "owner"}}
	for _, tc := range []struct {
		name            string
		written, device int64
		wantOwner       bool
	}{
		{"below half", 49, 100, false},
		{"exactly half", 50, 100, true},
		{"odd below half", 50, 101, false},
		{"above half", 51, 100, true},
		{"unknown device", 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := iowatch.Case{DeviceStall: true, DeviceStallAwaitMS: 967, DurMS: 3000,
				Culprits: &iowatch.Culprit{Main: "/system.slice/clickhouse.service", MainWrite: tc.written, DeviceWrite: tc.device}}
			c.End = time.Date(2026, 12, 2, 18, 34, 10, 0, time.UTC)
			c.Start = c.End.Add(-3 * time.Second)
			rc, err := owners.routeCase(&c)
			if err != nil || rc.Class != "clickhouse" || rc.Owner != "owner" || rc.NoTicket == tc.wantOwner {
				t.Fatalf("route %+v, err %v", rc, err)
			}
			cfg := iowatch.Default()
			acts := ioroute.New(cfg.Route()).Route(rc, func(string) bool { return true })
			found := false
			for _, a := range acts {
				if a.Kind == ioroute.Ticket && a.Owner == "owner" {
					found = true
				}
			}
			if found != tc.wantOwner || !strings.Contains(rc.Text, "устройство NVMe стояло (задержка записи до 967 мс)") {
				t.Fatalf("actions %+v, text %s", acts, rc.Text)
			}
			if got := ioroute.Tickets([]ioroute.Case{rc}); (len(got) > 0) != tc.wantOwner {
				t.Fatalf("delayed tickets = %+v", got)
			}
		})
	}
}

func TestDeviceStallCrossKeepsOwnerAndClass(t *testing.T) {
	cfg := iowatch.Default()
	router := ioroute.New(cfg.Route())
	for i, name := range []string{"a", "b"} {
		c := iowatch.Case{DeviceStall: true, DurMS: 3000, Culprits: &iowatch.Culprit{
			Main: "/system.slice/clickhouse.service", MainWrite: 1, DeviceWrite: 100}}
		c.End = time.Date(2026, 12, 2, 18, 34, 10+i, 0, time.UTC)
		owners := &ioOwnerFinder{units: map[string]string{"clickhouse.service": name}}
		rc, err := owners.routeCase(&c)
		if err != nil {
			t.Fatal(err)
		}
		actions := router.Route(rc, func(string) bool { return true })
		for _, a := range actions {
			if a.Kind == ioroute.Ticket {
				t.Fatalf("ticket for suppressed case: %+v", a)
			}
		}
	}
	if got := router.Owners("clickhouse"); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("cross owners = %v", got)
	}
}

func TestDeviceStallAtShutdown(t *testing.T) {
	cfg := iowatch.Default()
	r := iowatch.NewRecorder(cfg)
	r.Attach(iowatch.NewSeries(time.Minute), nil, nil)
	base := time.Date(2026, 12, 2, 18, 34, 7, 0, time.UTC)
	for i := range 8 {
		r.Step(iowatch.Step{At: base.Add(time.Duration(i) * 100 * time.Millisecond), IOFullUS: 100_000, WIOS: 1, WMS: 815, InFlight: 95})
	}
	cases := r.Close()
	if len(cases) != 1 || !cases[0].DeviceStall {
		t.Fatalf("closing current second: %+v", cases)
	}
}
