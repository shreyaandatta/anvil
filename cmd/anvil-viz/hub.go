package main

import (
	"strings"
	"sync"
	"sync/atomic"

	"github.com/shreyaandatta/anvil/events"
)

// hub reads the engine's event bus and fans it out to every connected browser.
//
// It keeps the engine's rule: nothing here may make a write wait. Each browser
// has its own bounded queue, and a browser that falls behind loses events
// rather than slowing the others or the store.
type hub struct {
	bus  *events.Bus
	done chan struct{}
	wg   sync.WaitGroup

	mu      sync.Mutex
	clients map[*client]struct{}

	viewerDropped atomic.Uint64

	// Totals since the server started, counted before fan-out, so they stay
	// right even when a browser drops events.
	cmu    sync.Mutex
	counts map[events.Kind]uint64
	extra  totals
}

// totals are sums the visualizer's charts are built from.
type totals struct {
	WALBytes       uint64 `json:"walBytes"`       // bytes appended to the log
	SSTBytes       uint64 `json:"sstBytes"`       // bytes written into tables, flushes and compactions
	ReadsMemtable  uint64 `json:"readsMemtable"`  // gets answered by the memtable
	ReadsTable     uint64 `json:"readsTable"`     // gets answered by a table
	ReadsMiss      uint64 `json:"readsMiss"`      // gets that found nothing anywhere
	ReadsTombstone uint64 `json:"readsTombstone"` // gets ended by a tombstone
}

type client struct {
	q chan events.Event
}

func newHub(bus *events.Bus) *hub {
	h := &hub{
		bus:     bus,
		done:    make(chan struct{}),
		clients: map[*client]struct{}{},
		counts:  map[events.Kind]uint64{},
	}
	h.wg.Add(1)
	go h.pump()
	return h
}

func (h *hub) pump() {
	defer h.wg.Done()
	for {
		select {
		case <-h.done:
			return
		case e := <-h.bus.C():
			h.count(e)
			h.mu.Lock()
			for c := range h.clients {
				select {
				case c.q <- e:
				default:
					h.viewerDropped.Add(1)
				}
			}
			h.mu.Unlock()
		}
	}
}

func (h *hub) count(e events.Event) {
	h.cmu.Lock()
	defer h.cmu.Unlock()
	h.counts[e.Kind]++
	switch e.Kind {
	case events.WALAppend:
		h.extra.WALBytes += uint64(e.Bytes)
	case events.SSTableCreated:
		h.extra.SSTBytes += uint64(e.Bytes)
	case events.Read:
		switch {
		case e.Op == "del":
			h.extra.ReadsTombstone++
		case e.Detail == "memtable":
			h.extra.ReadsMemtable++
		case strings.HasSuffix(e.Detail, ".sst"):
			h.extra.ReadsTable++
		default:
			h.extra.ReadsMiss++
		}
	}
}

func (h *hub) snapshot() (map[events.Kind]uint64, totals) {
	h.cmu.Lock()
	defer h.cmu.Unlock()
	out := make(map[events.Kind]uint64, len(h.counts))
	for k, v := range h.counts {
		out[k] = v
	}
	return out, h.extra
}

func (h *hub) subscribe() *client {
	c := &client{q: make(chan events.Event, 8192)}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	return c
}

func (h *hub) unsubscribe(c *client) {
	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
}

func (h *hub) close() {
	close(h.done)
	h.wg.Wait()
}
