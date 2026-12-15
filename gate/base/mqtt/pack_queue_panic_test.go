package mqtt

import (
	"bufio"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/huyangv/vmqant/conf"
)

func TestAsyncEncodingFailureIsConnectionLocal(t *testing.T) {
	good, healthySocket, peer := socketPair(t, conf.Mqtt{})
	runWriter(t, good.queue)
	reader := bufio.NewReader(peer)
	checkHealthy := func(want string) {
		t.Helper()
		if err := good.WriteMsg("game/world", []byte(want)); err != nil {
			t.Fatal(err)
		}
		p, err := ReadPack(reader, 65535)
		if err != nil || p.GetType() != PUBLISH || string(p.GetVariable().(*Publish).GetMsg()) != want {
			t.Fatalf("healthy peer lost %q: %v", want, err)
		}
	}
	checkHealthy("before")
	bad, socket, remote := socketPair(t, conf.Mqtt{})
	_, failures, slow := WriteStats()
	// Inject a mismatched internal header between valid frames in one batch.
	// The writer must terminate without flushing or retrying the partial batch.
	invalid := GetConnAckPack(0)
	invalid.SetType(PUBACK)
	for _, p := range []*Pack{GetPingResp(0, 0), invalid, GetPingResp(0, 0)} {
		if err := bad.queue.WritePack(p); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- bad.Listen_loop() }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrWriteFailed) {
			t.Fatalf("unexpected listener result: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("writer did not wake the blocked reader")
	}
	if n, err := remote.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("partial batch leaked, n=%d err=%v", n, err)
	}
	if err := bad.queue.WritePack(GetPingResp(0, 0)); !errors.Is(err, errDisconnected) {
		t.Fatalf("post-failure enqueue: %v", err)
	}
	bad.queue.Close(io.EOF)
	_, after, slowAfter := WriteStats()
	if !errors.Is(bad.GetError(), ErrWriteFailed) || socket.closes.Load() != 1 || after != failures+1 || slowAfter != slow {
		t.Fatalf("cause=%v closes=%d failures=%d slow=%d", bad.GetError(), socket.closes.Load(), after-failures, slowAfter-slow)
	}
	checkHealthy("after")
	if healthySocket.closes.Load() != 0 || good.GetError() != nil {
		t.Fatal("unrelated connection closed")
	}
}

func TestSyncEncodingFailureReturnsError(t *testing.T) {
	for name, write := range map[string]func(*Pack, *bufio.Writer) error{"immediate": WritePack, "buffered": DelayWritePack} {
		t.Run(name, func(t *testing.T) {
			invalid := GetConnAckPack(0)
			invalid.SetType(PUBACK)
			if err := write(invalid, bufio.NewWriter(io.Discard)); err == nil {
				t.Fatal("invalid header was accepted")
			}
		})
	}
}

func TestInvalidQueueInputPreservesConnection(t *testing.T) {
	c, s, peer := socketPair(t, conf.Mqtt{})
	for _, p := range []*Pack{
		nil,
		{msg_type: PUBLISH, variable: (*Publish)(nil)},
		GetPubPack(0, 0, 0, nil, nil),
	} {
		if packetSummary(p) == "" {
			t.Fatal("missing diagnostics for invalid packet")
		}
		if err := c.queue.WritePack(p); err == nil {
			t.Fatal("accepted invalid queue input")
		}
	}
	if err := c.WriteMsg("game/ok", []byte("ok")); err != nil {
		t.Fatal(err)
	}
	runWriter(t, c.queue)
	packet, err := ReadPack(bufio.NewReader(peer), 65535)
	if err != nil || packet.GetType() != PUBLISH || string(packet.GetVariable().(*Publish).GetMsg()) != "ok" || s.closes.Load() != 0 {
		t.Fatalf("valid write after rejected input: err=%v closes=%d", err, s.closes.Load())
	}
}

type panicOnFlush struct{}

func (panicOnFlush) Write([]byte) (int, error) { panic("injected flush failure") }

func TestFlushPanicStopsWriter(t *testing.T) {
	c, s, _ := socketPair(t, conf.Mqtt{})
	c.queue.w = bufio.NewWriter(panicOnFlush{})
	if err := c.WriteMsg("game/ok", nil); err != nil {
		t.Fatal(err)
	}
	waitWriter(t, runWriter(t, c.queue))
	if !errors.Is(c.GetError(), ErrWriteFailed) || s.closes.Load() != 1 {
		t.Fatalf("cause=%v closes=%d", c.GetError(), s.closes.Load())
	}
}
