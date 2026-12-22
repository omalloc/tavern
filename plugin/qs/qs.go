package qs

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/goccy/go-json"
	"github.com/kelindar/bitmap"
	configv1 "github.com/omalloc/tavern/api/defined/v1/plugin"
	qsv1 "github.com/omalloc/tavern/api/defined/v1/qs"
	storagev1 "github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/contrib/log"
	pkgmetrics "github.com/omalloc/tavern/pkg/metrics"
	"github.com/omalloc/tavern/pkg/x/runtime"
	"github.com/omalloc/tavern/plugin"
	"github.com/omalloc/tavern/server"
	"github.com/omalloc/tavern/storage"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
)

var _ configv1.Plugin = (*QsPlugin)(nil)

type Graph = qsv1.Graph

type SimpleMetadata struct {
	ID       string    `json:"id"`
	Chunks   string    `json:"chunks,omitempty"`
	Code     int       `json:"code"`
	Size     uint64    `json:"size"`
	RespUnix time.Time `json:"resp_unix"`
	Expired  time.Time `json:"expired"`
	Flags    string    `json:"flags"`
	CacheRef int64     `json:"cache_ref"`
	Vd       []string  `json:"varykey,omitempty"`
}

type option struct {
	Option1 string `json:"option1"`
	Option2 int    `json:"option2"`
}

type QsPlugin struct {
	log *log.Helper
	opt *option

	mu           sync.RWMutex
	ctrlMu       sync.Mutex
	collect      atomic.Bool
	lastReq      atomic.Int64
	cancel       context.CancelFunc
	stopCh       chan struct{}
	smoothedData map[string]float64 // 存储平滑后的状态码指标
	hotUrls      [][]string
	hotLimit     int
	loadAvg      *load.AvgStat
	cpuPercent   atomic.Uint32
	memUsage     atomic.Uint64
	memTotal     atomic.Uint64
	disks        []qsv1.DiskUsage
}

func init() {
	plugin.Register("qs-plugin", NewQsPlugin)
}

func NewQsPlugin(opts configv1.Option, log *log.Helper) (configv1.Plugin, error) {
	opt := &option{}
	if err := opts.Unmarshal(opt); err != nil {
		return nil, err
	}
	return &QsPlugin{
		log:          log,
		opt:          opt,
		stopCh:       make(chan struct{}, 1),
		collect:      atomic.Bool{},
		smoothedData: make(map[string]float64),
		cpuPercent:   atomic.Uint32{},
		memUsage:     atomic.Uint64{},
		memTotal:     atomic.Uint64{},
	}, nil
}

// HandleFunc implements plugin.Plugin.
func (qs *QsPlugin) HandleFunc(next http.HandlerFunc) http.HandlerFunc {
	return next
}

// AddRouter implements plugin.Plugin.
func (qs *QsPlugin) AddRouter(router *http.ServeMux) {

	router.Handle("/plugin/qs/disk", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buckets := storage.Current().Buckets()

		bucketObjectCounter := make(map[string]uint64, len(buckets))
		for _, bucket := range buckets {
			bucketObjectCounter[bucket.ID()] = bucket.Objects()
		}

		payload, _ := json.Marshal(bucketObjectCounter)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))

	router.Handle("/plugin/qs/object/simple", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		getHash := r.URL.Query().Get("hash") != ""

		buckets := storage.Current().Buckets()
		objects := make([]*SimpleMetadata, 0)
		for _, bucket := range buckets {
			_ = bucket.Iterate(context.Background(), func(obj *object.Metadata) error {
				var vd []string
				if obj.IsVary() {
					vd = obj.VirtualKey
				}

				md := &SimpleMetadata{
					ID:       obj.ID.Key(),
					Chunks:   convRange(obj.Chunks),
					Code:     obj.Code,
					Size:     obj.Size,
					RespUnix: time.Unix(obj.RespUnix, 0),
					Expired:  time.Unix(obj.ExpiresAt, 0),
					CacheRef: obj.Refs,
					Flags:    obj.Flags.String(),
					Vd:       vd,
				}

				if getHash {
					md.ID = obj.ID.HashStr()
				}

				objects = append(objects, md)

				return nil
			})
		}

		payload, _ := json.Marshal(objects)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))

	// get this device's service domains
	router.Handle("/plugin/qs/service-domains", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sharedKV := storage.Current().SharedKV()
		// type map[domain]counter
		domainMap := make(map[string]uint32)
		_ = sharedKV.IteratePrefix(r.Context(), []byte("if/domain"), func(key, val []byte) error {
			if len(key) > 10 {
				domainMap[string(key[10:])] = binary.BigEndian.Uint32(val)
			}
			return nil
		})

		buf, err := json.Marshal(domainMap)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(buf)))
		w.WriteHeader(http.StatusOK)

		_, _ = w.Write(buf)
	}))

	router.Handle("/plugin/qs/graph", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Set headers for SSE
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("Access-Control-Allow-Origin", "*")

		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "Streaming unsupported!", http.StatusInternalServerError)
			return
		}

		// check if client is still connected
		if r.Context().Err() != nil {
			return
		}

		limit, err := strconv.Atoi(r.URL.Query().Get("hot_limit"))
		if err != nil || limit <= 0 {
			limit = 10
		}
		limit = min(limit, 256)
		qs.touchOrStart(limit)

		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				qs.touchOrStart(limit)

				buf, err := json.Marshal(qs.graph(limit))
				if err != nil {
					continue
				}

				_, err = fmt.Fprintf(w, "data: %s\n\n", buf)
				if err != nil {
					return
				}
				flusher.Flush()
			}
		}
	}))
}

