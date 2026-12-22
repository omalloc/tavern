package main

import (
	"context"
	"path/filepath"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/shirou/gopsutil/v4/disk"
)

type ioUtilMsg struct {
	sampler *diskSampler
	values  map[string]float64
}

type diskSampler struct {
	ctx      context.Context
	busy     bool
	util     map[string]float64
	stores   map[string]string
	at       time.Time
	counters map[string]disk.IOCountersStat
}

func (m *dashboard) sampleIO() tea.Cmd {
	sampler, disks := m.sampler, m.disks
	if sampler == nil || sampler.busy || len(disks) == 0 {
		return nil
	}
	sampler.busy = true
	return func() tea.Msg {
		devices := make(map[string]string, len(disks))
		var names []string
		for _, d := range disks {
			if !filepath.IsAbs(d.Path) {
				continue
			}
			if name := sampler.device(d.Path); name != "" {
				devices[d.Path] = name
				names = append(names, name)
			}
		}
		var counters map[string]disk.IOCountersStat
		if len(names) > 0 {
			var err error
			counters, err = disk.IOCountersWithContext(sampler.ctx, names...)
			if err != nil {
				counters = nil
			}
		}
		return ioUtilMsg{sampler, sampler.utilization(time.Now(), devices, counters)}
	}
}

func (s *diskSampler) utilization(now time.Time, devices map[string]string, counters map[string]disk.IOCountersStat) map[string]float64 {
	elapsedMS := float64(now.Sub(s.at)) / float64(time.Millisecond)
	util := make(map[string]float64, len(devices))
	for path, name := range devices {
		prev, had := s.counters[name]
		curr, ok := counters[name]
		if !had || !ok || curr.IoTime < prev.IoTime || elapsedMS <= 0 {
			continue
		}
		util[path] = min(100, 100*float64(curr.IoTime-prev.IoTime)/elapsedMS)
	}
	s.at, s.counters = now, counters
	return util
}
