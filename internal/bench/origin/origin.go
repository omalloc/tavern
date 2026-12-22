// Package origin provides a deterministic, seekable test object and a dedicated
// HTTP origin. One benchmark at a time owns the process-wide counters.
package origin

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path"
	"strconv"
	"sync"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"

	"github.com/omalloc/tavern/internal/bench"
	"github.com/omalloc/tavern/internal/protocol"
)

const StatsPath = "/__bench/stats"

// ProbeHeader prevents misses in the second pass from evicting untested keys.
const ProbeHeader = "X-Tbench-Probe"

// Content generates each 8-byte word from its absolute position so that
// arbitrary ranges agree with the full object without storing it in memory.
type Content uint64

var _ io.ReaderAt = Content(0)

func Object(path string, version uint32) Content {
	return Content(xxhash.Sum64String(path) ^ uint64(version)*0x9e3779b97f4a7c15)
}

func (c Content) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("negative offset")
	}
	n := len(p)
	for len(p) > 0 {
		word := uint64(c) + uint64(off/8)*0x9e3779b97f4a7c15
		word ^= word >> 32
		if off%8 == 0 && len(p) >= 8 {
			binary.LittleEndian.PutUint64(p, word)
			off += 8
			p = p[8:]
		} else {
			var buf [8]byte
			binary.LittleEndian.PutUint64(buf[:], word)
			k := copy(p, buf[off%8:])
			off += int64(k)
			p = p[k:]
		}
	}
	return n, nil
}

type Counters struct {
	Requests int64         `json:"requests"`
	Bytes    int64         `json:"bytes"`
	Status   map[int]int64 `json:"status"`
}

type Snapshot struct {
	Counters
	Instance   string       `json:"instance"`
	Active     int64        `json:"active"`
	Size       int64        `json:"size_bytes"`
	Options    bench.Origin `json:"origin"`
	TTLObjects int64        `json:"ttl_objects,omitempty"`
}

func (s Snapshot) Since(before Snapshot) (Counters, error) {
	if s.Instance != before.Instance || s.Requests < before.Requests || s.Bytes < before.Bytes {
		return Counters{}, fmt.Errorf("origin restarted or counters reset")
	}
	d := Counters{Requests: s.Requests - before.Requests, Bytes: s.Bytes - before.Bytes, Status: map[int]int64{}}
	for code, n := range s.Status {
		if diff := n - before.Status[code]; diff != 0 {
			d.Status[code] = diff
		}
	}
	return d, nil
}

func New(c *bench.Config) http.Handler {
	stats := Snapshot{Instance: uuid.NewString(), Size: c.Workload.Size, Options: c.Origin, Counters: Counters{Status: map[int]int64{}}}
	window := c.Origin.Window
	if window.Seconds != 0 {
		stats.TTLObjects = c.Load.Requests
	}
	start, end := window.Bounds(stats.TTLObjects)
	var mu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+StatsPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		s := stats
		s.Status = maps.Clone(stats.Status)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(s)
	})
	cacheControl := fmt.Sprintf("public, max-age=%d", c.Origin.MaxAge)
	modified := time.Unix(1600000000+int64(c.Origin.Version), 0)
	mux.HandleFunc("GET /bench/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		stats.Requests++
		stats.Active++
		mu.Unlock()
		out := &counterWriter{ResponseWriter: w}
		defer func() {
			mu.Lock()
			stats.Active--
			stats.Bytes += out.bytes
			stats.Status[out.status]++
			mu.Unlock()
		}()
		if c.Origin.Delay > 0 {
			select {
			case <-r.Context().Done():
				out.status = 499
				return
			case <-time.After(c.Origin.Delay):
			}
		}
		body := Object(r.URL.Path, c.Origin.Version)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", cacheControl)
		probe := r.Header.Get(ProbeHeader) == "1"
		if probe {
			w.Header().Set("Cache-Control", "no-store")
		}
		modTime := modified
		if window.Seconds != 0 {
			// Without validators, expiry discards the object instead of issuing
			// a conditional GET. Never override no-store on a probe miss.
			modTime = time.Time{}
			if !probe {
				id, err := strconv.ParseInt(path.Base(r.URL.Path), 10, 64)
				if err != nil || id < 1 || id > stats.TTLObjects {
					http.Error(out, "invalid object ID", http.StatusBadRequest)
					return
				}
				ttl := c.Origin.MaxAge
				if id > start && id <= end {
					ttl = window.Seconds
				}
				w.Header().Set(protocol.ProtocolCacheTime, strconv.Itoa(ttl))
			}
		} else {
			w.Header().Set("ETag", fmt.Sprintf(`"%x-%d"`, body, c.Workload.Size))
		}
		http.ServeContent(out, r, "object.bin", modTime, io.NewSectionReader(body, 0, c.Workload.Size))
	})
	return mux
}

type counterWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

var _ http.ResponseWriter = (*counterWriter)(nil)

func (w *counterWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *counterWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}
