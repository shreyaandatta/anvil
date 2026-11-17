// Command anvil-viz runs an Anvil store with a live visualizer attached.
//
//	go run ./cmd/anvil-viz
//	open http://127.0.0.1:7077
//
// It opens a store, serves a web page, and streams the engine's events to it.
// The page can write, read, delete, flush and run a workload, so you can watch
// the memtable fill, flushes land as SSTables and Bloom filters turn reads away.
//
// The store it opens is a real one. The memtable limit defaults to 32 KB here,
// far below the engine's 4 MB default, only so that flushes happen often enough
// to watch.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/shreyaandatta/anvil"
	"github.com/shreyaandatta/anvil/events"
	"github.com/shreyaandatta/anvil/internal/vizui"
)

func main() {
	dir := flag.String("dir", "./anvil-viz-data", "store directory")
	addr := flag.String("addr", "127.0.0.1:7077", "address to serve the visualizer on")
	memtable := flag.Int64("memtable", 32<<10, "memtable flush threshold in bytes (small, so flushes are frequent enough to watch)")
	sync := flag.Bool("sync", true, "fsync every write (the durability contract)")
	flag.Parse()

	opts := anvil.DefaultOptions()
	opts.Sync = *sync
	opts.MemtableSize = *memtable
	opts.Events = events.NewBus(1 << 16)

	srv, err := newServer(*dir, opts)
	if err != nil {
		log.Fatalf("anvil-viz: %v", err)
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("anvil-viz: %v", err)
	}
	httpSrv := &http.Server{Handler: srv.routes(), ReadHeaderTimeout: 5 * time.Second}

	fmt.Printf("anvil-viz · store %s · sync %v · memtable %d bytes\n", *dir, opts.Sync, opts.MemtableSize)
	fmt.Printf("open http://%s\n", ln.Addr())

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-stop
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		httpSrv.Shutdown(ctx)
	}()

	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Printf("anvil-viz: %v", err)
	}
	srv.close()
}

type server struct {
	dir string

	// mu guards the store pointer. Operations hold it for reading; a restart
	// or reset holds it for writing, so it waits for operations in flight.
	mu    sync.RWMutex
	store *anvil.Store
	opts  anvil.Options

	bus *events.Bus
	hub *hub
	wl  *workload

	compaction bool // whether this build of the engine implements Compact

	logical atomic.Uint64 // key+value bytes the user asked to write, this session
	started time.Time

	// The live key count costs a full merge, so it is computed at most every
	// couple of seconds and only when the store has changed.
	liveMu    sync.Mutex
	liveAt    time.Time
	liveSeq   uint64
	liveKeys  int
	liveBytes int64
	liveKnown bool
}

func newServer(dir string, opts anvil.Options) (*server, error) {
	s := &server{dir: dir, opts: opts, bus: opts.Events, started: time.Now()}
	s.compaction = compactionImplemented()
	st, err := anvil.Open(dir, opts)
	if err != nil {
		return nil, err
	}
	s.store = st
	s.hub = newHub(s.bus)
	s.wl = &workload{srv: s, cfg: workloadConfig{Mode: "off", Rate: 200, Keys: 2000, ValueSize: 64}}
	return s, nil
}

// compactionImplemented asks a throwaway empty store, so that finding out has
// no effect on the real one.
func compactionImplemented() bool {
	tmp, err := os.MkdirTemp("", "anvil-probe-")
	if err != nil {
		return false
	}
	defer os.RemoveAll(tmp)
	st, err := anvil.Open(tmp, anvil.Options{})
	if err != nil {
		return false
	}
	defer st.Close()
	return !errors.Is(st.Compact(), anvil.ErrNotImplemented)
}

func (s *server) close() {
	s.wl.stop()
	s.mu.Lock()
	s.store.Close()
	s.mu.Unlock()
	s.hub.close()
}

// ---------------------------------------------------------------- store ops

func (s *server) put(key, value []byte) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.store.Put(key, value); err != nil {
		return err
	}
	s.logical.Add(uint64(len(key) + len(value)))
	return nil
}

func (s *server) del(key []byte) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.store.Delete(key); err != nil {
		return err
	}
	s.logical.Add(uint64(len(key)))
	return nil
}

func (s *server) get(key []byte) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.store.Get(key)
}

// reopen closes the store and opens it again, optionally wiping it first.
//
// Close does not flush the memtable, so whatever was buffered comes back by
// replaying the write-ahead log. That is the same recovery path a crash takes.
func (s *server) reopen(change func(*anvil.Options), wipe bool) error {
	s.wl.stop()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.store.Close(); err != nil {
		log.Printf("anvil-viz: close: %v", err)
	}
	if wipe {
		// Only the engine's own files. The directory may hold other things.
		ents, _ := os.ReadDir(s.dir)
		for _, e := range ents {
			n := e.Name()
			if n == anvil.WALFile || strings.HasSuffix(n, ".sst") || strings.HasSuffix(n, ".sst.tmp") {
				os.Remove(filepath.Join(s.dir, n))
			}
		}
		s.wl.seqNext.Store(0)
	}
	if change != nil {
		change(&s.opts)
	}
	st, err := anvil.Open(s.dir, s.opts)
	if err != nil {
		return err
	}
	s.store = st
	s.liveMu.Lock()
	s.liveKnown = false
	s.liveMu.Unlock()
	return nil
}

