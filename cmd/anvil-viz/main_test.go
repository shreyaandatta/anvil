package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/shreyaandatta/anvil"
	"github.com/shreyaandatta/anvil/events"
)

func testServer(t *testing.T) (*server, *httptest.Server) {
	t.Helper()
	opts := anvil.Options{Sync: false, MemtableSize: 2048, Events: events.NewBus(1 << 14)}
	s, err := newServer(t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	t.Cleanup(func() {
		ts.Close()
		s.close()
	})
	return s, ts
}

func call(t *testing.T, ts *httptest.Server, method, path string, body any, out any) int {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	req, _ := http.NewRequest(method, ts.URL+path, &buf)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if out != nil {
		if err := json.NewDecoder(res.Body).Decode(out); err != nil {
			t.Fatalf("%s %s: decode: %v", method, path, err)
		}
	}
	return res.StatusCode
}

func TestOpsAndState(t *testing.T) {
	_, ts := testServer(t)

	if code := call(t, ts, "POST", "/api/op", opRequest{Op: "put", Key: "a", Value: "1"}, nil); code != 200 {
		t.Fatalf("put: %d", code)
	}
	var got struct {
		Found bool
		Value string
	}
	call(t, ts, "POST", "/api/op", opRequest{Op: "get", Key: "a"}, &got)
	if !got.Found || got.Value != "1" {
		t.Fatalf("get a = %+v", got)
	}
	call(t, ts, "POST", "/api/op", opRequest{Op: "del", Key: "a"}, nil)
	call(t, ts, "POST", "/api/op", opRequest{Op: "get", Key: "a"}, &got)
	if got.Found {
		t.Fatal("deleted key still found")
	}
	if code := call(t, ts, "POST", "/api/op", opRequest{Op: "put"}, nil); code != 400 {
		t.Fatalf("put with no key: %d, want 400", code)
	}

	call(t, ts, "POST", "/api/op", opRequest{Op: "put", Key: "b", Value: "2"}, nil)
	call(t, ts, "POST", "/api/flush", nil, nil)
	call(t, ts, "POST", "/api/op", opRequest{Op: "put", Key: "c", Value: "3"}, nil)

	var st stateResponse
	call(t, ts, "GET", "/api/state?mem=1", nil, &st)
	if len(st.Tables) != 1 || st.Tables[0].First != "a" || st.Tables[0].Last != "b" || st.Tables[0].Tombstones != 1 {
		t.Fatalf("tables = %+v", st.Tables)
	}
	if st.MemKeys != 1 || len(st.Mem) != 1 || st.Mem[0].Key != "c" {
		t.Fatalf("memtable = %d keys, %+v", st.MemKeys, st.Mem)
	}
	if st.LiveKeys != 2 {
		t.Fatalf("live keys = %d, want 2", st.LiveKeys)
	}
	if st.Workload.Mode != "off" {
		t.Fatalf("idle workload mode = %q, want off", st.Workload.Mode)
	}

	var scan struct {
		Pairs []struct{ Key, Value string }
		More  bool
	}
	call(t, ts, "POST", "/api/scan", map[string]any{"start": "b", "limit": 1}, &scan)
	if len(scan.Pairs) != 1 || scan.Pairs[0].Key != "b" || !scan.More {
		t.Fatalf("scan = %+v", scan)
	}
}

// A restart must bring unflushed writes back from the log, and a reset must
// leave nothing.
func TestRestartRecoversAndResetWipes(t *testing.T) {
	_, ts := testServer(t)
	call(t, ts, "POST", "/api/op", opRequest{Op: "put", Key: "kept", Value: "v"}, nil)

	if code := call(t, ts, "POST", "/api/restart", map[string]any{"sync": true}, nil); code != 200 {
		t.Fatalf("restart: %d", code)
	}
	var got struct{ Found bool }
	call(t, ts, "POST", "/api/op", opRequest{Op: "get", Key: "kept"}, &got)
	if !got.Found {
		t.Fatal("an unflushed write did not survive a restart")
	}
	var st stateResponse
	call(t, ts, "GET", "/api/state", nil, &st)
	if !st.Sync {
		t.Fatal("restart did not apply sync=true")
	}

	call(t, ts, "POST", "/api/flush", nil, nil)
	call(t, ts, "POST", "/api/reset", nil, nil)
	call(t, ts, "GET", "/api/state", nil, &st)
	if len(st.Tables) != 0 || st.MemKeys != 0 || st.LiveKeys != 0 {
		t.Fatalf("after reset: %d tables, %d buffered, %d live", len(st.Tables), st.MemKeys, st.LiveKeys)
	}
}

func TestCompactReportsNotImplemented(t *testing.T) {
	s, ts := testServer(t)
	if s.compaction {
		t.Skip("compaction is implemented")
	}
	var body struct{ NotImplemented bool }
	if code := call(t, ts, "POST", "/api/compact", nil, &body); code != http.StatusNotImplemented || !body.NotImplemented {
		t.Fatalf("compact: %d %+v", code, body)
	}
}

func TestCrossOriginWritesRefused(t *testing.T) {
	_, ts := testServer(t)
	req, _ := http.NewRequest("POST", ts.URL+"/api/flush", nil)
	req.Header.Set("Origin", "http://evil.example")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST: %d, want 403", res.StatusCode)
	}
}

// Changing the workload from several requests at once must leave exactly one
// generator, and stopping must leave none. An earlier version could start two
// and only ever stop one.
func TestConcurrentWorkloadChangesLeaveNoStrayGenerator(t *testing.T) {
	s, _ := testServer(t)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			mode := "write"
			if i%2 == 0 {
				mode = "mixed"
			}
			s.wl.set(workloadConfig{Mode: mode, Rate: 2000, Keys: 100, ValueSize: 16})
		}(i)
	}
	wg.Wait()
	time.Sleep(50 * time.Millisecond)
	s.wl.stop()

	before := s.wl.ops.Load()
	if before == 0 {
		t.Fatal("the workload never ran")
	}
	time.Sleep(150 * time.Millisecond)
	if after := s.wl.ops.Load(); after != before {
		t.Fatalf("%d operations ran after stop: a generator was left running", after-before)
	}
}

func TestEventStreamDeliversBatches(t *testing.T) {
	_, ts := testServer(t)
	res, err := http.Get(ts.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	time.Sleep(20 * time.Millisecond) // let the handler subscribe
	call(t, ts, "POST", "/api/op", opRequest{Op: "put", Key: "seen", Value: "v"}, nil)

	found := make(chan bool, 1)
	go func() {
		buf := make([]byte, 0, 4096)
		chunk := make([]byte, 1024)
		for {
			n, err := res.Body.Read(chunk)
			buf = append(buf, chunk[:n]...)
			if bytes.Contains(buf, []byte(`"kind":"wal_append"`)) && bytes.Contains(buf, []byte(`"key":"seen"`)) {
				found <- true
				return
			}
			if err != nil {
				found <- false
				return
			}
		}
	}()
	select {
	case ok := <-found:
		if !ok {
			t.Fatal("stream ended without the write")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the write never reached the event stream")
	}
}
