package audit

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/inferplane/inferplane/internal/metrics"
)

type failedBatchSink struct{ flakySink }

func (*failedBatchSink) WriteBatch([][]byte) error { return errTestFail }

func TestRequiredSinkFailureCountsRecords(t *testing.T) {
	for name, tc := range map[string]struct {
		sink Sink
		want int64
	}{
		"ambiguous batch":           {&failedBatchSink{}, 3},
		"partial individual writes": {&flakySink{failFirst: 2}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			w, err := NewWriter("test", filepath.Join(t.TempDir(), "wal"), []Sink{tc.sink})
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			m := metrics.New()
			w.SetMetrics(m)
			before := WriteFailuresTotal()
			buffered := BufferedRecords()
			w.writeBatch(make([]queuedRecord, 3))
			if got := WriteFailuresTotal() - before; got != tc.want {
				t.Fatalf("failed writes = %d, want %d", got, tc.want)
			}
			if got := BufferedRecords() - buffered; got != tc.want {
				t.Fatalf("buffered failures = %d, want %d", got, tc.want)
			}
			if w.pending != 3 {
				t.Fatalf("retained records = %d, want 3", w.pending)
			}
			families, err := m.Registry().Gather()
			if err != nil {
				t.Fatal(err)
			}
			for _, family := range families {
				if family.GetName() == "inferplane_audit_write_failures_total" {
					if got := family.Metric[0].Counter.GetValue(); got != float64(tc.want) {
						t.Fatalf("failure metric = %v, want %d", got, tc.want)
					}
					return
				}
			}
			t.Fatal("missing failure metric")
		})
	}
}

type batchProbe struct {
	started chan struct{}
	release chan struct{}
	sizes   []int
	path    string
}

func (s *batchProbe) Name() string         { return "batch" }
func (s *batchProbe) Required() bool       { return true }
func (s *batchProbe) Close() error         { return nil }
func (s *batchProbe) Write(b []byte) error { return s.WriteBatch([][]byte{b}) }
func (s *batchProbe) WriteBatch(lines [][]byte) error {
	s.sizes = append(s.sizes, len(lines))
	if len(s.sizes) == 1 {
		close(s.started)
		<-s.release
	}
	raw, err := os.ReadFile(s.path)
	if err != nil || len(raw) == 0 {
		return errTestFail
	}
	return nil
}

func TestWriterGroupsQueuedRecordsBeforeDurableAck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wal")
	s := &batchProbe{started: make(chan struct{}), release: make(chan struct{}), path: path}
	w, err := NewWriter("batch", path, []Sink{s})
	if err != nil {
		t.Fatal(err)
	}
	w.Append(Record{Event: "first"})
	<-s.started
	for range 128 {
		w.Append(Record{Event: "queued"})
	}
	close(s.release)
	if err := w.AppendDurable(context.Background(), Record{Event: "durable"}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, n := range s.sizes {
		total += n
	}
	if total != 130 || len(s.sizes) >= 10 {
		t.Fatalf("records were not grouped: %v", s.sizes)
	}
	if raw, err := os.ReadFile(path); err != nil || len(raw) != 0 {
		t.Fatalf("acknowledged spool not reclaimed: %d %v", len(raw), err)
	}
}
