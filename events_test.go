package anvil

import (
	"fmt"
	"testing"

	"github.com/shreyaandatta/anvil/events"
)

func drain(b *events.Bus) []events.Event {
	var out []events.Event
	for {
		select {
		case e := <-b.C():
			out = append(out, e)
		default:
			return out
		}
	}
}

func kinds(evs []events.Event) map[events.Kind]int {
	m := map[events.Kind]int{}
	for _, e := range evs {
		m[e.Kind]++
	}
	return m
}

func TestEventsTraceWritesFlushesAndReads(t *testing.T) {
	bus := events.NewBus(1 << 14)
	opts := tiny()
	opts.Events = bus
	s, err := Open(t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for i := 0; i < 50; i++ {
		if err := s.Put([]byte(fmt.Sprintf("k%03d", i)), []byte("value-value-value")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Delete([]byte("k000")); err != nil {
		t.Fatal(err)
	}
	s.Get([]byte("k001"))
	s.Get([]byte("definitely-absent"))

	evs := drain(bus)
	k := kinds(evs)

	if k[events.WALReplay] != 1 {
		t.Errorf("wal_replay = %d, want 1 (on open)", k[events.WALReplay])
	}
	if k[events.WALAppend] != 51 || k[events.MemtableWrite] != 51 {
		t.Errorf("wal_append=%d memtable_write=%d, want 51 each", k[events.WALAppend], k[events.MemtableWrite])
	}
	st := s.Stats()
	if st.Flushes == 0 {
		t.Fatal("tiny memtable should have flushed")
	}
	if k[events.MemtableFlush] != st.Flushes || k[events.SSTableCreated] != st.Flushes {
		t.Errorf("flush events %d/%d, want %d", k[events.MemtableFlush], k[events.SSTableCreated], st.Flushes)
	}
	if k[events.Read] != 2 {
		t.Errorf("read = %d, want 2", k[events.Read])
	}
	// An absent key against several tables should be turned away by at least
	// one filter; that is the event the visualizer animates.
	if k[events.BloomReject] == 0 {
		t.Error("no bloom_reject for an absent key across several tables")
	}

	var del bool
	for _, e := range evs {
		if e.Kind == events.WALAppend && e.Key == "k000" && e.Op == "del" {
			del = true
		}
		if e.Kind == events.SSTableCreated && (e.Table == "" || e.Bytes == 0) {
			t.Errorf("sstable_created without name or size: %+v", e)
		}
	}
	if !del {
		t.Error("delete was not traced as op=del")
	}
	if st.EventsDropped != 0 {
		t.Errorf("dropped %d with a large buffer", st.EventsDropped)
	}
}

// Nobody reading, buffer of one: writes must still succeed at full speed and
// the losses must be counted rather than hidden.
func TestFullEventBusDropsInsteadOfBlocking(t *testing.T) {
	bus := events.NewBus(1)
	opts := DefaultOptions()
	opts.Sync = false
	opts.Events = bus
	s, err := Open(t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for i := 0; i < 1000; i++ {
		if err := s.Put([]byte(fmt.Sprintf("k%d", i)), []byte("v")); err != nil {
			t.Fatal(err)
		}
	}
	if s.Stats().EventsDropped == 0 {
		t.Fatal("expected dropped events with a 1-slot bus and no reader")
	}
	for i := 0; i < 1000; i++ {
		if !s.Has([]byte(fmt.Sprintf("k%d", i))) {
			t.Fatalf("k%d missing", i)
		}
	}
}

// Compare against BenchmarkPutNoSync. Sync is off so fsync does not drown out
// the instrumentation cost being measured.
func BenchmarkPutNoSyncWithEvents(b *testing.B) {
	bus := events.NewBus(1 << 12)
	stop := make(chan struct{})
	go func() { // a reader that keeps up, like a live visualizer
		for {
			select {
			case <-bus.C():
			case <-stop:
				return
			}
		}
	}()
	defer close(stop)

	opts := DefaultOptions()
	opts.Sync = false
	opts.Events = bus
	s, err := Open(b.TempDir(), opts)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	val := make([]byte, 100)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.Put([]byte(fmt.Sprintf("key%09d", i)), val)
	}
}
