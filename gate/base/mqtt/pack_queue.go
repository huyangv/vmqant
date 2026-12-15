// Copyright 2014 mqant Author. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mqtt

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/huyangv/vmqant/conf"
	"github.com/huyangv/vmqant/network"
)

// The connection owns one writer. Producers only append to the next batch,
// so a blocked TCP/WebSocket write cannot hold up SendBatch or BroadCast.
type PackQueue struct {
	conf         conf.Mqtt
	mu           sync.Mutex
	pending      []*Pack
	pendingBytes int
	ready        chan struct{}
	writeError   error
	recover      func(pAndErr *packAndErr) error
	r            *bufio.Reader
	w            *bufio.Writer
	conn         network.Conn
	alive        atomic.Int32
	MaxPackSize  int
	status       atomic.Int32

	// Serialize deadline changes only. Never hold this lock across socket I/O.
	deadlineMu sync.Mutex
	writing    bool
}

// Bound both tiny packets and large pushes. Storage grows on demand. One
// batch can be in the socket writer and one waiting behind it.
const (
	maxBatchPackets = 4096
	maxBatchBytes   = 4 << 20
)

var (
	errDisconnected   = errors.New("disconnect")
	ErrWriteFailed    = errors.New("MQTT write failed")
	ErrSlowConsumer   = errors.New("MQTT pending write limit exceeded")
	ErrPacketTooLarge = fmt.Errorf("MQTT publish topic and payload exceed %d bytes", maxBatchBytes)

	fullBufferFlushes atomic.Uint64
	writeFailures     atomic.Uint64
	slowDisconnects   atomic.Uint64
)

// WriteStats returns process-wide totals for gateway monitoring.
func WriteStats() (fullBuffers, failures, slowClients uint64) {
	return fullBufferFlushes.Load(), writeFailures.Load(), slowDisconnects.Load()
}

type packAndErr struct {
	pack *Pack
	err  error
}

// 1 is delay, 0 is no delay, 2 is just flush.
const (
	NO_DELAY = iota
	DELAY
	FLUSH

	DISCONNECTED = iota
	CONNECTED
	CLOSED
	RECONNECTING
	CONNECTING
)

type packAndType struct {
	pack *Pack
	typ  byte
}

// Init a pack queue
func NewPackQueue(conf conf.Mqtt, r *bufio.Reader, w *bufio.Writer, conn network.Conn, recover func(pAndErr *packAndErr) (err error), alive, MaxPackSize int) *PackQueue {
	if alive < 1 {
		alive = conf.ReadTimeout
	}
	if MaxPackSize < 1 {
		MaxPackSize = 65535
	}
	alive = int(float32(alive)*1.5 + 1)
	queue := &PackQueue{
		conf:        conf,
		MaxPackSize: MaxPackSize,
		r:           r,
		w:           w,
		conn:        conn,
		recover:     recover,
		ready:       make(chan struct{}, 1),
	}
	queue.alive.Store(int32(alive))
	queue.status.Store(CONNECTED)
	return queue
}

func (queue *PackQueue) isConnected() bool {
	return queue.status.Load() == CONNECTED
}

func (queue *PackQueue) GetError() error {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	return queue.writeError
}

func (queue *PackQueue) readTimeout() time.Duration {
	if alive := queue.alive.Load(); alive > 0 {
		return min(60, max(10, time.Duration(alive)*3)) * time.Second
	}
	return 90 * time.Second
}

// x/net/websocket sends Pong from Read. While idle, allow control frames for
// the duration of the current read, without extending a blocked MQTT write.
func (queue *PackQueue) beginRead() error {
	deadline := time.Now().Add(queue.readTimeout())
	if err := queue.conn.SetReadDeadline(deadline); err != nil {
		return err
	}
	queue.deadlineMu.Lock()
	defer queue.deadlineMu.Unlock()
	if queue.writing || !queue.isConnected() {
		return nil
	}
	return queue.conn.SetWriteDeadline(deadline)
}

func (queue *PackQueue) setWriting(active bool) error {
	if queue.conn == nil {
		return nil
	}
	queue.deadlineMu.Lock()
	defer queue.deadlineMu.Unlock()
	if !queue.isConnected() {
		return errDisconnected
	}
	queue.writing = active
	timeout := queue.readTimeout()
	if n := queue.conf.WriteTimeout; active && n > 0 {
		timeout = min(timeout, time.Duration(n)*time.Second)
	}
	return queue.conn.SetWriteDeadline(time.Now().Add(timeout))
}

func (queue *PackQueue) writeBatch(batch []*Pack) (err error) {
	// Return panics to Flusher's normal failure path, outside the queue lock.
	defer recoverWritePanic(&err)
	if err := queue.setWriting(true); err != nil {
		return err
	}
	for _, pack := range batch {
		if !queue.isConnected() {
			return errDisconnected
		}
		// WriteByte on the next header automatically flushes an exact fill.
		if queue.w.Available() == 0 {
			fullBufferFlushes.Add(1)
		}
		if err := encodePack(pack, queue.w); err != nil {
			return err
		}
	}
	if err := queue.w.Flush(); err != nil {
		return err
	}
	return queue.setWriting(false)
}

