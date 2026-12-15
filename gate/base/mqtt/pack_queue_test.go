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
			before, _, _ := WriteStats()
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
				pub := p.GetVariable().(*Publish)
				if !bytes.Equal(pub.msg, expected) || (i == 1 && *pub.topic_name != "game/HD_OccupyCell/42") {
					t.Fatalf("packet %d corrupted", i)
				}
			}
			after, _, _ := WriteStats()
			if n == 2048 && after == before {
				t.Fatal("did not exercise full buffer")
			}
		})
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

func TestSlowConsumerLimits(t *testing.T) {
	for _, limit := range []string{"packets", "bytes"} {
		t.Run(limit, func(t *testing.T) {
			c, s, b := socketPair(t, conf.Mqtt{})
			n := maxBatchPackets
			var data []byte
			if limit == "bytes" {
				n = 4
				data = make([]byte, maxBatchBytes/n-1)
			}
			for i := 0; i < n; i++ {
				if err := c.WriteMsg("x", data); err != nil {
					t.Fatal(i, err)
				}
			}
			if err := c.WriteMsg("x", nil); !errors.Is(err, ErrSlowConsumer) {
				t.Fatalf("overflow: %v", err)
			}
			if err := c.WriteMsg("x", nil); err == nil {
				t.Fatal("accepted after overflow")
			}
			if _, err := b.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("socket not closed: %v", err)
			}
			if s.closes.Load() != 1 || !errors.Is(c.GetError(), ErrSlowConsumer) {
				t.Fatal("first error must survive connection close")
			}
		})
	}
}

func TestOversizedPublishPreservesQueue(t *testing.T) {
	c, s, peer := socketPair(t, conf.Mqtt{})
	topic := "game/world"
	body := make([]byte, maxBatchBytes-len(topic)+1)
	_, _, before := WriteStats()
	if err := c.WriteMsg(topic, []byte("before")); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteMsg(topic, body); !errors.Is(err, ErrPacketTooLarge) {
		t.Fatalf("client size check: %v", err)
	}
	if err := c.queue.WritePack(GetPubPack(0, 0, 0, &topic, body)); !errors.Is(err, ErrPacketTooLarge) {
		t.Fatalf("queue size check: %v", err)
	}
	if err := c.WriteMsg(topic, []byte("after")); err != nil {
		t.Fatal(err)
	}
	runWriter(t, c.queue)
	r := bufio.NewReader(peer)
	for _, want := range []string{"before", "after"} {
		p, err := ReadPack(r, 65535)
		if err != nil || string(p.GetVariable().(*Publish).GetMsg()) != want {
			t.Fatalf("missing or unexpected publish, want %s: %v", want, err)
		}
	}
	_, _, after := WriteStats()
	if s.closes.Load() != 0 || c.GetError() != nil || before != after {
		t.Fatalf("oversized packet treated as slow peer: closes=%d error=%v slow=%d", s.closes.Load(), c.GetError(), after-before)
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
			return
		case <-deadline:
			t.Fatal("incoming heartbeats extended a stalled write")
		}
	}
}

type ignorePackets struct{}

func (ignorePackets) OnRecover(*Pack) {}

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
