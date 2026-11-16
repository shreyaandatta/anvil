package events

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The rule the whole package exists for: a full buffer drops, it never blocks.
func TestEmitNeverBlocksWhenFull(t *testing.T) {
	b := NewBus(4)
	done := make(chan struct{})
	go func() {
		for i := 0; i < 10_000; i++ {
			b.Emit(Event{Kind: WALAppend, Seq: uint64(i)})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Emit blocked on a full buffer; instrumentation is in the hot path")
	}
	if got := b.Emitted(); got != 4 {
		t.Errorf("emitted = %d, want 4 (the buffer size)", got)
	}
	if got := b.Dropped(); got != 10_000-4 {
		t.Errorf("dropped = %d, want %d", got, 10_000-4)
	}
}

func TestNilBusIsANoOp(t *testing.T) {
	var b *Bus
	b.Emit(Event{Kind: WALAppend})
	b.Close()
	if b.Enabled() || b.Dropped() != 0 || b.Emitted() != 0 || b.C() != nil {
		t.Fatal("nil bus should be inert")
	}
}

func TestClosedBusDropsSilently(t *testing.T) {
	b := NewBus(8)
	b.Close()
	b.Emit(Event{Kind: WALAppend})
	if b.Enabled() || b.Emitted() != 0 {
		t.Fatal("closed bus accepted an event")
	}
}

func TestEmitStampsTime(t *testing.T) {
	b := NewBus(1)
	b.Emit(Event{Kind: Read})
	if e := <-b.C(); e.Time.IsZero() {
		t.Fatal("event has no timestamp")
	}
}

func TestServerStreamsNDJSON(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "ev.sock")
	b := NewBus(64)
	srv, err := ListenUnix(sock, b)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// The client registers asynchronously; keep emitting until one arrives.
	got := make(chan Event, 1)
	go func() {
		sc := bufio.NewScanner(conn)
		if sc.Scan() {
			var e Event
			if json.Unmarshal(sc.Bytes(), &e) == nil {
				got <- e
			}
		}
	}()
	deadline := time.After(3 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case e := <-got:
			if e.Kind != SSTableCreated || e.Table != "000001.sst" {
				t.Fatalf("got %+v", e)
			}
			return
		case <-tick.C:
			b.Emit(Event{Kind: SSTableCreated, Table: "000001.sst"})
		case <-deadline:
			t.Fatal("no event reached the client")
		}
	}
}

// Unix socket paths are limited to ~104 bytes on macOS, and t.TempDir can be
// longer than that.
func shortTempDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "anvil-ev-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}
