// Package workload generates requests on the scheduler goroutine, before dispatch.
package workload

import (
	"math"
	"math/rand/v2"
	"strconv"

	"github.com/omalloc/tavern/internal/bench"
)

type Generator struct {
	config bench.Workload
	random *rand.Rand
	zipf   *rand.Zipf
	prefix string
	seq    int64
	block  [100]bool
	order  []int
}

func New(w bench.Workload, seed uint64, run string) *Generator {
	g := &Generator{config: w, random: rand.New(rand.NewPCG(seed, 1)), prefix: "/bench/" + run + "/"}
	if w.Mode == "zipf" {
		g.zipf = rand.NewZipf(g.random, w.Exponent, 1, w.Objects-1)
	}
	return g
}

func (g *Generator) Hot(id int) string { return g.prefix + "hot/" + strconv.Itoa(id) }

// Order returns each object index once. Both passes replay the same
// dispatch order, independent of the order in which responses complete.
func (g *Generator) Order(n int) []int {
	if g.config.Mode == "ttl_window" {
		g.order = make([]int, n)
		for i := range g.order {
			g.order[i] = i
		}
	} else {
		g.order = g.random.Perm(n)
	}
	g.seq = 0
	return g.order
}

// Next consumes a slot even if it is later dropped. Cold IDs stay unique across
// settle and measure. Cumulative rounding bounds fractional quota error.
func (g *Generator) Next() string {
	i := g.seq
	g.seq++
	if len(g.order) > 0 {
		return g.prefix + "object/" + strconv.Itoa(g.order[i%int64(len(g.order))]+1)
	}
	switch g.config.Mode {
	case "uniform":
		return g.prefix + "object/" + strconv.FormatUint(g.random.Uint64N(g.config.Objects), 10)
	case "zipf":
		return g.prefix + "object/" + strconv.FormatUint(g.zipf.Uint64(), 10)
	}
	n := int64(len(g.block))
	if i%n == 0 {
		f := g.config.HotFraction
		hot := int(math.Round(float64(i+n)*f) - math.Round(float64(i)*f))
		for j := range g.block {
			g.block[j] = j < hot
		}
		g.random.Shuffle(len(g.block), func(a, b int) { g.block[a], g.block[b] = g.block[b], g.block[a] })
	}
	if g.block[i%n] {
		return g.Hot(g.random.IntN(g.config.HotKeys))
	}
	return g.prefix + "cold/" + strconv.FormatInt(i, 10)
}
