package mqtt

import (
	"bufio"
	"errors"
	"testing"
	"time"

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

// A blocked underlying write keeps the lock required by the next push.
func TestFlusherHoldsWriteLockDuringBlockedWrite(t *testing.T) {
	conn := &flushFailConn{entered: make(chan struct{}), release: make(chan struct{}, 1)}
	defer close(conn.release)
	writer := bufio.NewWriterSize(conn, 2)
	if _, err := writer.Write([]byte{0xD0, 0x00}); err != nil {
		t.Fatal(err)
	}
	queue := &PackQueue{conn: conn, w: writer, fch: make(chan struct{}, 1)}
	queue.status.Store(CONNECTED)
	queue.fch <- struct{}{}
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
	if queue.writelock.TryLock() {
		queue.writelock.Unlock()
		t.Fatal("write lock was available while the underlying Write was blocked")
	}
	conn.release <- struct{}{}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Flusher did not finish after releasing the underlying Write")
	}
}

// Return the queue after the background flush hits the injected error and exits.
func flushWithInjectedError(t *testing.T, bufferSize int) (*PackQueue, *flushFailConn) {
	t.Helper()
	conn := &flushFailConn{}
	writer := bufio.NewWriterSize(conn, bufferSize)
	// Seed the buffer without triggering a synchronous write.
	if _, err := writer.Write([]byte{0xD0, 0x00}); err != nil {
		t.Fatal(err)
	}
	queue := &PackQueue{conn: conn, w: writer, fch: make(chan struct{}, 1)}
	queue.status.Store(CONNECTED)
	queue.fch <- struct{}{}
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
