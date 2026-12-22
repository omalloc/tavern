package main

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/dustin/go-humanize"
	qsv1 "github.com/omalloc/tavern/api/defined/v1/qs"
)

var (
	accent = ansi.NewStyle().Bold().ForegroundColor(ansi.Cyan)
	dim    = ansi.NewStyle().Faint()
	good   = ansi.NewStyle().ForegroundColor(ansi.Green)
	warn   = ansi.NewStyle().ForegroundColor(ansi.Yellow)
	bad    = ansi.NewStyle().ForegroundColor(ansi.Red)
)

func (m *dashboard) View() tea.View {
	v := tea.View{AltScreen: true}
	if m.width < 1 || m.height < 1 {
		return v
	}
	if m.width < 40 || m.height < 13 {
		lines := []string{"Tavern   q quit", "Resize to at least 40×13"}
		for i := range lines {
			lines[i] = ansi.Truncate(lines[i], m.width, "…")
		}
		v.SetContent(strings.Join(lines[:min(m.height, len(lines))], "\n"))
		return v
	}

	diskRows, hotRows := m.layout()
	lines := panel("Tavern    (PRESS q TO QUIT)", m.width, " "+m.header())
	lines = append(lines, m.metrics(diskRows)...)
	lines = append(lines, m.hotList(hotRows)...)
	v.SetContent(strings.Join(lines, "\n"))
	return v
}

func panel(title string, width int, rows ...string) []string {
	title = ansi.Truncate(title, width-6, "…")
	rule := strings.Repeat("─", width-5-ansi.StringWidth(title))
	lines := []string{"┌─ " + accent.Styled(title) + " " + rule + "┐"}
	for _, row := range rows {
		row = ansi.Truncate(row, width-2, "…")
		lines = append(lines, "│"+row+strings.Repeat(" ", width-2-ansi.StringWidth(row))+"│")
	}
	return append(lines, "└"+strings.Repeat("─", width-2)+"┘")
}

func (m *dashboard) header() string {
	endpoint := singleLine(m.endpoint)
	sep := dim.Styled(" │ ")
	if m.err != nil {
		return bad.Styled("Disconnected") + sep + "Retrying in 1s · " + singleLine(m.err.Error()) + sep + endpoint
	}

	status := warn.Styled("Connecting")
	if m.graph != nil {
		status = good.Styled("Connected")
		if m.graph.StartedAt > 0 {
			start := time.UnixMilli(m.graph.StartedAt)
			uptime := max(0, time.Since(start).Truncate(time.Second))
			if m.width >= 125 {
				status += " (" + start.Format(time.RFC1123) + ")"
			}
			status += sep + "Uptime " + uptime.String()
		}
	}
	refresh := "Refresh " + accent.Styled(m.interval.String())
	space := m.width - 4 - ansi.StringWidth(sep+refresh+sep+status)
	if space < 12 {
		return status + sep + refresh
	}
	return ansi.Truncate(endpoint, space, "…") + sep + refresh + sep + status
}

func (m *dashboard) compact() bool {
	return m.width < 64 || m.height < 15
}

func (m *dashboard) layout() (diskRows, hotRows int) {
	// Reserve the banner, CPU, memory, requests and panel borders.
	fixed := 13
	if m.compact() {
		fixed = 11
	}
	available := max(2, m.height-fixed)
	diskRows = min(max(1, len(m.disks)), (available+1)/2)
	return diskRows, available - diskRows
}

func (m *dashboard) metrics(diskRows int) []string {
	var data map[string]float64
	if m.graph != nil {
		data = m.graph.Data
	}
	value := func(key string) string {
		if data == nil {
			return "—"
		}
		if key == "total" {
			return humanize.Comma(int64(data[key]))
		}
		return fmt.Sprintf("%.1f", data[key])
	}

	left := (m.width - 1) / 2
	right := m.width - left - 1
	barWidth := right - 2
	if m.compact() {
		barWidth = m.width - 10
	}
	cpu := cpuGauge(data, barWidth)
	mem := byteGauge(data["mem_usage"], data["mem_total"], barWidth, ansi.Green)
	title, disks := m.diskRows(data, right-2, diskRows)

	if m.compact() {
		rows := []string{
			" RPS " + value("rps") + "   Total " + value("total"),
			fmt.Sprintf(" 2xx %s  4xx %s  499 %s  5xx %s", value("2xx"), value("4xx"), value("499"), value("5xx")),
			" CPU    " + cpu, " Memory " + mem,
		}
		return panel(title, m.width, append(rows, disks...)...)
	}

	rows := []string{"",
		"  Requests/sec   " + accent.Styled(value("rps")),
		"  Total          " + value("total"),
		"  2xx/s          " + value("2xx"),
		"  4xx/s          " + value("4xx"),
		"  499/s          " + value("499"),
		"  5xx/s          " + value("5xx"),
	}
	rows = append(rows, make([]string, diskRows-1)...)
	requests := panel("Requests", left, rows...)
	resources := panel("CPU Usage", right, cpu)
	resources = append(resources, panel("Memory Usage", right, mem)...)
	resources = append(resources, panel(title, right, disks...)...)
	for i := range requests {
		requests[i] += " " + resources[i]
	}
	return requests
}

func cpuGauge(data map[string]float64, width int) string {
	pct, ok := data["cpu_percent"]
	if !ok {
		return " —"
	}
	var detail string
	one, ok1 := data["load1"]
	five, ok5 := data["load5"]
	fifteen, ok15 := data["load15"]
	if ok1 && ok5 && ok15 {
		detail = fmt.Sprintf(" (%.2f/%.2f/%.2f)", one, five, fifteen)
	}
	return gauge(pct, detail, width, ansi.Magenta)
}

