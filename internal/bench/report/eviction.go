package report

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/dustin/go-humanize"

	"github.com/omalloc/tavern/api/defined/v1/storage"
)

// Eviction records observed bucket counters. Order and Status share a
// dispatch index, not a completion index, and are exported separately.
type Eviction struct {
	Fill       Summary  `json:"fill"`
	AfterFill  int64    `json:"resident_after_fill"`
	AfterProbe int64    `json:"resident_after_probe"`
	Evicted    int64    `json:"object_limit_evictions"`
	Expiry     *Expiry  `json:"ttl_window,omitempty"`
	Order      []int    `json:"-"`
	Status     []string `json:"-"`
}

type Expiry struct {
	FirstID          int64 `json:"first_id"`
	LastID           int64 `json:"last_id"`
	AfterWait        int64 `json:"resident_after_wait"`
	Expired          int64 `json:"expired_discards"`
	HeaderMismatches int   `json:"header_mismatches"`
	StatusMismatches int   `json:"status_mismatches"`
	CacheTimes       []int `json:"-"`
}

// Compare checks each key, since two misplaced misses can preserve the hit rate.
func (x *Expiry) Compare(order []int, status []string, short, long int) {
	x.HeaderMismatches, x.StatusMismatches = 0, 0
	for i, index := range order {
		id := int64(index + 1)
		ttl, ok := long, FullHit(status[i])
		if id >= x.FirstID && id <= x.LastID {
			ttl, ok = short, status[i] == storage.CacheMiss.String()
		}
		if x.CacheTimes[i] != ttl {
			x.HeaderMismatches++
		}
		if !ok {
			x.StatusMismatches++
		}
	}
}

// WriteFiles keeps the raw observations even on failure. Only label misses
// once the bucket counters and both passes agree.
func (e *Eviction) WriteFiles(dir string, passed bool) error {
	f, err := os.Create(filepath.Join(dir, "objects.csv"))
	if err != nil {
		return err
	}
	w := csv.NewWriter(f)
	header := []string{"fill_sequence", "object_id", "probe_x_cache"}
	name := "eviction.svg"
	if e.Expiry != nil {
		header = append(header, "x_cache_time_seconds")
		name = "ttl-window.svg"
	}
	_ = w.Write(header)
	for i, id := range e.Order {
		row := []string{strconv.Itoa(i + 1), strconv.Itoa(id + 1), e.Status[i]}
		if e.Expiry != nil {
			row = append(row, strconv.Itoa(e.Expiry.CacheTimes[i]))
		}
		_ = w.Write(row)
	}
	w.Flush()
	err = f.Close()
	if w.Error() != nil {
		return w.Error()
	}
	if err != nil || !passed {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), e.svg(), 0644)
}

