package mqtt

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/huyangv/vmqant/conf"
	"github.com/huyangv/vmqant/network"
)

type testSocket struct {
	network.Conn
	netConn net.Conn
	closes  atomic.Int32
}

func (s *testSocket) SetWriteDeadline(d time.Time) error { return s.netConn.SetWriteDeadline(d) }
func (s *testSocket) SetReadDeadline(d time.Time) error  { return s.netConn.SetReadDeadline(d) }
func (s *testSocket) Close() error                       { s.closes.Add(1); return s.netConn.Close() }

func socketPair(t *testing.T, settings conf.Mqtt) (*Client, *testSocket, net.Conn) {
	t.Helper()
	a, b := net.Pipe()
	socket := &testSocket{netConn: a}
	c := NewClient(settings, nil, bufio.NewReader(a), bufio.NewWriterSize(a, 2048), socket, 45, 65535)
	t.Cleanup(func() { b.Close(); c.queue.Close(nil) })
	if err := b.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return c, socket, b
}

func runWriter(t *testing.T, q *PackQueue) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); q.Flusher() }()
	t.Cleanup(func() { q.Close(nil); waitWriter(t, done) })
	return done
}

func waitWriter(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("writer did not exit")
	}
}

func TestExactBufferFillAndPayloadOwnership(t *testing.T) {
	for _, n := range []int{2047, 2048, 2049, 64 * 1024} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			c, _, b := socketPair(t, conf.Mqtt{})
			const topic = "game/OnWorldInfo"
			header := 5 + len(topic)
			if n >= 16384 {
				header++
			}
			body := bytes.Repeat([]byte{0x55}, n-header)
			want := bytes.Clone(body)
			bufferSize := c.queue.w.Size()
			// Hold off the writer so the two messages must share a batch.
			if err := c.WriteMsg(topic, body); err != nil {
				t.Fatal(err)
			}
			clear(body)
			if err := c.WriteMsg("game/HD_OccupyCell/42", []byte("ok")); err != nil {
				t.Fatal(err)
			}
			runWriter(t, c.queue)
			r := bufio.NewReader(b)
			for i, expected := range [][]byte{want, []byte("ok")} {
				p, err := ReadPack(r, 1<<20)
				if err != nil {
					t.Fatal(err)
				}
				if i == 0 && n == 2048 {
					if size := 1 + len(getRemainingLength(p.length)) + p.length; size != bufferSize {
						t.Fatalf("first frame size = %d, want exact buffer fill of %d", size, bufferSize)
					}
				}
				pub := p.GetVariable().(*Publish)
				if !bytes.Equal(pub.msg, expected) || (i == 1 && *pub.topic_name != "game/HD_OccupyCell/42") {
					t.Fatalf("packet %d corrupted", i)
				}
			}
		})
	}
}

