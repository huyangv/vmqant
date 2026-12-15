package basegate

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/huyangv/vmqant/conf"
	"github.com/huyangv/vmqant/gate/base/mqtt"
	"golang.org/x/net/websocket"
)

// Use real loopback sockets. The first endpoints in SendBatch stop reading,
// while healthy peers keep sending QoS 1 requests during the same broadcasts.
// VMQANT_LOAD=1 go test -run TestGatewayLoad -count=3 -v ./gate/base
func TestGatewayLoad(t *testing.T) {
	if os.Getenv("VMQANT_LOAD") != "1" {
		t.Skip("opt-in loopback load test")
	}
	t.Run("control", func(t *testing.T) { runGatewayLoad(t, 0, false) })
	for _, slow := range []int{4, 16} {
		t.Run(fmt.Sprintf("write-timeout-%d", slow), func(t *testing.T) { runGatewayLoad(t, slow, false) })
		t.Run(fmt.Sprintf("backlog-%d", slow), func(t *testing.T) { runGatewayLoad(t, slow, true) })
	}
}

type echoPeer struct{ client *mqtt.Client }

func (p *echoPeer) OnRecover(packet *mqtt.Pack) {
	if pub, ok := packet.GetVariable().(*mqtt.Publish); ok {
		_ = p.client.WriteMsg(*pub.GetTopic(), pub.GetMsg())
	}
}

