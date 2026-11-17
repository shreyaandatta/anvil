package main

import (
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

// workloadConfig is what the browser sends to start, change or stop a load.
type workloadConfig struct {
	Mode      string `json:"mode"`      // off, write, sequential, mixed, read, churn, delete
	Rate      int    `json:"rate"`      // target operations per second
	Keys      int    `json:"keys"`      // size of the key space
	ValueSize int    `json:"valueSize"` // bytes per value
}

func (c *workloadConfig) normalise() {
	switch c.Mode {
	case "write", "sequential", "mixed", "read", "churn", "delete":
	default:
		c.Mode = "off"
	}
	c.Rate = clamp(c.Rate, 1, 20000)
	c.Keys = clamp(c.Keys, 10, 1_000_000)
	c.ValueSize = clamp(c.ValueSize, 1, 4096)
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// workload drives the store at a target rate so there is something to watch.
//
// The rate is a target, not a promise. With fsync on, a write takes as long as
// the disk takes, and the generator reports what it actually achieved. The gap
// between the two numbers is the cost of durability, on screen.
type workload struct {
	srv *server

	// setMu makes a change of workload one step. Without it two requests
	// arriving together could each start a generator, and only one of them
	// would ever be stopped.
	setMu sync.Mutex

	mu     sync.Mutex
	cfg    workloadConfig
	cancel chan struct{}
	wg     sync.WaitGroup

	ops      atomic.Uint64 // operations completed, ever
	achieved atomic.Uint64 // operations completed in the last full second
	seqNext  atomic.Uint64 // next key for the sequential mode
	errs     atomic.Uint64
}

func (w *workload) config() workloadConfig {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cfg
}

// set replaces the running workload with cfg.
func (w *workload) set(cfg workloadConfig) {
	cfg.normalise()
	w.setMu.Lock()
	defer w.setMu.Unlock()
	w.halt()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cfg = cfg
	if cfg.Mode == "off" {
		return
	}
	w.cancel = make(chan struct{})
	w.wg.Add(2)
	go w.run(cfg, w.cancel)
	go w.meter(w.cancel)
}

// stop ends the running workload, if there is one.
func (w *workload) stop() {
	w.setMu.Lock()
	defer w.setMu.Unlock()
	w.halt()
}

func (w *workload) halt() {
	w.mu.Lock()
	cancel := w.cancel
	w.cancel = nil
	w.cfg.Mode = "off"
	w.mu.Unlock()
	if cancel != nil {
		close(cancel)
		w.wg.Wait()
	}
	w.achieved.Store(0)
}

func (w *workload) meter(cancel chan struct{}) {
	defer w.wg.Done()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	last := w.ops.Load()
	for {
		select {
		case <-cancel:
			return
		case <-t.C:
			now := w.ops.Load()
			w.achieved.Store(now - last)
			last = now
		}
	}
}

func (w *workload) run(cfg workloadConfig, cancel chan struct{}) {
	defer w.wg.Done()
	rng := rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 0xA57A17))
	value := func(n uint64) []byte {
		b := make([]byte, cfg.ValueSize)
		copy(b, fmt.Sprintf("v%d ", n))
		for i := range b {
			if b[i] == 0 {
				b[i] = '.'
			}
		}
		return b
	}
	key := func(i int) []byte { return []byte(fmt.Sprintf("k%06d", i)) }

	const tick = 10 * time.Millisecond
	t := time.NewTicker(tick)
	defer t.Stop()
	var owed float64
	for {
		select {
		case <-cancel:
			return
		case <-t.C:
		}
		owed += float64(cfg.Rate) * tick.Seconds()
		// A slow disk must not build an unbounded backlog that then lands as a
		// burst. What cannot be done in about a tenth of a second is forgiven.
		if max := float64(cfg.Rate) / 10; owed > max && max >= 1 {
			owed = max
		}
		for ; owed >= 1; owed-- {
			select {
			case <-cancel:
				return
			default:
			}
			n := w.ops.Add(1)
			var err error
			switch cfg.Mode {
			case "write":
				err = w.srv.put(key(rng.IntN(cfg.Keys)), value(n))
			case "sequential":
				err = w.srv.put(key(int(w.seqNext.Add(1)-1)), value(n))
			case "churn":
				// A small hot set, overwritten constantly: every flush carries
				// another copy of the same keys. This is the pile that
				// compaction exists to clear.
				hot := cfg.Keys / 20
				if hot < 8 {
					hot = 8
				}
				err = w.srv.put(key(rng.IntN(hot)), value(n))
			case "delete":
				if rng.IntN(3) == 0 {
					err = w.srv.put(key(rng.IntN(cfg.Keys)), value(n))
				} else {
					err = w.srv.del(key(rng.IntN(cfg.Keys)))
				}
			case "read":
				// Half the reads are for keys that were never written, which
				// is what gives the Bloom filters something to do.
				w.srv.get(key(rng.IntN(cfg.Keys * 2)))
			case "mixed":
				switch r := rng.IntN(10); {
				case r < 5:
					w.srv.get(key(rng.IntN(cfg.Keys + cfg.Keys/4)))
				case r < 9:
					err = w.srv.put(key(rng.IntN(cfg.Keys)), value(n))
				default:
					err = w.srv.del(key(rng.IntN(cfg.Keys)))
				}
			}
			if err != nil {
				w.errs.Add(1)
			}
		}
	}
}
