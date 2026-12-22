package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	qsv1 "github.com/omalloc/tavern/api/defined/v1/qs"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/stretchr/testify/require"
)

func TestWatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ": heartbeat\n\ndata: invalid\n\ndata: {}\n\n")
		fmt.Fprintf(w, "data: {\"data\":{\"rps\":1.5},\"disks\":[{\"path\":\"/cache\",\"used\":2,\"total\":5}],\"hot_urls\":[\"%s@@12:00@@2\"],\"started_at\":123}\n\n", strings.Repeat("a", 65536))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	require.NoError(t, err)

	var messages []tea.Msg
	watch(req, func(msg tea.Msg) {
		messages = append(messages, msg)
		cancel()
	})
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Len(t, messages, 1)
	require.IsType(t, &Graph{}, messages[0])
	graph := messages[0].(*Graph)
	require.Equal(t, 1.5, graph.Data["rps"])
	require.Equal(t, []qsv1.DiskUsage{{Path: "/cache", Used: 2, Total: 5}}, graph.Disks)
	require.EqualValues(t, 123, graph.StartedAt)
	require.Len(t, graph.HotUrls, 1)
}

func TestDashboardRefresh(t *testing.T) {
	m := &dashboard{interval: time.Second}
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	require.Contains(t, m.View().Content, "Connecting")
	first := &Graph{Data: map[string]float64{"rps": 123.4, "disk_usage": 3, "disk_total": 4}}
	m.Update(first)
	view := m.View()
	require.True(t, view.AltScreen)
	require.Contains(t, view.Content, "Connected")
	require.Contains(t, view.Content, "123.4")
	require.Contains(t, view.Content, "75%")
	require.NotContains(t, view.Content, "1970")

	m.Update(&Graph{Data: map[string]float64{"rps": 456.7}})
	require.Same(t, first, m.graph)
	_, tick := m.Update(refreshMsg{})
	require.NotNil(t, tick)
	require.Contains(t, m.View().Content, "456.7")

	m.Update(disconnectedMsg{io.EOF})
	require.Contains(t, m.View().Content, "Disconnected")
	m.Update(first)
	require.Contains(t, m.View().Content, "Connected")
	require.Same(t, first, m.graph)
}

func TestDashboardResizeAndKeys(t *testing.T) {
	m := &dashboard{}
	m.Update(tea.WindowSizeMsg{Width: 44, Height: 13})
	m.Update(&Graph{HotUrls: []string{
		"invalid", "/a@@b\n\x1b[31m@@2026-03-01 01:02:03@@12",
		"/缓存/" + strings.Repeat("长", 50) + "@@2026-03-01 01:02:04@@1",
	}})
	require.Len(t, m.rows, 2)
	require.Contains(t, m.View().Content, "/a@@b")
	require.NotContains(t, m.View().Content, "\x1b[31m")
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	content := m.View().Content
	require.Contains(t, content, "/缓存/")
	lines := strings.Split(content, "\n")
	require.Len(t, lines, m.height)
	for _, line := range lines {
		require.LessOrEqual(t, ansi.StringWidth(line), m.width)
	}

	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	require.Zero(t, m.offset)
	require.Contains(t, m.View().Content, "2026-03-01 01:02:03")
	for _, key := range []tea.KeyPressMsg{{Code: 'q'}, {Code: 'c', Mod: tea.ModCtrl}} {
		_, cmd := m.Update(key)
		require.NotNil(t, cmd)
		require.IsType(t, tea.QuitMsg{}, cmd())
	}
}

