package mqtt

import (
	"bufio"
	"bytes"
	"io"
	"testing"

	"github.com/huyangv/vmqant/conf"
)

// These tests drive the writer synchronously so queue and buffer ownership
// can be inspected at batch boundaries without racing the flusher.
func drainPublishes(t testing.TB, q *PackQueue) {
	t.Helper()
	select {
	case <-q.ready:
	default:
		t.Fatal("missing writer wakeup")
	}
	if err := q.writeBatch(q.pending); err != nil {
		t.Fatal(err)
	}
	q.pending = q.pending[:0]
}

func TestWriteMsgPoolOwnership(t *testing.T) {
	c := NewClient(conf.Mqtt{}, nil, nil, bufio.NewWriter(io.Discard), nil, 45, 65535)
	topic := "external"
	body := []byte("shared")
	external := GetPubPack(0, 0, 42, &topic, body)
	if err := c.queue.WritePack(external); err != nil {
		t.Fatal(err)
	}
	c.curr_id.Store(65534)
	for i, tc := range []struct {
		size   int
		bucket uint8
	}{
		{1, 1}, {7, 3}, {8, 4}, {1023, 10}, {1024, 11},
		{32767, 15}, {32768, 16}, {65535, 16},
		{0, 0}, {65536, 0}, {65537, 0},
	} {
		if err := c.WriteMsg("game/push", make([]byte, tc.size)); err != nil {
			t.Fatal(err)
		}
		p := c.queue.pending[i+1]
		pub := p.variable.(*Publish)
		wantID := i
		if i == 0 {
			wantID = 65535
		}
		if p.poolIndex != tc.bucket || pub.mid != wantID {
			t.Fatalf("size %d: bucket=%d mid=%d, want %d and %d", tc.size, p.poolIndex, pub.mid, tc.bucket, wantID)
		}
	}
	// No other sender runs here. Check the released reference before any
	// subsequent WriteMsg can acquire this packet.
	pooled := c.queue.pending[1].variable.(*Publish)
	drainPublishes(t, c.queue)
	if pooled.topic_name != nil {
		t.Fatal("pooled packet retained the previous topic")
	}
	pub := external.variable.(*Publish)
	if external.poolIndex != 0 || pub.topic_name != &topic || pub.mid != 42 || string(body) != "shared" {
		t.Fatal("writer recycled a caller-supplied publish")
	}
}

func TestWriteMsgReusesAllocations(t *testing.T) {
	c := NewClient(conf.Mqtt{}, nil, nil, bufio.NewWriter(io.Discard), nil, 45, 65535)
	body := make([]byte, 2048)
	// Compare the same payload and encoder. sync.Pool may discard individual
	// entries, so compare steady-state allocations instead of pointer identity.
	measure := func(send func(string, []byte) error) float64 {
		return testing.AllocsPerRun(512, func() {
			if err := send("game/push", body); err != nil {
				t.Fatal(err)
			}
			drainPublishes(t, c.queue)
		})
	}
	cloned := measure(func(topic string, msg []byte) error {
		return c.queue.WritePack(GetPubPack(0, 0, c.getOnlineMsgId(), &topic, bytes.Clone(msg)))
	})
	var last *Pack
	var buffer *byte
	pooled := measure(func(topic string, msg []byte) error {
		if err := c.WriteMsg(topic, msg); err != nil {
			return err
		}
		// A cache hit must also reuse the backing array for equal-sized bodies.
		p := c.queue.pending[0]
		first := &p.variable.(*Publish).msg[0]
		if p == last && first != buffer {
			t.Fatal("reused the packet but allocated a new payload")
		}
		last, buffer = p, first
		return nil
	})
	t.Logf("allocations per publish: WriteMsg=%g, fresh packet and copy=%g", pooled, cloned)
	if pooled >= cloned {
		t.Fatal("no allocation savings after warmup")
	}
}

func BenchmarkWriteMsgBacklog(b *testing.B) {
	for _, tc := range []struct {
		name         string
		warm, queued int
	}{
		{"steady", 2048, 2048},
		{"same-bucket", 65535, 32768},
		{"cross-bucket", 65535, 32767},
	} {
		b.Run(tc.name, func(b *testing.B) {
			const batchSize = 32
			c := NewClient(conf.Mqtt{}, nil, nil, bufio.NewWriter(io.Discard), nil, 45, 65535)
			body := make([]byte, tc.warm)
			enqueue := func(size int) {
				for range batchSize {
					if err := c.WriteMsg("game/push", body[:size]); err != nil {
						b.Fatal(err)
					}
				}
			}
			var capacity int64
			b.ReportAllocs()
			b.SetBytes(int64(batchSize * (tc.warm + tc.queued)))
			for b.Loop() {
				enqueue(tc.warm)
				drainPublishes(b, c.queue)
				enqueue(tc.queued)
				for _, p := range c.queue.pending {
					capacity += int64(cap(p.variable.(*Publish).msg))
				}
				drainPublishes(b, c.queue)
			}
			b.ReportMetric(float64(capacity)/(float64(b.N)*batchSize*float64(tc.queued)), "cap/payload")
		})
	}
}
