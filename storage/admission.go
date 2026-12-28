package storage

import (
	"fmt"
	"sync"
	"time"

	storagev1 "github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/conf"
	"github.com/omalloc/tavern/pkg/algorithm/heavykeeper"
	"github.com/omalloc/tavern/pkg/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var admissionTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Namespace: metrics.Namespace, Name: "cache_admission_total", Help: "Admission decisions for HDD storage.",
}, []string{"result"})

type accessWindow struct {
	mu     sync.Mutex
	counts *heavykeeper.HeavyKeeper
	window time.Duration
	reset  time.Time
}

func newAccessWindow(window time.Duration) *accessWindow {
	return &accessWindow{counts: heavykeeper.New(3, 1<<18, 0.9), window: window, reset: time.Now().Add(window)}
}

func (w *accessWindow) hits(key []byte, record bool) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	if !now.Before(w.reset) {
		w.counts.Clear()
		w.reset = now.Add(w.window)
	}
	if record {
		w.counts.Add(key)
	}
	return int(w.counts.Query(key))
}

func validateMigration(m *conf.Migration) error {
	if m == nil {
		return nil
	}
	if m.Mode == "writeback" {
		a, w, p := m.Admission, m.WriteBack, m.Promote
		if !m.Enabled || a.Mode != "" || a.MinHits < 1 || a.Window <= 0 || a.MinRemainingTTL < 0 ||
			p.MinHits < 1 || p.Window <= 0 || p.MaxConcurrency < 1 || w.MaxConcurrency < 1 ||
			w.MaxBytesPerSecond < 1 || w.PerDiskBytesPerSecond < 1 || w.PerDiskQueueItems < 1 || w.PerDiskQueueBytes < 1 {
			return fmt.Errorf("writeback requires enabled migration and positive admission, promotion, queue, concurrency and rate settings")
		}
		return nil
	}
	if m.WriteBack != (conf.WriteBack{}) {
		return fmt.Errorf("migration.writeback requires mode writeback")
	}
	if m.Mode != "" {
		return fmt.Errorf("unsupported migration mode %q", m.Mode)
	}
	a := m.Admission
	if m.Demote.PerDiskBytesPerSecond < 0 {
		return fmt.Errorf("negative demotion rate")
	}
	if a == (conf.Admission{}) {
		return nil
	}
	if !m.Enabled || (a.Mode != "shadow" && a.Mode != "enforce") || a.MinHits <= 0 || a.Window <= 0 || a.MinRemainingTTL < 0 {
		return fmt.Errorf("migration admission requires enabled migration, mode shadow or enforce, positive min_hits and window, and nonnegative min_remaining_ttl")
	}
	return nil
}

func admissionResult(md *object.Metadata, cfg conf.Admission, hits int) string {
	switch {
	case md.BlockSize == 0 || !md.HasComplete():
		return "incomplete"
	case time.Until(time.Unix(md.ExpiresAt, 0)) < cfg.MinRemainingTTL:
		return "ttl"
	case hits < cfg.MinHits:
		return "frequency"
	}
	return "accepted"
}

// OnAccess is invoked once after a successful foreground GET body closes.
func (m *migratorStorage) OnAccess(b storagev1.Bucket, id *object.ID) func() {
	if m.accesses == nil || b.StoreType() != storagev1.TypeWarm {
		return nil
	}
	return func() { m.accesses.hits(id.Bytes(), true) }
}

func (m *migratorStorage) AllowDemotion(md *object.Metadata, b storagev1.Bucket) bool {
	if b.StoreType() == storagev1.TypeHot {
		return m.warmSelector != nil
	}
	if b.StoreType() != storagev1.TypeWarm || m.coldSelector == nil {
		return false
	}
	if m.accesses == nil {
		return true
	}
	result := admissionResult(md, m.admission, m.accesses.hits(md.ID.Bytes(), false))
	admissionTotal.WithLabelValues(result).Inc()
	return m.admission.Mode == "shadow" || result == "accepted"
}