func TestDashboardPanels(t *testing.T) {
	m := &dashboard{interval: time.Second, endpoint: "http://localhost:8080/plugin/qs/graph"}
	m.Update(&Graph{
		StartedAt: time.Now().Add(-time.Hour).UnixMilli(),
		Data: map[string]float64{
			"rps": 21.4, "total": 816465, "cpu_percent": 2,
			"mem_usage": 49, "mem_total": 210, "disk_usage": 902, "disk_total": 2000,
		},
		HotUrls: []string{"/" + strings.Repeat("缓存", 100) + "@@2026-12-22 14:58:19@@10056"},
	})

	for _, size := range []tea.WindowSizeMsg{
		{Width: 223, Height: 63}, {Width: 80, Height: 24}, {Width: 64, Height: 15},
		{Width: 63, Height: 15}, {Width: 40, Height: 13},
	} {
		m.Update(size)
		content := ansi.Strip(m.View().Content)
		lines := strings.Split(content, "\n")
		require.Len(t, lines, size.Height)
		for i, line := range lines {
			require.Equal(t, size.Width, ansi.StringWidth(line), "size %v line %d: %s", size, i, line)
		}
		require.Contains(t, lines[0], "Tavern")
		require.Contains(t, lines[1], "Connected")
		require.Contains(t, content, "…  ReqCount=10056")
		require.Contains(t, content, "45% | 902 B / 2.0 kB")
		if size.Width >= 64 {
			require.Contains(t, lines[3], "Requests")
			require.Contains(t, lines[3], "CPU Usage")
			require.Contains(t, lines[6], "Memory Usage")
			require.Contains(t, lines[9], "Disk Usage")
			require.Contains(t, lines[12], "Hot URLs")
		}
	}
}

func TestCPULoads(t *testing.T) {
	data := map[string]float64{"cpu_percent": 57}
	require.Equal(t, "57%", strings.TrimSpace(ansi.Strip(cpuGauge(data, 30))))
	data["load1"], data["load5"], data["load15"] = 0, 1.25, 3.75
	for _, width := range []int{30, 76} {
		require.Equal(t, "57% (0.00/1.25/3.75)", strings.TrimSpace(ansi.Strip(cpuGauge(data, width))))
	}
}

