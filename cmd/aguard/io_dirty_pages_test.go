package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
)

func TestIOReportDirtyPageGauges(t *testing.T) {
	unowned := int64(4 << 20)
	c := iowatch.Case{Culprits: &iowatch.Culprit{From: time.Unix(1800000000, 0), DeviceWrite: 30 << 20, KernelWrite: 20 << 20,
		UnownedDirtyWriteback: &unowned, CgroupPagesSkipped: 2, CgroupDirtyPages: []iowatch.Ranked{{Name: "alpha.service", Value: 10 << 20}}, CgroupWriteback: []iowatch.Ranked{{Name: "beta.service", Value: 6 << 20}}}}
	var b bytes.Buffer
	writeIOCase(&b, &c, 5)
	for _, text := range []string{"фон ядра 20 МБ", "dirty + writeback вне листьев в начале окна: 4 МБ (пропущено листьев: 2; оценка: замеры в разное время)", "грязные страницы cgroup в начале окна: alpha.service 10 МБ", "writeback cgroup: пик за окно: beta.service 6 МБ"} {
		if !strings.Contains(b.String(), text) {
			t.Errorf("missing %q in %s", text, b.String())
		}
	}
}