// Start implements plugin.Plugin.
func (qs *QsPlugin) Start(context.Context) error {
	// you can add your startup logic here
	return nil
}

// Stop implements plugin.Plugin.
func (qs *QsPlugin) Stop(context.Context) error {
	// you can add your cleanup logic here

	qs.stopCh <- struct{}{}

	if qs.cancel != nil {
		qs.cancel()
	}

	return nil
}

// touchOrStart starts the collectors if not running, or updates the last request time.
func (qs *QsPlugin) touchOrStart(limit int) {
	qs.lastReq.Store(time.Now().UnixNano())
	qs.mu.Lock()
	qs.hotLimit = max(qs.hotLimit, limit)
	qs.mu.Unlock()
	if qs.collect.Load() {
		return
	}

	qs.ctrlMu.Lock()
	defer qs.ctrlMu.Unlock()

	if qs.collect.Load() {
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	qs.cancel = cancel
	qs.collect.Store(true)

	// start the ticker to collect requests per second metrics ( TODO: with enabled qs/graph endpoint )
	go qs.tickRequestsPerSecond(ctx)
	// start the ticker to collect CPU and memory usage metrics
	go qs.tickUsage(ctx)
	// start the ticker to collect hot keys metrics
	go qs.tickHotKeys(ctx)
	// start the monitor to stop the collectors if no requests for a while
	go qs.tickMonitor(ctx)
}

func (qs *QsPlugin) tickMonitor(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-qs.stopCh:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			last := qs.lastReq.Load()
			if time.Since(time.Unix(0, last)) > 5*time.Second {
				qs.ctrlMu.Lock()
				// double check
				last = qs.lastReq.Load()
				if time.Since(time.Unix(0, last)) > 5*time.Second {
					if qs.cancel != nil {
						qs.cancel()
						qs.cancel = nil
					}
					qs.collect.Store(false)
					qs.ctrlMu.Unlock()
					return
				}
				qs.ctrlMu.Unlock()
			}
		}
	}
}

// tickRequestsPerSecond periodically collects and smooths the requests per second metrics.
func (qs *QsPlugin) tickRequestsPerSecond(ctx context.Context) {
	metricsMap := map[string]*pkgmetrics.CounterSmoother{
		"200": pkgmetrics.NewCounterSmoother(0.3),
		"206": pkgmetrics.NewCounterSmoother(0.3),
		"400": pkgmetrics.NewCounterSmoother(0.3),
		"401": pkgmetrics.NewCounterSmoother(0.3),
		"403": pkgmetrics.NewCounterSmoother(0.3),
		"404": pkgmetrics.NewCounterSmoother(0.3),
		"499": pkgmetrics.NewCounterSmoother(0.3),
		"500": pkgmetrics.NewCounterSmoother(0.3),
		"502": pkgmetrics.NewCounterSmoother(0.3),
		"503": pkgmetrics.NewCounterSmoother(0.3),
		"504": pkgmetrics.NewCounterSmoother(0.3),
	}
	totalSmoother := pkgmetrics.NewCounterSmoother(0.3)

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-qs.stopCh:
			return
		case <-ticker.C:

			snapshot := server.RequestsCounter().Snapshot()

			// 临时存储本次收集的平滑值
			tempData := make(map[string]float64)
			totalCounter := float64(0)
			for code, val := range snapshot {
				totalCounter += val
				if smoother, ok := metricsMap[code]; ok {
					smoothedValue := smoother.Update(val)
					tempData[code] = smoothedValue
				}
			}
			rps := totalSmoother.Update(totalCounter)

			// 使用写锁更新共享数据
			qs.mu.Lock()
			for code, value := range tempData {
				qs.smoothedData[code] = value
			}
			qs.smoothedData["total"] = totalCounter
			qs.smoothedData["rps"] = rps
			qs.mu.Unlock()
		}
	}
}