// The grid is in key order. The strip below it uses the same outcomes grouped
// by dispatch order, revealing whether early or late objects were evicted.
func (e *Eviction) svg() []byte {
	const (
		cols    = 400
		pitch   = 4
		left    = 110
		top     = 206
		width   = cols * pitch
		hit     = "#00796F"
		evicted = "#D96322"
	)
	n := len(e.Order)
	label := "淘汰"
	if e.Expiry != nil {
		label = "过期"
	}
	byID := make([]bool, n)
	hits := 0
	for i, id := range e.Order {
		byID[id] = FullHit(e.Status[i])
		if byID[id] {
			hits++
		}
	}
	rows := (n + cols - 1) / cols
	bottom := top + pitch*rows + ((rows-1)/25)*7
	var b bytes.Buffer
	print := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }
	print(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1760 %d" width="1760" height="%d" font-family="Noto Sans CJK SC,Microsoft YaHei,sans-serif" fill="#152F3A">
<title>缓存命中与%s · %s 个对象</title>
<rect width="100%%" height="100%%" fill="#FFFFFF"/>
<text x="50" y="46" font-size="21" font-weight="bold" letter-spacing="3" fill="#4A6370">TAVERN  /  MEMORY BUCKET</text>
<text x="48" y="110" font-size="48" font-weight="bold">缓存命中与%s</text>
<text x="50" y="165" font-size="24" fill="#425D69">复查 %s 个对象，按编号从左至右排列。每点代表 1 个对象，每行最多 400 个。</text>
`, bottom+238, bottom+238, label, humanize.Comma(int64(n)), label, humanize.Comma(int64(n)))
	legend := func(x, value int, label, color string) {
		print(`<circle cx="%d" cy="90" r="12" fill="%s"/><text x="%d" y="101" font-size="32" font-weight="bold" fill="%s">%s  %s  ·  %.2f%%</text>`, x, color, x+25, color, label, humanize.Comma(int64(value)), 100*float64(value)/float64(n))
	}
	legend(868, hits, "命中", hit)
	legend(1310, n-hits, label, evicted)
	for row := 0; row < rows; row++ {
		y := top + row*pitch + row/25*7
		if row%25 == 0 {
			print(`<text x="95" y="%d" font-size="19" text-anchor="end" fill="#526A75">%s</text>`, y+11, humanize.Comma(int64(row*cols+1)))
		}
		for _, ok := range []bool{true, false} {
			color := evicted
			if ok {
				color = hit
			}
			print(`<path stroke="%s" stroke-width="3.2" stroke-linecap="round" d="`, color)
			for j := row * cols; j < min((row+1)*cols, n); j++ {
				if byID[j] == ok {
					print("M%d %dh0", left+j%cols*pitch+2, y+2)
				}
			}
			b.WriteString(`"/>`)
		}
	}
	var note string
	if x := e.Expiry; x != nil {
		note = fmt.Sprintf("编号 %s–%s 的 X-CacheTime 为 %d 秒，其余为 %s 秒。容量淘汰 %d 次",
			humanize.Comma(x.FirstID), humanize.Comma(x.LastID), slices.Min(x.CacheTimes),
			humanize.Comma(int64(slices.Max(x.CacheTimes))), e.Evicted)
	} else {
		earlyHits := 0
		for _, s := range e.Status[:n-hits] {
			if FullHit(s) {
				earlyHits++
			}
		}
		note = fmt.Sprintf("最早调度的 %s 个对象中，%s 个被淘汰，%s 个仍命中", humanize.Comma(int64(n-hits)), humanize.Comma(int64(n-hits-earlyHits)), humanize.Comma(int64(earlyHits)))
	}
	print(`<g transform="translate(%d %d)">
<text y="66" font-size="29" font-weight="bold">按首轮请求调度顺序分组</text>
<text x="1600" y="66" text-anchor="end" font-size="23" fill="#425D69">%s</text>`, left, bottom, note)
	bins := min(100, n)
	for i := range bins {
		begin, end := i*n/bins, (i+1)*n/bins
		kept := 0
		for _, s := range e.Status[begin:end] {
			if FullHit(s) {
				kept++
			}
		}
		x := float64(width*i) / float64(bins)
		w := float64(width)/float64(bins) - 2
		h := 66 * float64(kept) / float64(end-begin)
		print(`<rect x="%.2f" y="94" width="%.2f" height="%.3f" fill="%s"/><rect x="%.2f" y="%.3f" width="%.2f" height="%.3f" fill="%s"/>`, x, w, h, hit, x, 94+h, w, 66-h, evicted)
	}
	print(`<g font-size="22" fill="#425D69"><text y="200">第 1 次</text><text x="800" y="200" text-anchor="middle">每组约 %s 个对象 · 颜色表示组内占比</text><text x="1600" y="200" text-anchor="end">第 %s 次</text></g></g></svg>`, humanize.Comma(int64(math.Round(float64(n)/float64(bins)))), humanize.Comma(int64(n)))
	return b.Bytes()
}
