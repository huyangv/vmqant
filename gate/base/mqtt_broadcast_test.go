package basegate

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/huyangv/vmqant/conf"
	"github.com/huyangv/vmqant/gate"
	"github.com/huyangv/vmqant/gate/base/mqtt"
	"github.com/huyangv/vmqant/network"
)

// Force a socket write to wait for its peer, independently of OS buffer sizes.
type stalledConn struct {
	network.Conn
	socket  net.Conn
	writing chan struct{}
	once    sync.Once
}

func (s *stalledConn) Write(p []byte) (int, error) {
	s.once.Do(func() { close(s.writing) })
	return s.socket.Write(p)
}
func (s *stalledConn) Close() error                       { return s.socket.Close() }
func (s *stalledConn) SetDeadline(t time.Time) error      { return s.socket.SetDeadline(t) }
func (s *stalledConn) SetReadDeadline(t time.Time) error  { return s.socket.SetReadDeadline(t) }
func (s *stalledConn) SetWriteDeadline(t time.Time) error { return s.socket.SetWriteDeadline(t) }

type batchPeer struct {
	gate.Agent
	write func(string, []byte) error
}

func (p batchPeer) WriteMsg(route string, data []byte) error { return p.write(route, data) }

func TestLargePublishOverTCPAndWebSocket(t *testing.T) {
	h := NewGateHandler(nil)
	readers := make(map[string]*bufio.Reader)
	for _, id := range []string{"tcp", "ws"} {
		server, peer := loadSocket(t, id == "ws", false)
		if err := peer.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		conn := &stalledConn{socket: server, writing: make(chan struct{})}
		c := mqtt.NewClient(conf.Mqtt{}, nil, bufio.NewReader(server), bufio.NewWriterSize(conn, 2048), conn, 45, 65535)
		h.sessions.Store(id, batchPeer{write: c.WriteMsg})
		readers[id] = bufio.NewReader(peer)
		done := make(chan struct{})
		go func() { defer close(done); c.Listen_loop() }()
		t.Cleanup(func() {
			peer.Close()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Errorf("%s listener stuck", id)
			}
		})
	}
	const topic = "game/world"
	body := bytes.Repeat([]byte{0x32, 0x00, 0xff, 0x55}, (5<<20)/4)
	// Check the QoS 0 wire format, including the four-byte remaining length.
	header := binary.AppendUvarint([]byte{0x30}, uint64(2+len(topic)+len(body)))
	header = binary.BigEndian.AppendUint16(header, uint16(len(topic)))
	header = append(header, topic...)
	got := make([]byte, len(body))
	for id := range readers {
		if _, err := h.Send(nil, id, topic, body); err != "" {
			t.Fatalf("%s Send: %s", id, err)
		}
	}
	if n, err := h.SendBatch(nil, "tcp,ws", topic, body); n != 2 || err != "" {
		t.Fatalf("SendBatch: n=%d err=%s", n, err)
	}
	if n, err := h.BroadCast(nil, topic, body); n != 2 || err != "" {
		t.Fatalf("BroadCast: n=%d err=%s", n, err)
	}
	for id, r := range readers {
		if _, err := h.Send(nil, id, topic, []byte("ok")); err != "" {
			t.Fatalf("%s follow-up: %s", id, err)
		}
		for _, method := range []string{"Send", "SendBatch", "BroadCast"} {
			for _, want := range [][]byte{header, body} {
				if _, err := io.ReadFull(r, got[:len(want)]); err != nil || !bytes.Equal(got[:len(want)], want) {
					t.Fatalf("%s %s: invalid %d-byte segment: %v", id, method, len(want), err)
				}
			}
		}
		p, err := mqtt.ReadPack(r, 65535)
		if err != nil || p.GetType() != mqtt.PUBLISH || string(p.GetVariable().(*mqtt.Publish).GetMsg()) != "ok" {
			t.Fatalf("%s follow-up: %v", id, err)
		}
	}
}

func TestSlowPeerDoesNotBlockBroadcast(t *testing.T) {
	a, b := net.Pipe()
	slow := &stalledConn{socket: a, writing: make(chan struct{})}
	c := mqtt.NewClient(conf.Mqtt{}, nil, bufio.NewReader(a), bufio.NewWriterSize(slow, 2048), slow, 45, 65535)
	stopped := make(chan struct{})
	go func() { defer close(stopped); c.Listen_loop() }()
	defer func() {
		b.Close()
		a.Close()
		select {
		case <-stopped:
		case <-time.After(2 * time.Second):
			t.Error("slow connection did not stop")
		}
	}()
	if err := c.WriteMsg("game/busy", []byte("first")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-slow.writing:
	case <-time.After(2 * time.Second):
		t.Fatal("expected a blocked socket")
	}
	h := NewGateHandler(nil)
	h.sessions.Store("slow", batchPeer{write: c.WriteMsg})
	fast := make(chan string, 2)
	h.sessions.Store("fast", batchPeer{write: func(topic string, _ []byte) error { fast <- topic; return nil }})
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.SendBatch(nil, "slow,fast", "game/batch", []byte("next"))
		h.BroadCast(nil, "game/broadcast", []byte("last"))
	}()
	select {
	case <-done:
		if len(fast) != 2 || <-fast != "game/batch" || <-fast != "game/broadcast" {
			t.Error("missing or out-of-order fast peer messages")
		}
	case <-time.After(500 * time.Millisecond):
		t.Errorf("one stalled socket blocked fanout, fast peer got %d/2 messages", len(fast))
	}
}