// ---------------------------------------------------------------- http

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/state", s.handleState)
	mux.HandleFunc("GET /api/events", s.handleEvents)
	mux.HandleFunc("POST /api/op", s.handleOp)
	mux.HandleFunc("POST /api/scan", s.handleScan)
	mux.HandleFunc("POST /api/flush", s.handleFlush)
	mux.HandleFunc("POST /api/compact", s.handleCompact)
	mux.HandleFunc("POST /api/restart", s.handleRestart)
	mux.HandleFunc("POST /api/reset", s.handleReset)
	mux.HandleFunc("POST /api/workload", s.handleWorkload)

	ui := vizui.FS()
	files := http.FileServer(http.FS(ui))
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		// Asset names are not hashed (see viz/vite.config.ts), so nothing may
		// be cached across a rebuild. On localhost that costs nothing.
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path != "/" {
			if _, err := fs.Stat(ui, strings.TrimPrefix(r.URL.Path, "/")); err != nil {
				http.NotFound(w, r)
				return
			}
		}
		files.ServeHTTP(w, r)
	})
	return sameOrigin(mux)
}

// sameOrigin refuses writes that come from another site. The server listens on
// localhost, and without this any web page open in the same browser could post
// to it.
func sameOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if o := r.Header.Get("Origin"); o != "" {
				host := strings.TrimPrefix(strings.TrimPrefix(o, "http://"), "https://")
				if host != r.Host && !devOrigin(host) {
					http.Error(w, "cross-origin request refused", http.StatusForbidden)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// devOrigin allows the Vite dev server, which proxies /api here.
func devOrigin(host string) bool {
	return host == "localhost:5181" || host == "127.0.0.1:5181"
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]any{"error": err.Error()})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		fail(w, http.StatusBadRequest, fmt.Errorf("bad request body: %w", err))
		return false
	}
	return true
}

type stateResponse struct {
	Dir        string `json:"dir"`
	Sync       bool   `json:"sync"`
	MemLimit   int64  `json:"memLimit"`
	Compaction bool   `json:"compaction"`
	Uptime     int64  `json:"uptimeMs"`

	MemKeys  int    `json:"memKeys"`
	MemBytes int64  `json:"memBytes"`
	WALBytes int64  `json:"walBytes"`
	SSTBytes int64  `json:"sstBytes"`
	Seq      uint64 `json:"seq"`
	Flushes  int    `json:"flushes"`

	Tables []anvil.TableInfo `json:"tables"`
	Mem    []anvil.MemEntry  `json:"mem,omitempty"`

	LiveKeys  int   `json:"liveKeys"`  // -1 when not known yet
	LiveBytes int64 `json:"liveBytes"` // key+value bytes of the live data

	Logical       uint64                 `json:"logicalBytes"`
	Counts        map[events.Kind]uint64 `json:"counts"`
	Totals        totals                 `json:"totals"`
	EventsDropped uint64                 `json:"eventsDropped"`
	ViewerDropped uint64                 `json:"viewerDropped"`

	Workload workloadState `json:"workload"`
}

type workloadState struct {
	workloadConfig
	Achieved uint64 `json:"achieved"`
	Ops      uint64 `json:"ops"`
	Errors   uint64 `json:"errors"`
}

func (s *server) handleState(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	st := s.store.Stats()
	tables, err := s.store.Tables()
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	counts, tot := s.hub.snapshot()
	resp := stateResponse{
		Dir:        s.dir,
		Sync:       s.opts.Sync,
		MemLimit:   s.store.MemtableLimit(),
		Compaction: s.compaction,
		Uptime:     time.Since(s.started).Milliseconds(),

		MemKeys:  st.MemKeys,
		MemBytes: st.MemBytes,
		WALBytes: st.WALBytes,
		SSTBytes: st.SSTBytes,
		Seq:      st.Seq,
		Flushes:  st.Flushes,
		Tables:   tables,

		Logical:       s.logical.Load(),
		Counts:        counts,
		Totals:        tot,
		EventsDropped: st.EventsDropped,
		ViewerDropped: s.hub.viewerDropped.Load(),

		Workload: workloadState{
			workloadConfig: s.wl.config(),
			Achieved:       s.wl.achieved.Load(),
			Ops:            s.wl.ops.Load(),
			Errors:         s.wl.errs.Load(),
		},
	}
	if r.URL.Query().Get("mem") == "1" {
		resp.Mem = s.store.MemEntries(5000)
	}
	resp.LiveKeys, resp.LiveBytes = s.live(st.Seq, tables)
	writeJSON(w, http.StatusOK, resp)
}

