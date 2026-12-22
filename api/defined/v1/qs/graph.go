package qs

// Graph is one event from /plugin/qs/graph.
type Graph struct {
	Data      map[string]float64 `json:"data"`
	HotUrls   []string           `json:"hot_urls"`
	StartedAt int64              `json:"started_at"`
	Disks     []DiskUsage        `json:"disks,omitempty"`
}

type DiskUsage struct {
	Path  string `json:"path"`
	Used  uint64 `json:"used"`
	Total uint64 `json:"total"`
}

func (d DiskUsage) Percent() float64 {
	if d.Total == 0 {
		return 0
	}
	return min(100, 100*float64(d.Used)/float64(d.Total))
}
