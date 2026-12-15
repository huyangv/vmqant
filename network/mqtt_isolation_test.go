package network_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/huyangv/vmqant/gate"
)

// Model independent per-session Send calls at the gate, without an RPC broker.
// Stop reading after CONNACK on a subset of connections. Healthy peers must
// receive their own ordered data before the stalled sessions resume reading.
// VMQANT_LOAD=1 go test -run TestGatewayIndependentSends -count=3 -v ./network
func TestGatewayIndependentSends(t *testing.T) {
	healthy, slow, rounds := 8, 1, 32
	if os.Getenv("VMQANT_LOAD") == "1" {
		healthy, slow, rounds = 128, 8, 512
	}
	g := newAgentGate(gate.SetRouteHandler(testRoute(func(_ gate.Session, _ string, b []byte) (bool, interface{}, error) {
		return true, string(b), nil
	})))
	h := g.GetGateHandler()
	active := make([]*agentPeer, healthy)
	stopped := make([]*agentPeer, slow)
	for i := range active {
		transport := "tcp"
		if i%2 != 0 {
			transport = "websocket"
		}
		active[i] = g.connect(t, transport)
	}
	for i := range stopped {
		stopped[i] = g.connect(t, "slow")
	}
	if h.GetAgentNum() != healthy+slow {
		t.Fatal("unexpected initial session count")
	}
	// Check normal traffic before the burst on the stopped connections.
	for _, p := range active {
		p.publish(t, 1, "game/check", []byte(p.id))
		p.expectReply(t, "game/check", p.id, "")
	}

	start := make(chan struct{})
	result := make(chan error, healthy+slow)
	latencies := make([]time.Duration, healthy*rounds)
	for i, p := range active {
		go func() {
			<-start
			result <- verifyPushes(h, p, i, latencies[i*rounds:(i+1)*rounds])
		}()
	}
	for _, p := range stopped {
		go func() {
			<-start
			result <- fillPendingWrites(h, p)
		}()
	}
	close(start)
	timeout := time.After(20 * time.Second)
	for range healthy + slow {
		select {
		case err := <-result:
			if err != nil {
				t.Error(err)
			}
		case <-timeout:
			t.Fatal("independent sends did not complete")
		}
	}
	if t.Failed() {
		return
	}
	if n := h.GetAgentNum(); n != healthy+slow {
		t.Fatalf("expected %d connected sessions, got %d", healthy+slow, n)
	}
	for _, p := range stopped {
		for seq := range pausedPushes {
			data, err := p.receive("game/world")
			if err != nil || len(data) != pausedPayloadSize || binary.BigEndian.Uint32(data) != uint32(seq) {
				t.Fatalf("peer %s missing or corrupt push %d: %v", p.id, seq, err)
			}
		}
	}
	peers := append(active, stopped...)
	for _, p := range peers {
		p.sendBytes(t, "\xc0\x00")
		p.expect(t, "\xd0\x00")
		p.publish(t, 2, "game/after", []byte("ok"))
		p.expectReply(t, "game/after", "ok", "")
	}
	h.OnDestroy()
	for _, p := range peers {
		p.waitClosed(t)
	}
	if h.GetAgentNum() != 0 {
		t.Fatal("connections left after gate shutdown")
	}
	slices.Sort(latencies)
	t.Logf("independent healthy=%d slow_resumed=%d pushes=%d replies=%d push_p99=%s max_push=%s", healthy, slow, len(latencies)+pausedPushes*slow, 2*healthy+slow, latencies[len(latencies)*99/100], latencies[len(latencies)-1])
}

const (
	pausedPushes      = 96
	pausedPayloadSize = 48 << 10
)

func fillPendingWrites(h gate.GateHandler, p *agentPeer) error {
	payload := make([]byte, pausedPayloadSize)
	for seq := range pausedPushes {
		binary.BigEndian.PutUint32(payload, uint32(seq))
		if _, err := h.Send(nil, p.id, "game/world", payload); err != "" {
			return fmt.Errorf("slow session %s: %s", p.id, err)
		}
	}
	return nil
}

func verifyPushes(h gate.GateHandler, p *agentPeer, idx int, latencies []time.Duration) error {
	payload := bytes.Repeat([]byte{byte(idx)}, 2048)
	for seq := range latencies {
		binary.BigEndian.PutUint32(payload, uint32(seq))
		before := time.Now()
		if _, err := h.Send(nil, p.id, "game/world", payload); err != "" {
			return fmt.Errorf("peer %d send %d: %s", idx, seq, err)
		}
		data, err := p.receive("game/world")
		latencies[seq] = time.Since(before)
		if err != nil || !bytes.Equal(data, payload) {
			return fmt.Errorf("peer %d mismatched push %d, len=%d: %v", idx, seq, len(data), err)
		}
	}
	return nil
}
