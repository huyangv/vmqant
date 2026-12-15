package network_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/huyangv/vmqant/app"
	"github.com/huyangv/vmqant/gate"
	basegate "github.com/huyangv/vmqant/gate/base"
	"github.com/huyangv/vmqant/gate/base/mqtt"
	"github.com/huyangv/vmqant/log"
	"github.com/huyangv/vmqant/module"
	"github.com/huyangv/vmqant/network"
	"github.com/huyangv/vmqant/selector"
	"golang.org/x/net/websocket"
)

// Exercise the production connection wrappers, MQTT agent and session registry.
// Only service discovery and the remote RPC endpoint are replaced.
type testModule struct {
	module.RPCModule
	app     *app.DefaultApp
	backend module.ServerSession
}

func (m *testModule) GetApp() module.App  { return m.app }
func (m *testModule) GetServerID() string { return "gate-1" }
func (m *testModule) GetRouteServer(name string, _ ...selector.SelectOption) (module.ServerSession, error) {
	if name != "game" || m.backend == nil {
		return nil, errors.New("no backend")
	}
	return m.backend, nil
}

type agentGate struct {
	basegate.Gate
	mod        testModule
	opts       gate.Options
	registered chan gate.Agent
}

func newAgentGate(opts ...gate.Option) *agentGate {
	// DefaultApp initializes logging before accepting connections. Do the
	// same here so concurrent disconnects never race on the fallback logger.
	log.LogBeego()
	g := &agentGate{opts: gate.NewOptions(opts...), registered: make(chan gate.Agent, 1)}
	g.mod.app = new(app.DefaultApp)
	g.mod.app.UpdateOptions(module.RPCExpired(2 * time.Second))
	handler := basegate.NewGateHandler(g)
	g.opts.AgentLearner = handler
	g.opts.GateHandler = handler
	return g
}
func (g *agentGate) Options() gate.Options              { return g.opts }
func (g *agentGate) GetGateHandler() gate.GateHandler   { return g.opts.GateHandler }
func (g *agentGate) GetRouteHandler() gate.RouteHandler { return g.opts.RouteHandler }
func (g *agentGate) GetAgentLearner() gate.AgentLearner { return g }
func (g *agentGate) Connect(a gate.Agent)               { g.opts.AgentLearner.Connect(a); g.registered <- a }
func (g *agentGate) DisConnect(a gate.Agent)            { g.opts.AgentLearner.DisConnect(a) }

type testRoute func(gate.Session, string, []byte) (bool, interface{}, error)

func (r testRoute) OnRoute(s gate.Session, topic string, body []byte) (bool, interface{}, error) {
	return r(s, topic, body)
}

type agentPeer struct {
	net.Conn
	r     *bufio.Reader
	w     *bufio.Writer
	agent gate.Agent
	done  chan struct{}
	id    string
}

func agentSocket(t *testing.T, transport string) (network.Conn, net.Conn) {
	t.Helper()
	if transport == "websocket" {
		accept := make(chan *websocket.Conn, 1)
		release := make(chan struct{})
		host := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
			ws.PayloadType = websocket.BinaryFrame
			accept <- ws
			<-release
		}))
		t.Cleanup(func() { close(release); host.Close() })
		peer, err := websocket.Dial("ws"+strings.TrimPrefix(host.URL, "http")+"/mqtt", "", host.URL)
		if err != nil {
			t.Fatal(err)
		}
		peer.PayloadType = websocket.BinaryFrame
		return network.NewTestWSConn(<-accept), peer
	}
	l, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	peer, err := net.DialTCP("tcp", nil, l.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatal(err)
	}
	server, err := l.AcceptTCP()
	if err != nil {
		peer.Close()
		t.Fatal(err)
	}
	if transport == "slow" {
		if err := server.SetWriteBuffer(4096); err != nil {
			t.Fatal(err)
		}
		if err := peer.SetReadBuffer(4096); err != nil {
			t.Fatal(err)
		}
	}
	return network.NewTestTCPConn(server), peer
}