func TestWriteMsgBufferReuse(t *testing.T) {
	paused, _, slowPeer := socketPair(t, conf.Mqtt{})
	active, _, fastPeer := socketPair(t, conf.Mqtt{})
	runWriter(t, active.queue)
	fast := bufio.NewReader(fastPeer)
	check := func(r *bufio.Reader, topic string, n int, value byte) {
		t.Helper()
		p, err := ReadPack(r, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		pub := p.variable.(*Publish)
		if *pub.topic_name != topic || !bytes.Equal(pub.msg, bytes.Repeat([]byte{value}, n)) {
			t.Fatalf("want %s (%d bytes), got %s (%d bytes)", topic, n, *pub.topic_name, len(pub.msg))
		}
	}
	// Reuse the caller's bytes across connections while one queue stays full.
	sizes := []int{1023, 512, 900, 1, 0, 32767, 65535, 32768, 32769, 65536, 65537}
	for i, n := range sizes {
		body := bytes.Repeat([]byte{byte(i + 1)}, n)
		if err := paused.WriteMsg(fmt.Sprintf("slow/%d", i), body); err != nil {
			t.Fatal(err)
		}
		for j := range body {
			body[j] = byte(i + 101)
		}
		topic := fmt.Sprintf("fast/%d", i)
		if err := active.WriteMsg(topic, body); err != nil {
			t.Fatal(err)
		}
		clear(body)
		check(fast, topic, n, byte(i+101))
	}
	runWriter(t, paused.queue)
	slow := bufio.NewReader(slowPeer)
	for i, n := range sizes {
		check(slow, fmt.Sprintf("slow/%d", i), n, byte(i+1))
	}
}

func TestAccumulatedFullBuffers(t *testing.T) {
	c, _, b := socketPair(t, conf.Mqtt{})
	// 4 header bytes + 1 topic byte + 3 message bytes. Every 256 packets fill the buffer.
	for i := 0; i < 2049; i++ {
		if err := c.WriteMsg("a", []byte{byte(i >> 8), byte(i), 3}); err != nil {
			t.Fatal(err)
		}
	}
	runWriter(t, c.queue)
	r := bufio.NewReader(b)
	for i := 0; i < 2049; i++ {
		p, err := ReadPack(r, 16)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(p.variable.(*Publish).msg, []byte{byte(i >> 8), byte(i), 3}) {
			t.Fatalf("wrong packet at %d", i)
		}
	}
}

func TestQueuedBurstSurvivesPausedWriter(t *testing.T) {
	for _, tc := range []struct {
		name        string
		count, size int
	}{
		{"packets", 4200, 3},
		{"bytes", 8, 1 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, peer := socketPair(t, conf.Mqtt{})
			// Reuse one payload while the writer is paused, beyond the old limits.
			body := make([]byte, tc.size)
			for i := range tc.count {
				body[0], body[1], body[len(body)-1] = byte(i>>8), byte(i), 3
				if err := c.WriteMsg("x", body); err != nil {
					t.Fatalf("enqueue %d: %v", i, err)
				}
			}
			clear(body)
			if c.queue.w.Buffered() != 0 || len(c.queue.ready) != 1 {
				t.Fatal("expected one wakeup and no encoding before the writer starts")
			}
			runWriter(t, c.queue)
			r := bufio.NewReader(peer)
			for i := range tc.count {
				p, err := ReadPack(r, tc.size+3)
				if err != nil {
					t.Fatal(err)
				}
				got := p.variable.(*Publish).msg
				if len(got) != tc.size || got[0] != byte(i>>8) || got[1] != byte(i) || got[len(got)-1] != 3 {
					t.Fatalf("wrong packet at %d", i)
				}
			}
		})
	}
}

func TestMaxPackSizeOnlyAppliesToInbound(t *testing.T) {
	c, _, peer := socketPair(t, conf.Mqtt{})
	runWriter(t, c.queue)
	const topic = "game/world"
	// The remaining length includes the topic and its two-byte length.
	limit := c.queue.MaxPackSize
	body := bytes.Repeat([]byte{0x55}, limit+1-2-len(topic))
	if err := c.WriteMsg(topic, body); err != nil {
		t.Fatal(err)
	}
	// A remaining length of 65536 takes three bytes after the first header byte.
	wire := make([]byte, 4+limit+1)
	if _, err := io.ReadFull(peer, wire); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPack(bufio.NewReader(bytes.NewReader(wire)), limit); err == nil {
		t.Fatal("inbound packet above MaxPackSize was accepted")
	}
	p, err := ReadPack(bufio.NewReader(bytes.NewReader(wire)), limit+1)
	if err != nil || !bytes.Equal(p.variable.(*Publish).msg, body) {
		t.Fatalf("outbound publish did not round-trip: %v", err)
	}
}

func TestWriteDeadlineWithLiveReader(t *testing.T) {
	c, s, b := socketPair(t, conf.Mqtt{WriteTimeout: 1})
	// The peer keeps sending heartbeats without reading their replies.
	c.recover = ignorePackets{}
	done := make(chan error, 1)
	go func() { done <- c.Listen_loop() }()
	tick := time.NewTicker(30 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case <-tick.C:
			_, _ = b.Write([]byte{0xc0, 0})
		case err := <-done:
			var netErr net.Error
			if !errors.Is(err, ErrWriteFailed) || !errors.As(err, &netErr) || !netErr.Timeout() || s.closes.Load() != 1 {
				t.Fatalf("write timeout: %v closes=%d", err, s.closes.Load())
			}
			lastID := c.curr_id.Load()
			if err := c.WriteMsg("game/late", []byte("late")); err == nil || c.curr_id.Load() != lastID {
				t.Fatal("stopped listener accepted a push or allocated another message ID")
			}
			return
		case <-deadline:
			t.Fatal("incoming heartbeats extended a stalled write")
		}
	}
}

