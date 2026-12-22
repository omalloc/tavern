package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
	qsv1 "github.com/omalloc/tavern/api/defined/v1/qs"
)

func main() {
	endpoint := flag.String("endpoint", "http://localhost:8080/plugin/qs/graph", "Tavern QS event stream URL")
	interval := flag.Duration("interval", time.Second, "Dashboard refresh interval")
	flag.Parse()

	if *interval <= 0 {
		fmt.Fprintln(os.Stderr, "ttop: -interval must be positive")
		os.Exit(2)
	}

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, *endpoint, nil)
	if err != nil || req.URL.Host == "" || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		cancel()
		fmt.Fprintln(os.Stderr, "ttop: -endpoint must be an HTTP or HTTPS URL")
		os.Exit(2)
	}
	req.Header.Set("Accept", "text/event-stream")

	model := &dashboard{
		endpoint: req.URL.Scheme + "://" + req.URL.Host + req.URL.EscapedPath(),
		interval: *interval,
	}
	program := tea.NewProgram(model)
	model.subscribe = subscription(req, program.Send)
	_, err = program.Run()
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ttop:", err)
		os.Exit(1)
	}
}

var _ tea.Model = (*dashboard)(nil)

type dashboard struct {
	endpoint      string
	interval      time.Duration
	width, height int
	subscribe     func(int)

	latest, graph *Graph
	err           error
	rows          []hotURL
	offset        int
	disks         []qsv1.DiskUsage
	diskOffset    int
	source        sourceMsg
	sampler       *diskSampler
}

type refreshMsg struct{}

func (m *dashboard) Init() tea.Cmd {
	return tea.Tick(m.interval, func(time.Time) tea.Msg { return refreshMsg{} })
}

func (m *dashboard) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		diskRows, _ := m.layout()
		switch msg.String() {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "up":
			m.offset--
		case "down":
			m.offset++
		case "pgup":
			m.diskOffset -= diskRows
		case "pgdown":
			m.diskOffset += diskRows
		}
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case sourceMsg:
		m.source = msg
	case *Graph:
		m.latest = msg
		if m.graph == nil || m.err != nil || m.source.local != (m.sampler != nil) {
			m.sampler = nil
			if m.source.local {
				m.sampler = &diskSampler{ctx: m.source.ctx}
			}
			m.refresh()
			cmd = m.sampleIO()
		}
		m.err = nil
	case disconnectedMsg:
		m.err = msg.err
		m.sampler = nil
	case refreshMsg:
		m.refresh()
		cmd = tea.Batch(m.Init(), m.sampleIO())
	case ioUtilMsg:
		msg.sampler.busy = false
		msg.sampler.util = msg.values
	}
	diskRows, hotRows := m.layout()
	m.diskOffset = max(0, min(m.diskOffset, len(m.disks)-diskRows))
	m.offset = max(0, min(m.offset, len(m.rows)-hotRows))
	if m.subscribe != nil && m.height > 0 {
		m.subscribe(hotRows)
	}
	return m, cmd
}

func (m *dashboard) refresh() {
	if m.latest != m.graph {
		m.graph = m.latest
		m.rows = hotURLs(m.graph.HotUrls)
		m.disks = slices.Clone(m.graph.Disks)
		slices.SortStableFunc(m.disks, func(a, b qsv1.DiskUsage) int {
			return cmp.Compare(b.Percent(), a.Percent())
		})
	}
}
