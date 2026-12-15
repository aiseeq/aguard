package main

import (
	"time"

	"github.com/aiseeq/aguard/internal/iowatch"
)

// routeCaseCandidates contains only cases whose persisted route decision is still open.
// Indices stay valid until the cases backing array is replaced; appends are indexed from
// the previous length, and a replacement (load/merge) rebuilds from the persisted flags.
type routeCaseCandidates struct {
	base         *iowatch.Case
	indexed      int
	initialized  bool
	dayAlertMin  time.Duration
	dayStartHour int
	dayEndHour   int
	users        []int
	machines     []int
}

func (p *routeCaseCandidates) sync(s *ioService) {
	var base *iowatch.Case
	if len(s.cases) != 0 {
		base = &s.cases[0]
	}
	dayAlertMin := s.cfg.DayAlertMin.D()
	rebuild := !p.initialized || p.base != base || len(s.cases) < p.indexed ||
		p.dayAlertMin != dayAlertMin || p.dayStartHour != s.cfg.DayStartHour || p.dayEndHour != s.cfg.DayEndHour
	if rebuild {
		p.users = p.users[:0]
		p.machines = p.machines[:0]
		p.indexed = 0
		p.base = base
		p.dayAlertMin = dayAlertMin
		p.dayStartHour = s.cfg.DayStartHour
		p.dayEndHour = s.cfg.DayEndHour
		p.initialized = true
	}
	for i := p.indexed; i < len(s.cases); i++ {
		c := &s.cases[i]
		if c.UserFreeze != nil {
			if !c.UserFreeze.Routed {
				p.users = append(p.users, i)
			}
		} else if !c.AlertRouted && s.dayAlertable(c, s.cfg) {
			p.machines = append(p.machines, i)
		}
	}
	p.indexed = len(s.cases)
}

func (p *routeCaseCandidates) usersForPass(s *ioService) []int {
	p.sync(s)
	return p.users
}

func (p *routeCaseCandidates) machinesForPass(s *ioService) []int {
	p.sync(s)
	return p.machines
}