type ignorePackets struct{}

func (ignorePackets) OnRecover(*Pack) {}

func TestQueuedPublishClosedBeforeFlush(t *testing.T) {
	c, socket, peer := socketPair(t, conf.Mqtt{})
	if err := c.WriteMsg("game/queued", []byte("pending")); err != nil {
		t.Fatal(err)
	}
	// A buffered wakeup can outlive the queue it refers to.
	c.queue.Close(io.EOF)
	waitWriter(t, runWriter(t, c.queue))
	if c.queue.pending != nil || !errors.Is(c.GetError(), io.EOF) || socket.closes.Load() != 1 {
		t.Fatalf("pending=%d cause=%v closes=%d", len(c.queue.pending), c.GetError(), socket.closes.Load())
	}
	if n, err := peer.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("unexpected data after close: n=%d err=%v", n, err)
	}
}

func TestWriteDeadlineSetupFailure(t *testing.T) {
	c, socket, _ := socketPair(t, conf.Mqtt{})
	if err := c.WriteMsg("game/queued", []byte("pending")); err != nil {
		t.Fatal(err)
	}
	// The transport disappears before the writer attempts SetWriteDeadline.
	if err := socket.netConn.Close(); err != nil {
		t.Fatal(err)
	}
	waitWriter(t, runWriter(t, c.queue))
	if err := c.GetError(); !errors.Is(err, ErrWriteFailed) || !errors.Is(err, io.ErrClosedPipe) || c.queue.w.Buffered() != 0 {
		t.Fatalf("cause=%v buffered=%d", err, c.queue.w.Buffered())
	}
}

func TestConcurrentSendsAndClose(t *testing.T) {
	c, s, b := socketPair(t, conf.Mqtt{})
	done := runWriter(t, c.queue)
	go io.Copy(io.Discard, b)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for j := 0; j < 16; j++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range 100 {
				if c.WriteMsg("game/ack", []byte{1}) != nil {
					break
				}
			}
			c.queue.Close(net.ErrClosed)
		}()
	}
	close(start)
	wg.Wait()
	waitWriter(t, done)
	if s.closes.Load() != 1 || !errors.Is(c.GetError(), net.ErrClosed) {
		t.Fatalf("closes=%d err=%v", s.closes.Load(), c.GetError())
	}
	if err := c.WriteMsg("game/ack", nil); err == nil {
		t.Fatal("accepted an enqueue after close")
	}
}

// A short pause must NOT disconnect the player. Verify the queue catches up
// in order and keeps accepting messages after the peer resumes reading.
func TestPausedPeerCatchesUp(t *testing.T) {
	c, _, b := socketPair(t, conf.Mqtt{})
	runWriter(t, c.queue)
	body := make([]byte, 4096)
	reader := bufio.NewReader(b)
	for round := range 3 {
		for i := range 400 {
			body[0], body[1], body[2] = byte(i), byte(i>>8), byte(round)
			if err := c.WriteMsg("push", body); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 400 {
			p, err := ReadPack(reader, 8192)
			if err != nil {
				t.Fatal(err)
			}
			got := p.GetVariable().(*Publish).GetMsg()
			if len(got) != len(body) || got[0] != byte(i) || got[1] != byte(i>>8) || got[2] != byte(round) {
				t.Fatalf("incorrect sequence round=%d packet=%d", round, i)
			}
		}
	}
}

func TestAutoFlushFailureClosesAndKeepsCause(t *testing.T) {
	conn := &flushFailConn{}
	c := NewClient(conf.Mqtt{}, nil, nil, bufio.NewWriterSize(conn, 2048), conn, 45, 65535)
	if err := c.WriteMsg("a", make([]byte, 2042)); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteMsg("b", []byte{1}); err != nil {
		t.Fatal(err)
	}
	waitWriter(t, runWriter(t, c.queue))
	if !conn.closed || conn.writes != 1 || !errors.Is(c.GetError(), ErrWriteFailed) {
		t.Fatalf("closed=%v writes=%d cause=%v", conn.closed, conn.writes, c.GetError())
	}
	c.queue.Close(io.EOF)
	if !errors.Is(c.GetError(), ErrWriteFailed) {
		t.Fatal("read error overwrote the first write error")
	}
}