func (qs *QsPlugin) tickUsage(ctx context.Context) {
	collect := func() {
		percent, err := cpu.Percent(0, false)
		if err == nil && len(percent) > 0 {
			qs.cpuPercent.Store(uint32(percent[0]))
		}

		avg, err := load.AvgWithContext(ctx)
		if err != nil {
			avg = nil
		}
		qs.mu.Lock()
		qs.loadAvg = avg
		qs.mu.Unlock()

		if vmem, err := mem.VirtualMemory(); err == nil {
			qs.memUsage.Store(vmem.Used)
			qs.memTotal.Store(vmem.Total)
		}
	}

	// collect once at the beginning
	collect()

	for {
		select {
		case <-ctx.Done():
			return
		case <-qs.stopCh:
			return
		case <-time.Tick(time.Second * 2):
			collect()
		}
	}
}

func (qs *QsPlugin) tickHotKeys(ctx context.Context) {
	buckets := storage.Current().Buckets()
	qs.collectBucketMetrics(buckets)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-qs.stopCh:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			qs.collectBucketMetrics(buckets)
		}
	}
}

func (qs *QsPlugin) collectBucketMetrics(buckets []storagev1.Bucket) {
	// Share one TopK lookup per bucket across viewers in this sampling window.
	qs.mu.Lock()
	limit := max(10, qs.hotLimit)
	qs.hotLimit = 0
	qs.mu.Unlock()

	hotkeys := make([][]string, 0, len(buckets))
	disks := make([]qsv1.DiskUsage, 0, len(buckets))
	seen := make(map[uint64]bool)
	for _, bucket := range buckets {
		if bucket.StoreType() == storagev1.TypeInMemory {
			continue
		}
		hotkeys = append(hotkeys, bucket.TopK(limit))

		// Buckets on the same filesystem share capacity but have separate hot keys.
		path := bucket.Path()
		var stat syscall.Stat_t
		if err := syscall.Stat(path, &stat); err != nil || seen[uint64(stat.Dev)] {
			continue
		}
		usage, err := disk.Usage(path)
		if err != nil {
			continue
		}
		seen[uint64(stat.Dev)] = true
		disks = append(disks, qsv1.DiskUsage{Path: path, Used: usage.Used, Total: usage.Total})
	}

	qs.mu.Lock()
	qs.disks = disks
	qs.hotUrls = hotkeys
	qs.mu.Unlock()
}

func (qs *QsPlugin) graph(limit int) Graph {
	qs.mu.RLock()
	defer qs.mu.RUnlock()

	data := make(map[string]float64, len(qs.smoothedData)+8)
	for code, smoothedValue := range qs.smoothedData {
		switch code {
		case "total":
			data["total"] = smoothedValue
		case "rps":
			data["rps"] = smoothedValue
		case "200", "206":
			data["2xx"] += smoothedValue
		case "400", "401", "403", "404":
			data["4xx"] += smoothedValue
		case "499":
			data["499"] += smoothedValue
		case "500", "502", "503", "504":
			data["5xx"] += smoothedValue
		}
	}

	data["cpu_percent"] = float64(qs.cpuPercent.Load())
	if avg := qs.loadAvg; avg != nil {
		data["load1"] = avg.Load1
		data["load5"] = avg.Load5
		data["load15"] = avg.Load15
	}
	data["mem_usage"] = float64(qs.memUsage.Load())
	data["mem_total"] = float64(qs.memTotal.Load())
	var used, total uint64
	for _, d := range qs.disks {
		used += d.Used
		total += d.Total
	}
	data["disk_usage"] = float64(used)
	data["disk_total"] = float64(total)

	urls := make([]string, 0, len(qs.hotUrls)*limit)
	for _, bucket := range qs.hotUrls {
		urls = append(urls, bucket[:min(len(bucket), limit)]...)
	}
	return Graph{
		Data:      data,
		StartedAt: runtime.BuildInfo.StartedAt,
		HotUrls:   urls,
		Disks:     qs.disks,
	}
}

func convRange(parts bitmap.Bitmap) string {
	nums := make([]int, 0, parts.Count())
	parts.Range(func(x uint32) {
		nums = append(nums, int(x))
	})

	if len(nums) == 0 {
		return ""
	}

	var result []string
	start := nums[0]
	prev := nums[0]

	for i := 1; i < len(nums); i++ {
		if nums[i] != prev+1 {
			// handle the previous range when numbers are not consecutive
			if start == prev {
				result = append(result, fmt.Sprintf("%d", start))
			} else {
				result = append(result, fmt.Sprintf("%d-%d", start, prev))
			}
			start = nums[i]
		}
		prev = nums[i]
	}

	// last range
	if start == prev {
		result = append(result, fmt.Sprintf("%d", start))
	} else {
		result = append(result, fmt.Sprintf("%d-%d", start, prev))
	}

	return strings.Join(result, ",")
}