func loadSocket(t *testing.T, ws, slow bool) (net.Conn, net.Conn) {
	t.Helper()
	if !ws {
		l, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		peer, err := net.DialTimeout("tcp", l.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		server, err := l.AcceptTCP()
		if err != nil {
			t.Fatal(err)
		}
		if slow {
			if err := server.SetWriteBuffer(4096); err != nil {
				t.Fatal(err)
			}
			if err := peer.(*net.TCPConn).SetReadBuffer(4096); err != nil {
				t.Fatal(err)
			}
		}
		return server, peer
	}
	accept := make(chan net.Conn, 1)
	released := make(chan struct{})
	host := httptest.NewUnstartedServer(websocket.Handler(func(conn *websocket.Conn) {
		conn.PayloadType = websocket.BinaryFrame
		accept <- conn
		<-released
	}))
	if slow {
		host.Config.ConnState = func(conn net.Conn, state http.ConnState) {
			if state == http.StateNew {
				_ = conn.(*net.TCPConn).SetWriteBuffer(4096)
			}
		}
	}
	host.Start()
	t.Cleanup(func() { close(released); host.Close() })
	peer, err := websocket.Dial("ws"+strings.TrimPrefix(host.URL, "http")+"/mqtt", "", host.URL)
	if err != nil {
		t.Fatal(err)
	}
	peer.PayloadType = websocket.BinaryFrame
	return <-accept, peer
}

const (
	loadPeers    = 64
	loadRounds   = 2400
	requestEvery = 40
)

type timings struct {
	push, reply []time.Duration
	err         error
}

func measurePeer(conn net.Conn, start time.Time) (m timings) {
	reader := bufio.NewReader(conn)
	writer := bufio.NewWriter(conn)
	ack := 0
	for len(m.push) < loadRounds || len(m.reply) < loadRounds/requestEvery || ack < loadRounds/requestEvery {
		p, err := mqtt.ReadPack(reader, 65535)
		if err != nil {
			m.err = err
			return
		}
		now := time.Since(start)
		if p.GetType() == mqtt.PUBACK {
			ack++
			if p.GetVariable().(*mqtt.Puback).GetMid() != ack {
				m.err = errors.New("wrong PUBACK")
				return
			}
			continue
		}
		pub, ok := p.GetVariable().(*mqtt.Publish)
		if !ok || len(pub.GetMsg()) < 16 {
			m.err = errors.New("unexpected packet")
			return
		}
		msg := pub.GetMsg()
		id := int(binary.BigEndian.Uint64(msg))
		latency := now - time.Duration(binary.BigEndian.Uint64(msg[8:]))
		if *pub.GetTopic() == "game/reply" {
			if id != len(m.reply)+1 {
				m.err = fmt.Errorf("wrong reply %d after %d", id, len(m.reply))
				return
			}
			m.reply = append(m.reply, latency)
			continue
		}
		if id != len(m.push) || *pub.GetTopic() != "game/push" || len(msg) != 2048 {
			m.err = fmt.Errorf("wrong push %d after %d", id, len(m.push))
			return
		}
		m.push = append(m.push, latency)
		if len(m.push)%requestEvery == 0 {
			seq := len(m.push) / requestEvery
			topic := "game/reply"
			binary.BigEndian.PutUint64(msg, uint64(seq))
			binary.BigEndian.PutUint64(msg[8:], uint64(time.Since(start)))
			if err := mqtt.WritePack(mqtt.GetPubPack(1, 0, seq, &topic, msg[:16]), writer); err != nil {
				m.err = err
				return
			}
		}
	}
	return
}

func runGatewayLoad(t *testing.T, slow int, preload bool) {
	h := NewGateHandler(nil)
	var ids []string
	start := time.Now()
	results := make(chan timings, loadPeers)
	stopped := make(chan error, slow)
	for i := 0; i < slow+loadPeers; i++ {
		server, peer := loadSocket(t, i%2 == 1, i < slow)
		if err := peer.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
			t.Fatal(err)
		}
		conn := &stalledConn{socket: server, writing: make(chan struct{})}
		echo := &echoPeer{}
		timeout := 300
		if i < slow {
			timeout = 1
		}
		client := mqtt.NewClient(conf.Mqtt{WriteTimeout: timeout}, echo, bufio.NewReader(server), bufio.NewWriterSize(conn, 2048), conn, 45, 65535)
		echo.client = client
		id := fmt.Sprint(i)
		ids = append(ids, id)
		h.sessions.Store(id, batchPeer{write: client.WriteMsg})
		if i < slow && preload {
			// Queue a burst before the writer starts. Only a real write timeout
			// should close a peer that never resumes reading.
			body := make([]byte, 1<<20)
			for range 5 {
				if err := client.WriteMsg("game/slow", body); err != nil {
					t.Fatal(err)
				}
			}
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			err := client.Listen_loop()
			h.sessions.Delete(id)
			if i < slow {
				stopped <- err
			}
		}()
		t.Cleanup(func() {
			_ = peer.Close()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Error("stuck connection", id)
			}
		})
		if i >= slow {
			go func() { results <- measurePeer(peer, start) }()
		} else if preload {
			select {
			case <-conn.writing:
			case <-time.After(2 * time.Second):
				t.Fatal("slow socket not writing")
			}
		}
	}
	list := strings.Join(ids, ",")
	body := make([]byte, 2048)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	var dispatch []time.Duration
	for i := 0; i < loadRounds; i++ {
		<-tick.C
		now := time.Now()
		binary.BigEndian.PutUint64(body, uint64(i))
		binary.BigEndian.PutUint64(body[8:], uint64(now.Sub(start)))
		if i%2 == 0 {
			h.SendBatch(nil, list, "game/push", body)
		} else {
			h.BroadCast(nil, "game/push", body)
		}
		dispatch = append(dispatch, time.Since(now))
	}
	var pushes, replies []time.Duration
	for range loadPeers {
		m := <-results
		if m.err != nil {
			t.Fatalf("slow=%d after %d pushes: %v", slow, len(m.push), m.err)
		}
		pushes = append(pushes, m.push...)
		replies = append(replies, m.reply...)
	}
	for range slow {
		select {
		case err := <-stopped:
			var netErr net.Error
			if !errors.Is(err, mqtt.ErrWriteFailed) || !errors.As(err, &netErr) || !netErr.Timeout() {
				t.Fatalf("unexpected slow peer exit %v", err)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("stalled peer was not disconnected")
		}
	}
	p99 := func(v []time.Duration) time.Duration { slices.Sort(v); return v[len(v)*99/100].Round(time.Microsecond) }
	// A single blocked fanout may be invisible in P99.
	t.Logf("healthy=%d slow_closed=%d pushes=%d replies=%d dispatch_p99=%s push_p99=%s reply_p99=%s max_dispatch=%s max_push=%s elapsed=%s", loadPeers, slow, len(pushes), len(replies), p99(dispatch), p99(pushes), p99(replies), slices.Max(dispatch), slices.Max(pushes), time.Since(start).Round(time.Millisecond))
}