func (g *agentGate) open(t *testing.T, transport string) *agentPeer {
	t.Helper()
	server, client := agentSocket(t, transport)
	a := basegate.NewMqttAgent(&g.mod)
	p := &agentPeer{Conn: client, r: bufio.NewReader(client), w: bufio.NewWriter(client), agent: a, done: make(chan struct{})}
	if err := a.OnInit(g, server); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(p.done)
		a.Run()
		server.Close()
		a.OnClose()
	}()
	t.Cleanup(func() { p.Close(); p.waitClosed(t) })
	if err := p.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return p
}

func (p *agentPeer) waitClosed(t *testing.T) {
	t.Helper()
	select {
	case <-p.done:
		if !p.agent.IsClosed() {
			t.Error("closed agent still active")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("agent did not exit")
	}
}

func (p *agentPeer) sendBytes(t *testing.T, data string) {
	t.Helper()
	if _, err := io.WriteString(p.Conn, data); err != nil {
		t.Fatal(err)
	}
}
func (p *agentPeer) expect(t *testing.T, want string) {
	t.Helper()
	got := make([]byte, len(want))
	if _, err := io.ReadFull(p.r, got); err != nil || string(got) != want {
		t.Fatalf("got %x, want %x: %v", got, want, err)
	}
}

func (g *agentGate) connect(t *testing.T, transport string) *agentPeer {
	t.Helper()
	p := g.open(t, transport)
	// Split CONNECT across writes (separate WS frames) before reading CONNACK.
	p.sendBytes(t, "\x10")
	p.sendBytes(t, "\x14\x00\x04MQTT\x04\xc2\x00\x2d\x00\x02id\x00\x01u\x00\x01p")
	p.expect(t, "\x20\x02\x00\x00")
	select {
	case a := <-g.registered:
		if a != p.agent || !a.ProtocolOK() || a.ConnTime().IsZero() {
			t.Fatal("unexpected agent registered")
		}
		p.id = a.GetSession().GetSessionID()
		if p.id == "" {
			t.Fatal("missing session id")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing Connect after CONNACK")
	}
	return p
}

func (p *agentPeer) publish(t *testing.T, mid int, topic string, data []byte) {
	t.Helper()
	if err := mqtt.WritePack(mqtt.GetPubPack(1, 0, mid, &topic, data), p.w); err != nil {
		t.Fatal(err)
	}
	p.expect(t, string([]byte{0x40, 2, byte(mid >> 8), byte(mid)}))
}

func (p *agentPeer) receive(topic string) ([]byte, error) {
	pack, err := mqtt.ReadPack(p.r, 65535)
	if err != nil {
		return nil, err
	}
	pub, ok := pack.GetVariable().(*mqtt.Publish)
	if !ok || pack.GetType() != mqtt.PUBLISH {
		return nil, fmt.Errorf("unexpected packet %d", pack.GetType())
	}
	if *pub.GetTopic() != topic {
		return nil, fmt.Errorf("received %q instead of %q", *pub.GetTopic(), topic)
	}
	return pub.GetMsg(), nil
}

func (p *agentPeer) expectReply(t *testing.T, topic, result, failure string) {
	t.Helper()
	raw, err := p.receive(topic)
	if err != nil {
		t.Fatal(err)
	}
	var reply struct{ Trace, Error, Result string }
	if err := json.Unmarshal(raw, &reply); err != nil || reply.Trace == "" || reply.Trace != p.agent.GetSession().TraceId() || reply.Result != result || reply.Error != failure {
		t.Fatalf("unexpected %s reply %q: %v", topic, raw, err)
	}
}

func TestGatewayAgentLifecycle(t *testing.T) {
	for _, transport := range []string{"tcp", "websocket"} {
		t.Run(transport, func(t *testing.T) {
			g := newAgentGate()
			h := g.GetGateHandler()
			p := g.connect(t, transport)
			if a, err := h.GetAgent(p.id); err != nil || a != p.agent || h.GetAgentNum() != 1 {
				t.Fatal("missing session", err)
			}
			s, err := h.Bind(nil, p.id, "42")
			if err != "" || s.GetUserID() != "42" || s.GetServerID() != "gate-1" || s.GetNetwork() != transport {
				t.Fatalf("bind failed: %s, %v", err, s)
			}
			if ok, err := h.IsConnect(nil, p.id, "42"); !ok || err != "" {
				t.Fatal("user not connected", err)
			}
			if _, err := h.Push(nil, p.id, map[string]string{"room": "8", "old": "remove"}); err != "" {
				t.Fatal(err)
			}
			if _, err := h.Set(nil, p.id, "room", "9"); err != "" {
				t.Fatal(err)
			}
			if _, err := h.Remove(nil, p.id, "old"); err != "" {
				t.Fatal(err)
			}
			if updated, err := h.Update(nil, p.id); err != "" || updated.Get("room") != "9" || updated.Get("old") != "" {
				t.Fatal("wrong session settings", err)
			}
			p.sendBytes(t, "\xc0\x00\x82\x06\x00\x07\x00\x01a\x02\xa2\x05\x00\x08\x00\x01a")
			p.expect(t, "\xd0\x00\x90\x03\x00\x07\x00\xb0\x02\x00\x08")
			if _, err := h.UnBind(nil, p.id); err != "" || s.GetUserID() != "" {
				t.Fatal("unbind failed", err)
			}
			p.Close()
			p.waitClosed(t)
			if h.GetAgentNum() != 0 {
				t.Fatal("disconnected session still counted")
			}
			next := g.connect(t, transport)
			if next.id == p.id || next.agent.GetSession().Get("room") != "" {
				t.Fatal("new connection inherited old session")
			}
			if _, err := h.Send(nil, p.id, "old", nil); err == "" {
				t.Fatal("sent to expired session")
			}
			if n, err := h.SendBatch(nil, p.id+","+next.id, "new", []byte("fresh")); n != 1 || err != "" {
				t.Fatalf("batch n=%d err=%s", n, err)
			}
			if got, err := next.receive("new"); err != nil || !bytes.Equal(got, []byte("fresh")) {
				t.Fatalf("reconnect got %q: %v", got, err)
			}
			if _, err := h.Close(nil, next.id); err != "" {
				t.Fatal(err)
			}
			next.waitClosed(t)
			if _, err := h.GetAgent(next.id); err == nil || h.GetAgentNum() != 0 {
				t.Fatal("kicked agent still registered")
			}
		})
	}
}

func TestGatewayHandshakeRejection(t *testing.T) {
	for _, tc := range []struct{ name, first string }{
		{"pingBeforeConnect", "\xc0\x00"},
		{"incompleteConnect", "\x10\x14\x00"},
		{"timeout", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newAgentGate(gate.OverTime(100 * time.Millisecond))
			p := g.open(t, "tcp")
			if tc.first != "" {
				p.sendBytes(t, tc.first)
			}
			p.waitClosed(t)
			if p.agent.ProtocolOK() || p.agent.GetSession() != nil || g.GetGateHandler().GetAgentNum() != 0 || len(g.registered) != 0 {
				t.Fatal("handshake failure registered an agent")
			}
		})
	}
}

func TestGatewayHandshakeDeadlineExpiresOnlyDuringLogin(t *testing.T) {
	for _, transport := range []string{"tcp", "websocket"} {
		t.Run(transport, func(t *testing.T) {
			g := newAgentGate(gate.OverTime(250 * time.Millisecond))
			healthy := g.connect(t, transport)
			// Let the second handshake time out on the same gate, past the
			// original login deadline of the first, established session.
			stalled := g.open(t, transport)
			stalled.sendBytes(t, "\x10\x14")
			stalled.waitClosed(t)
			if stalled.agent.ProtocolOK() || g.GetGateHandler().GetAgentNum() != 1 {
				t.Fatal("incorrect session count after timeout")
			}
			healthy.sendBytes(t, "\xc0\x00")
			healthy.expect(t, "\xd0\x00")
		})
	}
}

func TestGatewayBusySessionControlFrames(t *testing.T) {
	for _, transport := range []string{"tcp", "websocket"} {
		t.Run(transport, func(t *testing.T) {
			started, release := make(chan struct{}, 1), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			route := testRoute(func(_ gate.Session, topic string, body []byte) (bool, interface{}, error) {
				if topic == "game/wait" {
					started <- struct{}{}
					<-release
				}
				return true, string(body), nil
			})
			g := newAgentGate(gate.SetRouteHandler(route))
			busy := g.connect(t, transport)
			other := g.connect(t, transport)
			slots := g.opts.ConcurrentTasks
			for i := range slots {
				busy.publish(t, i+1, "game/wait", []byte("pending"))
				select {
				case <-started:
				case <-time.After(2 * time.Second):
					t.Fatalf("request %d was not dispatched", i+1)
				}
			}
			busy.publish(t, slots+1, "game/overflow", nil)
			busy.expectReply(t, "game/overflow", "", "the work queue is full!")
			// PING, SUBSCRIBE and UNSUBSCRIBE are MQTT control frames, not
			// business requests. They must keep working with all slots busy.
			busy.sendBytes(t, "\xc0\x00\x82\x06\x00\x07\x00\x01a\x02\xa2\x05\x00\x08\x00\x01a")
			busy.expect(t, "\xd0\x00\x90\x03\x00\x07\x00\xb0\x02\x00\x08")
			other.publish(t, 3, "game/play", []byte("ok"))
			other.expectReply(t, "game/play", "ok", "")
			if busy.agent.RevNum() != int64(slots) || other.agent.RevNum() != 1 || g.GetGateHandler().GetAgentNum() != 2 {
				t.Fatal("wrong dispatch count or dropped session")
			}
			unblock()
			for range slots {
				busy.expectReply(t, "game/wait", "pending", "")
			}
		})
	}
}

func TestGatewayQoS2ControlExchange(t *testing.T) {
	// A one-way route has no application reply. Verify both MQTT control
	// handshakes and the packet IDs independently of the business callback.
	routed := make(chan string, 1)
	g := newAgentGate(gate.SetRouteHandler(testRoute(func(_ gate.Session, topic string, b []byte) (bool, interface{}, error) {
		routed <- topic + ":" + string(b)
		return false, nil, nil
	})))
	p := g.connect(t, "websocket")
	topic := "game/notify"
	if err := mqtt.WritePack(mqtt.GetPubPack(2, 0, 0x1234, &topic, []byte("data")), p.w); err != nil {
		t.Fatal(err)
	}
	p.expect(t, "\x50\x02\x12\x34")
	p.sendBytes(t, "\x62\x02\x12\x34")
	p.expect(t, "\x70\x02\x12\x34")
	select {
	case got := <-routed:
		if got != "game/notify:data" {
			t.Fatal(got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("one-way route was not called")
	}
	p.sendBytes(t, "\x50\x02\x56\x78")
	p.expect(t, "\x62\x02\x56\x78")
	p.sendBytes(t, "\x70\x02\x56\x78\xc0\x00")
	p.expect(t, "\xd0\x00")
}

func TestGatewayLateReplyAfterReconnect(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	attempted := make(chan string, 1)
	g := newAgentGate(gate.SetRouteHandler(testRoute(func(_ gate.Session, topic string, b []byte) (bool, interface{}, error) {
		if topic == "game/old" {
			close(started)
			<-release
		}
		return true, string(b), nil
	})), gate.SetSendMessageHook(func(s gate.Session, topic string, b []byte) ([]byte, error) {
		if topic == "game/old" {
			attempted <- s.GetSessionID()
		}
		return b, nil
	}))
	h := g.GetGateHandler()
	old := g.connect(t, "tcp")
	if _, err := h.Bind(nil, old.id, "42"); err != "" {
		t.Fatal(err)
	}
	old.publish(t, 1, "game/old", []byte("stale"))
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("old request did not start")
	}
	old.Close()
	old.waitClosed(t)
	next := g.connect(t, "websocket")
	if _, err := h.Bind(nil, next.id, "42"); err != "" {
		t.Fatal(err)
	}
	unblock()
	select {
	case id := <-attempted:
		if id != old.id {
			t.Fatalf("late reply sent to %s", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("old request never returned")
	}
	// Reuse the same MQTT packet ID on the new connection.
	next.publish(t, 1, "game/new", []byte("fresh"))
	next.expectReply(t, "game/new", "fresh", "")
	if next.agent.SendNum() != 1 || h.GetAgentNum() != 1 {
		t.Fatal("old connection affected the replacement")
	}
}
