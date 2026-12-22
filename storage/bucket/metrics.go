// Package bucket shares instrumentation across storage backends.
package bucket

import (
	"github.com/prometheus/client_golang/prometheus"

	pkgmetrics "github.com/omalloc/tavern/pkg/metrics"
)

var Evictions = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: pkgmetrics.Namespace,
	Name:      "cache_evictions_total",
	Help:      "The total number of cache evictions by bucket and reason",
}, []string{"bucket", "reason"})

func init() {
	prometheus.MustRegister(Evictions)
}