func TestHotURLsFollowWindow(t *testing.T) {
	requests := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Query().Get("hot_limit")
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	sources := make(chan sourceMsg, 3)
	m := &dashboard{subscribe: subscription(req, func(msg tea.Msg) {
		if source, ok := msg.(sourceMsg); ok {
			sources <- source
		}
	})}
	graph := &Graph{}
	for i := range 60 {
		graph.HotUrls = append(graph.HotUrls, fmt.Sprintf("/%d@@12:00@@1", i))
	}
	m.Update(graph)
	for _, step := range []struct{ height, rows, limit int }{
		{24, 10, 20}, {18, 4, 0}, {44, 30, 60},
	} {
		m.Update(tea.WindowSizeMsg{Width: 120, Height: step.height})
		require.Equal(t, step.rows, strings.Count(m.View().Content, "ReqCount="))
		if step.limit != 0 {
			select {
			case limit := <-requests:
				require.Equal(t, fmt.Sprint(step.limit), limit)
				require.NotEmpty(t, sources)
				require.True(t, (<-sources).local)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
}

func TestDiskIOUtilization(t *testing.T) {
	s := diskSampler{}
	devices := map[string]string{"/cache1": "sda", "/cache2": "sdb", "/cache3": "sda"}
	now := time.Now()
	sample := func(a, b uint64) map[string]float64 {
		now = now.Add(250 * time.Millisecond)
		return s.utilization(now, devices, map[string]disk.IOCountersStat{
			"sda": {IoTime: a}, "sdb": {IoTime: b},
		})
	}
	require.Empty(t, sample(1000, 500))
	require.Equal(t, map[string]float64{"/cache1": 12.4, "/cache2": 0, "/cache3": 12.4}, sample(1031, 500))
	require.Equal(t, map[string]float64{"/cache2": 100}, sample(1, 900))
	now = now.Add(time.Second)
	require.Empty(t, s.utilization(now, devices, nil))
	require.Empty(t, sample(10, 1000))
}

func TestDiskIOView(t *testing.T) {
	m := &dashboard{interval: time.Second}
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	m.Update(sourceMsg{ctx: t.Context(), local: true})
	disks := []qsv1.DiskUsage{
		{Path: "/cache1", Used: 99, Total: 100},
		{Path: "/cache2", Used: 100, Total: 100},
	}
	_, cmd := m.Update(&Graph{Disks: disks})
	require.NotNil(t, cmd)
	require.Nil(t, m.sampleIO(), "a slow sample must not overlap the next one")
	require.Contains(t, ansi.Strip(m.View().Content), "IOUtil      —")
	m.Update(ioUtilMsg{m.sampler, map[string]float64{"/cache1": 0, "/cache2": 70.5}})
	lines := strings.Split(ansi.Strip(m.View().Content), "\n")
	require.Contains(t, lines[10], "/cache2")
	require.Contains(t, lines[10], "IOUtil  70.5%")
	require.Contains(t, lines[11], "IOUtil   0.0%")

	m.Update(&Graph{Disks: disks[:1]})
	m.Update(refreshMsg{})
	require.Contains(t, ansi.Strip(m.View().Content), "99% | 99 B / 100 B")
	require.Contains(t, ansi.Strip(m.View().Content), "IOUtil   0.0%")
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 13})
	require.Contains(t, ansi.Strip(m.View().Content), "IO   0.0%")
	old := m.sampler
	m.Update(disconnectedMsg{io.EOF})
	m.Update(&Graph{Disks: disks[:1]})
	m.Update(ioUtilMsg{old, map[string]float64{"/cache1": 88}})
	require.Contains(t, ansi.Strip(m.View().Content), "IO      —")
	m.Update(sourceMsg{ctx: t.Context(), local: false})
	m.Update(&Graph{Disks: disks[:1]})
	require.Nil(t, m.sampleIO())
	require.NotContains(t, ansi.Strip(m.View().Content), " IO ")
}

func TestDiskLayout(t *testing.T) {
	m := &dashboard{interval: time.Second}
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	graph := &Graph{Disks: []qsv1.DiskUsage{
		{Path: "/cache1", Used: 79, Total: 100},
		{Path: "/cache2", Used: 90, Total: 100},
		{Path: "/cache3", Used: 160, Total: 200},
		{Path: "/cache4", Used: 1, Total: 4},
	}}
	for i := range 30 {
		graph.HotUrls = append(graph.HotUrls, fmt.Sprintf("/item%d@@2026-03-01 01:02:03@@5", i))
	}
	m.Update(graph)
	lines := strings.Split(m.View().Content, "\n")
	require.Len(t, lines, 24)
	require.Contains(t, lines[9], "Disk Usage (4)")
	for i, want := range []struct {
		path, percent string
		style         ansi.Style
	}{{"/cache2", "90%", bad}, {"/cache3", "80%", warn}, {"/cache1", "79%", good}, {"/cache4", "25%", good}} {
		line := lines[10+i]
		require.Contains(t, line, want.path)
		require.Contains(t, line, want.style.String()+" "+want.percent)
	}
	require.Contains(t, lines[14], "┘ └")
	require.Contains(t, lines[15], "Hot URLs")
	require.Equal(t, 7, strings.Count(m.View().Content, "ReqCount="))

	m.Update(tea.WindowSizeMsg{Width: 80, Height: 16})
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	require.Equal(t, 1, m.offset)
	require.Equal(t, 2, m.diskOffset)
	require.Contains(t, m.View().Content, "/cache4")
	require.NotContains(t, m.View().Content, "/cache2")
	m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
	require.Zero(t, m.diskOffset)
	require.Equal(t, 1, m.offset)

	m.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	m.Update(&Graph{Disks: graph.Disks[:1], HotUrls: graph.HotUrls})
	m.Update(refreshMsg{})
	require.Zero(t, m.diskOffset)
	content := ansi.Strip(m.View().Content)
	require.NotContains(t, content, "/cache1")
	require.Contains(t, content, "79% | 79 B / 100 B")
	require.Equal(t, 2, strings.Count(content, "ReqCount="))
}

func TestManyDisks(t *testing.T) {
	m := &dashboard{}
	m.Update(sourceMsg{ctx: t.Context(), local: true})
	g := &Graph{}
	for i := range 40 {
		g.Disks = append(g.Disks, qsv1.DiskUsage{Path: fmt.Sprintf("/缓存/\n\x1b[2J磁盘%02d", i), Used: 1, Total: 10})
		g.HotUrls = append(g.HotUrls, "/item@@12:00@@1")
	}
	m.Update(g)
	m.Update(ioUtilMsg{m.sampler, map[string]float64{g.Disks[0].Path: 100}})
	for _, size := range []tea.WindowSizeMsg{
		{Width: 40, Height: 13}, {Width: 64, Height: 15},
		{Width: 80, Height: 24}, {Width: 130, Height: 48},
	} {
		m.Update(size)
		content := m.View().Content
		require.Contains(t, content, "100.0%")
		require.NotContains(t, content, "\x1b[2J")
		require.Contains(t, content, "PgUp/PgDn")
		require.Contains(t, content, "ReqCount=")
		lines := strings.Split(content, "\n")
		require.Len(t, lines, size.Height)
		for _, line := range lines {
			require.Equal(t, size.Width, ansi.StringWidth(line), line)
		}
	}
}
