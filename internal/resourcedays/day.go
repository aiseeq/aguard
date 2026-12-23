package resourcedays

import (
	"maps"
	"slices"
	"time"
)

type Row struct {
	Day     string   `json:"day"`
	Host    string   `json:"host"`
	Project string   `json:"project"`
	Part    string   `json:"part"`
	Hours   float64  `json:"hours"`
	CPU     *float64 `json:"cpu_h,omitempty"`
	Proc    *float64 `json:"proc_cpu_h,omitempty"`
	Avg     *float64 `json:"ram_avg_gb,omitempty"`
	Peak    *float64 `json:"ram_peak_gb,omitempty"`
	Read    *float64 `json:"read_gb,omitempty"`
	Write   *float64 `json:"write_gb,omitempty"`
	Disk    *float64 `json:"disk_gb,omitempty"`
}

type baseline struct {
	At       time.Time
	Snapshot Snapshot
}

type Day struct {
	Date  string
	Base  map[string]baseline
	Hosts map[string]*machine
}

func NewDay(date string) *Day {
	return &Day{Date: date, Base: map[string]baseline{}, Hosts: map[string]*machine{"laptop": {}, "pc": {}}}
}

// Sample takes ownership of cur. The daemon's local clock defines both
// boundaries, even when the source machine is in a different time zone.
func (d *Day) Sample(now time.Time, host string, cur Snapshot, resolve Resolve) {
	old := d.Base[host]
	cur.owners(host, old.Snapshot, resolve)
	d.Base[host] = baseline{now, cur}
	if d.Hosts[host] == nil {
		d.Hosts[host] = &machine{}
	}
	dt := now.Sub(old.At)
	if old.At.IsZero() || dt <= 0 || old.Snapshot.Boot != cur.Boot || (dt > 5*time.Minute && old.At.In(now.Location()).Format(time.DateOnly) != d.Date) {
		return
	}
	d.Hosts[host].add(old.Snapshot, cur.withEnded(old.Snapshot, host, resolve), dt)
}

func (d *Day) disk(space map[string]int64) {
	m := d.Hosts["laptop"]
	m.Disk = space
	var sum int64
	for project, n := range space {
		m.total(Owner{Project: project})
		sum += n
	}
	m.Disk["*"] = sum
}

func (d *Day) Rows() []Row {
	var rows []Row
	for _, host := range slices.Sorted(maps.Keys(d.Hosts)) {
		m := d.Hosts[host]
		m.total(Owner{Project: "*"})
		for _, project := range slices.Sorted(maps.Keys(m.Projects)) {
			parts := m.Projects[project]
			for _, part := range slices.Sorted(maps.Keys(parts)) {
				rows = append(rows, m.row(d.Date, host, project, part, parts[part]))
			}
		}
	}
	return rows
}

func (m *machine) row(date, host, project, part string, t *total) Row {
	r := Row{Day: date, Host: host, Project: project, Part: part, Hours: m.Seconds / 3600}
	if m.Seconds > 0 {
		r.CPU = new(float64(t.CPU) / 3.6e9)
		if project == "*" {
			r.Proc = new(float64(m.Proc) / 3.6e9)
		}
	}
	if m.RAMSeconds > 0 && t.RAM {
		r.Avg = new(t.ByteSeconds / m.RAMSeconds / 1e9)
		r.Peak = new(float64(t.Peak) / 1e9)
	}
	if t.IO {
		r.Read = new(float64(t.Read) / 1e9)
		r.Write = new(float64(t.Write) / 1e9)
	}
	if size, ok := m.Disk[project]; ok && part == "" {
		r.Disk = new(float64(size) / 1e9)
	}
	return r
}
