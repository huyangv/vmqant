package network_test

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/huyangv/vmqant/conf"
	"github.com/huyangv/vmqant/gate/base/mqtt"
	"github.com/huyangv/vmqant/network"
	xws "golang.org/x/net/websocket"
)

// Schedule EOF between the first flush and bufio's direct write of the
// remaining payload. Bound the regression so a broken writer cannot spin.
type interruptedTCP struct {
	*network.TCPConn
	first, closed chan struct{}
	writes        int
	lastErr       error
}

func (s *interruptedTCP) Close() error {
	err := s.TCPConn.Close()
	close(s.closed)
	return err
}

func (s *interruptedTCP) Write(b []byte) (int, error) {
	n, err := s.TCPConn.Write(b)
	s.writes++
	if s.writes == 1 && err == nil {
		close(s.first)
		<-s.closed
	}
	if n == 0 && len(b) > 0 && err == nil {
		err = io.ErrNoProgress
	}
	s.lastErr = err
	return n, err
}

func TestMQTTTCPDisconnectDuringWrite(t *testing.T) {
	l, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	peer, err := net.DialTCP("tcp", nil, l.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	raw, err := l.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	conn := &interruptedTCP{TCPConn: network.NewTestTCPConn(raw), first: make(chan struct{}), closed: make(chan struct{})}
	c := mqtt.NewClient(conf.Mqtt{}, nil, bufio.NewReader(conn), bufio.NewWriterSize(conn, 2048), conn, 45, 65535)
	if err := c.WriteMsg("game/world", make([]byte, 8192)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Listen_loop() }()
	select {
	case <-conn.first:
	case <-time.After(3 * time.Second):
		t.Fatal("writer did not flush")
	}
	if err := peer.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, io.EOF) || !errors.Is(conn.lastErr, net.ErrClosed) || conn.writes != 2 {
			t.Fatalf("listener=%v last write=%v writes=%d", err, conn.lastErr, conn.writes)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("listener still waiting for writer after EOF")
	}
}

type ignoreMQTT struct{}

func (ignoreMQTT) OnRecover(*mqtt.Pack) {}

func mqttWebSocket(t *testing.T) *websocket.Conn {
	t.Helper()
	done := make(chan error, 1)
	srv := httptest.NewServer(xws.Handler(func(ws *xws.Conn) {
		ws.PayloadType = xws.BinaryFrame
		conn := network.NewTestWSConn(ws)
		c := mqtt.NewClient(conf.Mqtt{WriteTimeout: 1}, ignoreMQTT{}, bufio.NewReader(conn), bufio.NewWriterSize(conn, 2048), conn, 45, 65535)
		done <- c.Listen_loop()
	}))
	t.Cleanup(srv.Close)
	peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), http.Header{"Origin": {srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		peer.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("WebSocket listener did not stop")
		}
	})
	if err := peer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := peer.WriteMessage(websocket.BinaryMessage, []byte("\x10\x14\x00\x04MQTT\x04\xc2\x00\x2d\x00\x02id\x00\x01u\x00\x01p")); err != nil {
		t.Fatal(err)
	}
	op, data, err := peer.ReadMessage()
	if err != nil || op != websocket.BinaryMessage || !bytes.Equal(data, []byte{0x20, 2, 0, 0}) {
		t.Fatalf("CONNECT ack=%x err=%v", data, err)
	}
	return peer
}

func TestMQTTWebSocketPingAfterWriteDeadline(t *testing.T) {
	peer := mqttWebSocket(t)
	// The CONNECT reply has completed. Its one-second timeout must not
	// invalidate a later control frame generated inside x/net's Read.
	time.Sleep(1100 * time.Millisecond)
	var pong string
	peer.SetPongHandler(func(s string) error { pong = s; return nil })
	if err := peer.WriteControl(websocket.PingMessage, []byte("alive"), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := peer.WriteMessage(websocket.BinaryMessage, []byte{0xc0, 0}); err != nil {
		t.Fatal(err)
	}
	op, data, err := peer.ReadMessage()
	if err != nil || pong != "alive" || op != websocket.BinaryMessage || !bytes.Equal(data, []byte{0xd0, 0}) {
		t.Fatalf("WS pong=%q MQTT ping response=%x err=%v", pong, data, err)
	}
}

func TestMQTTWebSocketNormalClose(t *testing.T) {
	peer := mqttWebSocket(t)
	closeFrame := websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")
	if err := peer.WriteControl(websocket.CloseMessage, closeFrame, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	_, _, err := peer.ReadMessage()
	if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Fatalf("want close 1000, got %v", err)
	}
}
