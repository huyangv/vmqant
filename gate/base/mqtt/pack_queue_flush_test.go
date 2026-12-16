package mqtt

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/huyangv/vmqant/conf"
	"github.com/huyangv/vmqant/network"
)

type flushFailConn struct {
	network.Conn
	writes  int
	closed  bool
	entered chan struct{}
	release chan struct{}
}

func (c *flushFailConn) Write([]byte) (int, error) {
	c.writes++
	if c.entered != nil {
		close(c.entered)
		<-c.release
	}
	return 0, errors.New("injected TCP write failure")
}

func (c *flushFailConn) SetWriteDeadline(time.Time) error { return nil }

func (c *flushFailConn) Close() error {
	c.closed = true
	return nil
}

// A terminal flush error must close the underlying connection.
func TestFlusherClosesConnectionOnWriteFailure(t *testing.T) {
	_, conn := flushWithInjectedError(t, 16)
	if !conn.closed {
		t.Fatal("Flusher exited after the write failure without closing the connection")
	}
}

// Reject subsequent pushes after flushing fails, even with a full buffer.
func TestPushAfterFlusherFailureWithFullBuffer(t *testing.T) {
	queue, conn := flushWithInjectedError(t, 2)
	if err := queue.WritePack(&Pack{}); err == nil || err.Error() != "disconnect" {
		t.Fatalf("next push error = %v, want disconnect", err)
	}
	if conn.writes != 1 || !conn.closed {
		t.Fatalf("after next push: underlying writes = %d, closed = %t; want 1, true", conn.writes, conn.closed)
	}
}

// Producers must still be able to enqueue when the socket blocks.
func TestFlusherReleasesQueueLockDuringBlockedWrite(t *testing.T) {
	conn := &flushFailConn{entered: make(chan struct{}), release: make(chan struct{}, 1)}
	defer close(conn.release)
	writer := bufio.NewWriterSize(conn, 2)
	queue := NewPackQueue(conf.Mqtt{}, nil, writer, conn, nil, 45, 65535)
	if err := queue.WritePack(GetPingResp(0, 0)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		queue.Flusher()
	}()
	select {
	case <-conn.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("Flusher did not reach the underlying Write")
	}
	// Check the lock directly rather than assuming the push goroutine was scheduled.
	if !queue.mu.TryLock() {
		t.Fatal("queue lock held during network write")
	}
	queue.mu.Unlock()
	conn.release <- struct{}{}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Flusher did not finish after releasing the underlying Write")
	}
}

func TestEncodedPacketsReleasedBeforeBlockedWrite(t *testing.T) {
	for _, tc := range []struct {
		name    string
		bufSize int
		encoded int
	}{
		{"during-next-packet", 12, 1}, // The first publish fills the buffer exactly.
		{"during-final-flush", 64, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &flushFailConn{entered: make(chan struct{}), release: make(chan struct{})}
			c := NewClient(conf.Mqtt{}, nil, nil, bufio.NewWriterSize(conn, tc.bufSize), conn, 45, 65535)
			queue := c.queue
			if err := c.WriteMsg("a", []byte("payload")); err != nil {
				t.Fatal(err)
			}
			if err := c.WriteMsg("game/next", []byte("ok")); err != nil {
				t.Fatal(err)
			}
			// Inspect the writer's actual batch only while Write is blocked.
			batch := queue.pending
			done := runWriter(t, queue)
			defer close(conn.release)
			select {
			case <-conn.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("writer never reached the socket")
			}
			for i, p := range batch {
				if (p == nil) != (i < tc.encoded) {
					t.Errorf("packet %d released=%t after %d encodes", i, p == nil, tc.encoded)
				}
			}
			// Another connection may claim a recycled packet before the flush fails.
			other := NewClient(conf.Mqtt{}, nil, nil, nil, nil, 45, 65535)
			if err := other.WriteMsg("game/other", []byte("new")); err != nil {
				t.Fatal(err)
			}
			conn.release <- struct{}{}
			waitWriter(t, done)
			if err := queue.GetError(); !errors.Is(err, ErrWriteFailed) || !strings.Contains(err.Error(), `last topic="game/next" bytes=2`) {
				t.Fatalf("lost write failure diagnostics: %v", err)
			}
		})
	}
}

// Simulate a successful socket write racing a close by the reader.
type closeOnWrite struct{ queue *PackQueue }

func (w closeOnWrite) Write(p []byte) (int, error) {
	w.queue.Close(io.EOF)
	return len(p), nil
}

func TestCloseDuringPublishBatch(t *testing.T) {
	c := NewClient(conf.Mqtt{}, nil, nil, nil, nil, 45, 65535)
	// The first frame alone must flush before the second frame starts.
	c.queue.w = bufio.NewWriterSize(closeOnWrite{c.queue}, 8)
	for _, topic := range []string{"game/first", "game/next"} {
		if err := c.WriteMsg(topic, []byte("payload")); err != nil {
			t.Fatal(err)
		}
	}
	batch := c.queue.pending
	waitWriter(t, runWriter(t, c.queue))
	if batch[0] != nil || batch[1] == nil || !errors.Is(c.GetError(), io.EOF) {
		t.Fatalf("unexpected batch after close: %v, cause=%v", batch, c.GetError())
	}
}

// Return the queue after the background flush hits the injected error and exits.
func flushWithInjectedError(t *testing.T, bufferSize int) (*PackQueue, *flushFailConn) {
	t.Helper()
	conn := &flushFailConn{}
	writer := bufio.NewWriterSize(conn, bufferSize)
	// Seed the buffer without triggering a synchronous write.
	queue := NewPackQueue(conf.Mqtt{}, nil, writer, conn, nil, 45, 65535)
	if err := queue.WritePack(GetPingResp(0, 0)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		queue.Flusher()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Flusher did not exit after the injected write failure")
	}
	if conn.writes != 1 {
		t.Fatalf("underlying Write calls = %d, want 1", conn.writes)
	}
	return queue, conn
}