// live returns the number of live keys and their size, recomputing at most
// every two seconds. It gives up on stores too large to merge on a timer.
func (s *server) live(seq uint64, tables []anvil.TableInfo) (int, int64) {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if s.liveKnown && (seq == s.liveSeq || time.Since(s.liveAt) < 2*time.Second) {
		return s.liveKeys, s.liveBytes
	}
	entries := 0
	for _, t := range tables {
		entries += t.Entries
	}
	if entries > 2_000_000 {
		return -1, 0
	}
	var keys int
	var bytes int64
	if err := s.store.Scan(nil, nil, func(k, v []byte) bool {
		keys++
		bytes += int64(len(k) + len(v))
		return true
	}); err != nil {
		return -1, 0
	}
	s.liveKeys, s.liveBytes, s.liveSeq, s.liveAt, s.liveKnown = keys, bytes, seq, time.Now(), true
	return keys, bytes
}

// handleEvents streams engine events to one browser as server-sent events.
//
// Events are sent in batches: whatever has queued up since the last write goes
// out as one JSON array. At a few thousand events a second, one message per
// event would spend more time framing than sending.
func (s *server) handleEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, ": connected\n\n")
	fl.Flush()

	c := s.hub.subscribe()
	defer s.hub.unsubscribe(c)

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	batch := make([]events.Event, 0, 512)
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.hub.done:
			return
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			fl.Flush()
		case e := <-c.q:
			batch = append(batch[:0], e)
		drain:
			for len(batch) < cap(batch) {
				select {
				case e := <-c.q:
					batch = append(batch, e)
				default:
					break drain
				}
			}
			buf, err := json.Marshal(batch)
			if err != nil {
				return
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", buf); err != nil {
				return
			}
			fl.Flush()
			// A short pause lets the next batch fill, which caps the message
			// rate at about 60 a second however fast the store is going.
			select {
			case <-r.Context().Done():
				return
			case <-time.After(16 * time.Millisecond):
			}
		}
	}
}

type opRequest struct {
	Op    string `json:"op"`
	Key   string `json:"key"`
	Value string `json:"value"`
}

func (s *server) handleOp(w http.ResponseWriter, r *http.Request) {
	var req opRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Key == "" {
		fail(w, http.StatusBadRequest, errors.New("a key is required"))
		return
	}
	start := time.Now()
	switch req.Op {
	case "put":
		if err := s.put([]byte(req.Key), []byte(req.Value)); err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "micros": time.Since(start).Microseconds()})
	case "del":
		if err := s.del([]byte(req.Key)); err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "micros": time.Since(start).Microseconds()})
	case "get":
		v, err := s.get([]byte(req.Key))
		micros := time.Since(start).Microseconds()
		if errors.Is(err, anvil.ErrNotFound) {
			writeJSON(w, http.StatusOK, map[string]any{"found": false, "micros": micros})
			return
		}
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"found": true, "value": string(v), "micros": micros})
	default:
		fail(w, http.StatusBadRequest, fmt.Errorf("unknown op %q", req.Op))
	}
}

func (s *server) handleScan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Start string `json:"start"`
		End   string `json:"end"`
		Limit int    `json:"limit"`
	}
	if !decode(w, r, &req) {
		return
	}
	req.Limit = clamp(req.Limit, 1, 500)
	type pair struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	pairs := []pair{}
	more := false
	var start, end []byte
	if req.Start != "" {
		start = []byte(req.Start)
	}
	if req.End != "" {
		end = []byte(req.End)
	}
	began := time.Now()
	s.mu.RLock()
	err := s.store.Scan(start, end, func(k, v []byte) bool {
		if len(pairs) == req.Limit {
			more = true
			return false
		}
		if len(v) > 200 {
			v = v[:200]
		}
		pairs = append(pairs, pair{string(k), string(v)})
		return true
	})
	s.mu.RUnlock()
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pairs": pairs, "more": more, "micros": time.Since(began).Microseconds()})
}

func (s *server) handleFlush(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	err := s.store.Flush()
	s.mu.RUnlock()
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleCompact(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	s.mu.RLock()
	err := s.store.Compact()
	s.mu.RUnlock()
	if errors.Is(err, anvil.ErrNotImplemented) {
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"error":          "Compaction is not written yet. It is the next piece of the engine.",
			"notImplemented": true,
		})
		return
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "micros": time.Since(start).Microseconds()})
}

func (s *server) handleRestart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Sync     *bool  `json:"sync"`
		Memtable *int64 `json:"memtable"`
	}
	if r.ContentLength != 0 && !decode(w, r, &req) {
		return
	}
	err := s.reopen(func(o *anvil.Options) {
		if req.Sync != nil {
			o.Sync = *req.Sync
		}
		if req.Memtable != nil && *req.Memtable >= 1024 && *req.Memtable <= 64<<20 {
			o.MemtableSize = *req.Memtable
		}
	}, false)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleReset(w http.ResponseWriter, r *http.Request) {
	if err := s.reopen(nil, true); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleWorkload(w http.ResponseWriter, r *http.Request) {
	var cfg workloadConfig
	if !decode(w, r, &cfg) {
		return
	}
	s.wl.set(cfg)
	writeJSON(w, http.StatusOK, s.wl.config())
}