func byteGauge(used, total float64, width int, color ansi.BasicColor) string {
	if total <= 0 {
		return " —"
	}
	sizes := humanize.Bytes(uint64(max(0, used))) + " / " + humanize.Bytes(uint64(total))
	if width < len(sizes)+len("100% | ") {
		sizes = strings.ReplaceAll(sizes, " ", "")
	}
	return gauge(used/total*100, " | "+sizes, width, color)
}

func gauge(pct float64, detail string, width int, color ansi.BasicColor) string {
	pct = min(100, max(0, pct))
	label := fmt.Sprintf("%.0f%%", pct) + detail
	// The gauge label uses only ASCII, so the fill can split it at any column.
	if len(label) > width {
		label = label[:width]
	}
	label = strings.Repeat(" ", (width-len(label))/2) + label
	label += strings.Repeat(" ", width-len(label))
	filled := int(pct*float64(width)/100 + 0.5)
	fill := ansi.NewStyle().BackgroundColor(color).ForegroundColor(ansi.Black)
	return fill.Styled(label[:filled]) + label[filled:]
}

func (m *dashboard) diskRows(data map[string]float64, width, count int) (string, []string) {
	title := "Disk Usage"
	if m.compact() {
		title = "Requests & Resources"
		width = m.width - 2
	}
	if len(m.disks) <= 1 {
		// Older servers only send the aggregate fields.
		used, total := data["disk_usage"], data["disk_total"]
		prefix, io := "", ""
		if m.compact() {
			prefix = " Disk   "
		}
		width -= len(prefix)
		if len(m.disks) == 1 {
			d := m.disks[0]
			used, total = float64(d.Used), float64(d.Total)
			io = m.ioLabel(d.Path, width)
		}
		return title, []string{prefix + byteGauge(used, total, width-ansi.StringWidth(io), ansi.Yellow) + io}
	}

	end := m.diskOffset + count
	if count < len(m.disks) {
		title = fmt.Sprintf("Disks %d–%d/%d PgUp/PgDn", m.diskOffset+1, end, len(m.disks))
	} else if !m.compact() {
		title += fmt.Sprintf(" (%d)", count)
	}
	rows := make([]string, count)
	for i, d := range m.disks[m.diskOffset:end] {
		io := m.ioLabel(d.Path, width)
		rows[i] = diskLine(d, width-ansi.StringWidth(io)) + io
	}
	return title, rows
}

func (m *dashboard) ioLabel(path string, width int) string {
	if m.sampler == nil {
		return ""
	}
	label := " IOUtil"
	if width < 42 {
		label = " IO"
	}
	value := "—"
	if pct, ok := m.sampler.util[path]; ok {
		value = fmt.Sprintf("%.1f%%", pct)
	}
	return label + fmt.Sprintf(" %6s", value)
}

func diskLine(d qsv1.DiskUsage, width int) string {
	path := singleLine(d.Path)
	nameWidth := min(18, max(7, width/4))
	if n := ansi.StringWidth(path); n > nameWidth {
		path = ansi.TruncateLeft(path, n-nameWidth+1, "…")
	}
	path += strings.Repeat(" ", max(0, nameWidth-ansi.StringWidth(path)))
	if d.Total == 0 {
		return " " + path + " —"
	}

	pct := d.Percent()
	color := good
	if pct >= 90 {
		color = bad
	} else if pct >= 80 {
		color = warn
	}
	detail := fmt.Sprintf("%3d%%", int(pct))
	if width-nameWidth >= 21 {
		sizes := strings.ReplaceAll(humanize.Bytes(d.Used)+"/"+humanize.Bytes(d.Total), " ", "")
		detail += fmt.Sprintf(" %13s", sizes)
	}
	cells := max(0, width-ansi.StringWidth(path)-len(detail)-3)
	filled := int(pct*float64(cells)/100 + 0.5)
	bar := color.Styled(strings.Repeat("█", filled)) + dim.Styled(strings.Repeat("░", cells-filled))
	return " " + path + " " + bar + " " + color.Styled(detail)
}

func (m *dashboard) hotList(size int) []string {
	end := min(len(m.rows), m.offset+size)
	title := "Hot URLs"
	if len(m.rows) > size {
		title += fmt.Sprintf("   %d–%d of %d   ↑/↓ scroll", m.offset+1, end, len(m.rows))
	}

	lines := make([]string, size)
	for i, row := range m.rows[m.offset:end] {
		prefix := fmt.Sprintf(" [%02d] ", m.offset+i+1)
		suffix := "  ReqCount=" + row.count
		if m.width >= 80 {
			prefix += "LastAccess=" + row.access + "  "
		} else if m.width >= 60 {
			prefix += row.access + "  "
		}
		space := m.width - 4 - ansi.StringWidth(prefix+suffix)
		line := prefix + ansi.Truncate(row.url, space, "…") + suffix
		if i > 0 {
			line = warn.Styled(line)
		}
		lines[i] = line
	}
	if m.graph != nil && len(m.rows) == 0 {
		lines[0] = dim.Styled(" No hot URLs yet")
	}
	return panel(title, m.width, lines...)
}

type hotURL struct {
	url, access, count string
}

func hotURLs(entries []string) []hotURL {
	rows := make([]hotURL, 0, len(entries))
	for _, entry := range entries {
		// Split from the right since the URL itself may contain "@@".
		entry = singleLine(entry)
		last := strings.LastIndex(entry, "@@")
		if last < 0 || last+2 == len(entry) {
			continue
		}
		first := strings.LastIndex(entry[:last], "@@")
		if first <= 0 || first+2 == last {
			continue
		}
		rows = append(rows, hotURL{entry[:first], entry[first+2 : last], entry[last+2:]})
	}
	return rows
}

func singleLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}