// Flusher is the only goroutine using w after the MQTT handshake.
func (queue *PackQueue) Flusher() {
	var batch []*Pack
	for range queue.ready {
		queue.mu.Lock()
		if !queue.isConnected() {
			queue.mu.Unlock()
			return
		}
		batch, queue.pending = queue.pending, batch[:0]
		queue.pendingBytes = 0
		queue.mu.Unlock()

		if err := queue.writeBatch(batch); err != nil {
			if queue.stop(fmt.Errorf("%w (%d packets, last %s): %w", ErrWriteFailed, len(batch), packetSummary(batch[len(batch)-1]), err)) {
				writeFailures.Add(1)
				queue.closeConn(err)
			}
			return
		}
		clear(batch)
	}
}

func packetSummary(pack *Pack) string {
	// Diagnostics must also work when the packet itself failed to encode.
	if pack == nil {
		return "nil packet"
	}
	if pub, ok := pack.variable.(*Publish); ok && pub != nil && pub.topic_name != nil {
		return fmt.Sprintf("topic=%.160q bytes=%d", *pub.topic_name, len(pub.msg))
	}
	return fmt.Sprintf("type=%d", pack.msg_type)
}

// WritePack transfers ownership of an outbound packet to the writer. No socket
// operations occur under mu. One wakeup covers every packet in the next batch.
func (queue *PackQueue) WritePack(pack *Pack) error {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	if !queue.isConnected() {
		return errDisconnected
	}
	// Validate pointers used for accounting before handing off to the writer.
	if pack == nil {
		return errors.New("nil MQTT packet")
	}
	size := 0
	if pub, ok := pack.variable.(*Publish); ok {
		if pub == nil || pub.topic_name == nil {
			return errors.New("invalid MQTT publish header")
		}
		size = len(*pub.topic_name) + len(pub.msg)
		if size > maxBatchBytes {
			return ErrPacketTooLarge
		}
	}
	if len(queue.pending) >= maxBatchPackets || size > maxBatchBytes-queue.pendingBytes {
		err := fmt.Errorf("%w: %d packets, %d bytes, %s", ErrSlowConsumer, len(queue.pending), queue.pendingBytes, packetSummary(pack))
		queue.stopLocked(err)
		slowDisconnects.Add(1)
		// Closing a WebSocket may itself wait on a stalled writer. Only the
		// first failing enqueue schedules a close, never one goroutine per push.
		go queue.closeConn(err)
		return err
	}
	queue.pending = append(queue.pending, pack)
	queue.pendingBytes += size
	if len(queue.pending) == 1 {
		queue.ready <- struct{}{}
	}
	return nil
}

func (queue *PackQueue) SetAlive(alive int) error {
	if alive < 1 {
		alive = queue.conf.ReadTimeout
	}
	alive = int(float32(alive)*1.5 + 1)
	queue.alive.Store(int32(alive))
	return nil
}

// ReadPackInLoop is the only reader for this connection.
func (queue *PackQueue) ReadPackInLoop() {
	p := new(packAndErr)
loop:
	for queue.isConnected() {
		if err := queue.beginRead(); err != nil {
			queue.Close(err)
			return
		}
		p.pack, p.err = ReadPack(queue.r, queue.MaxPackSize)
		if p.err != nil {
			queue.Close(p.err)
			break loop
		}
		err := queue.recover(p)
		if err != nil {
			queue.Close(err)
			break loop
		}
		p = new(packAndErr)
	}

}

// Closing ready and enqueueing are serialized. Preserve the first error when
// closing the transport also wakes a reader or a writer with a secondary error.
func (queue *PackQueue) stopLocked(err error) {
	queue.status.Store(CLOSED)
	queue.writeError = err
	queue.pending = nil
	close(queue.ready)
}

func (queue *PackQueue) stop(err error) bool {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	if !queue.isConnected() {
		return false
	}
	queue.stopLocked(err)
	return true
}

func (queue *PackQueue) closeConn(cause error) {
	if queue.conn != nil {
		// A peer's WebSocket Close frame is reported as EOF. Allow a bounded
		// reply, but interrupt a failed or overloaded writer immediately.
		deadline := time.Now()
		if cause == nil || errors.Is(cause, io.EOF) {
			deadline = deadline.Add(250 * time.Millisecond)
		}
		queue.deadlineMu.Lock()
		_ = queue.conn.SetWriteDeadline(deadline)
		queue.deadlineMu.Unlock()
		_ = queue.conn.Close()
	}
}

func (queue *PackQueue) CloseFch() { _ = queue.Close(net.ErrClosed) }

func (queue *PackQueue) Close(err error) error {
	if queue.stop(err) {
		queue.closeConn(err)
	}
	return nil
}

// Buffer
type buffer struct {
	index int
	data  []byte
}

func newBuffer(data []byte) *buffer {
	return &buffer{
		data:  data,
		index: 0,
	}
}
func (b *buffer) readString(length int) (s string, err error) {
	if (length + b.index) > len(b.data) {
		err = fmt.Errorf("Out of range error:%v", length)
		return
	}
	s = string(b.data[b.index:(length + b.index)])
	b.index += length
	return
}
func (b *buffer) readByte() (c byte, err error) {
	if (1 + b.index) > len(b.data) {
		err = fmt.Errorf("Out of range error")
		return
	}
	c = b.data[b.index]
	b.index++
	return
}
