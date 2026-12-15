package network_test

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/huyangv/vmqant/gate"
	basegate "github.com/huyangv/vmqant/gate/base"
	"github.com/huyangv/vmqant/gate/uriroute"
	"github.com/huyangv/vmqant/module"
	argsutil "github.com/huyangv/vmqant/rpc/util"
)

type routedCall struct {
	ctx    context.Context
	method string
	kinds  []string
	args   [][]byte
}

type recordingBackend struct {
	module.ServerSession
	calls chan routedCall
}

func (b *recordingBackend) CallArgs(ctx context.Context, method string, kinds []string, args [][]byte) (interface{}, string) {
	b.calls <- routedCall{ctx, method, kinds, args}
	return "done", ""
}

func (b *recordingBackend) CallNRArgs(method string, kinds []string, args [][]byte) error {
	b.calls <- routedCall{nil, method, kinds, args}
	return nil
}

func expectRPCCanceled(t *testing.T, ctx context.Context) {
	t.Helper()
	if ctx == nil {
		t.Fatal("request sent without context")
	}
	if _, ok := ctx.Deadline(); !ok {
		t.Fatal("no RPC timeout")
	}
	select {
	case <-ctx.Done():
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatalf("RPC ended with %v", ctx.Err())
		}
	case <-time.After(time.Second):
		t.Fatal("RPC timer still live after reply")
	}
}

func TestGatewayRequestRouting(t *testing.T) {
	for _, tc := range []struct{ name, transport, topic, method string }{
		{"default", "tcp", "game/HD_Move", "HD_Move"},
		{"uri", "websocket", "game://random/HD_Move", "/HD_Move"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newAgentGate()
			b := &recordingBackend{calls: make(chan routedCall, 4)}
			g.mod.backend = b
			suffix := "/4711"
			if tc.name == "uri" {
				g.opts.RouteHandler = uriroute.NewURIRoute(&g.mod)
				suffix = "?msg_id=4711"
			}
			p := g.connect(t, tc.transport)
			h := g.GetGateHandler()
			if _, err := h.Bind(nil, p.id, "42"); err != "" {
				t.Fatal(err)
			}
			if _, err := h.Set(nil, p.id, "room", "9"); err != "" {
				t.Fatal(err)
			}
			for i, req := range []struct {
				body  []byte
				kind  string
				reply bool
			}{
				{[]byte{0, 0xff, 1}, argsutil.BYTES, false},
				{[]byte("{\"x\":3}"), argsutil.MAP, true},
				{bytes.Repeat([]byte{0x7a}, 16384), argsutil.BYTES, true},
			} {
				topic := tc.topic
				if req.reply {
					topic += suffix
				}
				p.publish(t, 300+i, topic, req.body)
				var call routedCall
				select {
				case call = <-b.calls:
				case <-time.After(2 * time.Second):
					t.Fatal("request never reached backend")
				}
				if call.method != tc.method || len(call.kinds) != 2 || call.kinds[0] != gate.RPCParamSessionType || call.kinds[1] != req.kind || len(call.args) != 2 || !bytes.Equal(call.args[1], req.body) {
					t.Fatalf("unexpected backend call %s %v", call.method, call.kinds)
				}
				s, err := basegate.NewSession(nil, call.args[0])
				if err != nil || s.GetSessionID() != p.id || s.GetUserID() != "42" || s.Get("room") != "9" || s.GetTopic() != topic {
					t.Fatalf("bad session snapshot %v %v", s, err)
				}
				if !req.reply {
					if call.ctx != nil {
						t.Fatal("one-way request used CallArgs")
					}
					continue
				}
				p.expectReply(t, topic, "done", "")
				expectRPCCanceled(t, call.ctx)
			}
			if p.agent.RevNum() != 3 || p.agent.SendNum() != 2 {
				t.Fatalf("received=%d sent=%d", p.agent.RevNum(), p.agent.SendNum())
			}
		})
	}
}

func TestGatewayInvalidRoutesAndRecovery(t *testing.T) {
	g := newAgentGate()
	b := &recordingBackend{calls: make(chan routedCall, 4)}
	g.mod.backend = b
	p := g.connect(t, "tcp")
	for i, tc := range []struct{ topic, failure string }{
		{"bad", "Topic must be [moduleType@moduleID]/[handler]|[moduleType@moduleID]/[handler]/[msgid]"},
		{"game/Move/1", "Method(Move) must begin with 'HD_'"},
		{"offline/HD_Move/2", "Service(type:offline) not found"},
		{"game/HD_Move/3", "The JSON format is incorrect"},
	} {
		p.publish(t, 1+i, tc.topic, []byte("{bad}"))
		p.expectReply(t, tc.topic, "", tc.failure)
	}
	p.publish(t, 5, "game/HD_Move/4", []byte("{}"))
	p.expectReply(t, "game/HD_Move/4", "done", "")
	if len(b.calls) != 1 {
		t.Fatalf("invalid traffic reached backend, calls=%d", len(b.calls))
	}
}

func TestGatewayCustomReplyAndSendHook(t *testing.T) {
	g := newAgentGate(gate.SetSendMessageHook(func(_ gate.Session, topic string, body []byte) ([]byte, error) {
		switch topic {
		case "filtered":
			return nil, errors.New("filtered")
		case "binary":
			return append([]byte{0xab}, body...), nil
		}
		return body, nil
	}))
	g.opts.RouteHandler = testRoute(func(_ gate.Session, topic string, body []byte) (bool, interface{}, error) {
		if topic == "binary" {
			return true, g.mod.app.NewProtocolMarshal(body), nil
		}
		return true, nil, errors.New("rejected")
	})
	p := g.connect(t, "websocket")
	if _, err := g.GetGateHandler().Send(nil, p.id, "filtered", nil); err != "filtered" {
		t.Fatalf("hook error lost: %s", err)
	}
	p.publish(t, 1, "binary", []byte{0, 1, 2})
	if data, err := p.receive("binary"); err != nil || !bytes.Equal(data, []byte{0xab, 0, 1, 2}) {
		t.Fatalf("raw reply %x %v", data, err)
	}
	p.publish(t, 2, "reject", nil)
	p.expectReply(t, "reject", "", "rejected")
}

type typedBackend struct {
	module.ServerSession
	ctx   context.Context
	value string
}

func (b *typedBackend) Call(ctx context.Context, method string, args ...interface{}) (interface{}, string) {
	b.ctx = ctx
	if method != "/move" || len(args) != 2 || args[0].(gate.Session).GetTopic() != "game://node/move?msg_id=1" {
		return nil, "wrong call"
	}
	if args[1] == "bad" {
		return nil, "bad move"
	}
	return args[1], ""
}

func (b *typedBackend) CallNR(method string, args ...interface{}) error {
	if method != "/move" || len(args) != 2 {
		return errors.New("wrong call")
	}
	b.value = args[1].(string)
	return nil
}

func TestGatewayTypedURIContext(t *testing.T) {
	g := newAgentGate()
	b := new(typedBackend)
	route := uriroute.NewURIRoute(&g.mod, uriroute.CallTimeOut(5*time.Second),
		uriroute.Selector(func(_ gate.Session, _ string, u *url.URL) (module.ServerSession, error) {
			if u.Hostname() != "node" {
				return nil, errors.New("unexpected node")
			}
			return b, nil
		}),
		uriroute.DataParsing(func(_ string, _ *url.URL, msg []byte) (interface{}, error) { return string(msg), nil }),
	)
	s, err := basegate.NewSessionByMap(g.mod.app, map[string]interface{}{"Sessionid": "test"})
	if err != nil {
		t.Fatal(err)
	}
	const topic = "game://node/move"
	if reply, _, err := route.OnRoute(s, topic, []byte("one-way")); reply || err != nil || b.value != "one-way" || b.ctx != nil {
		t.Fatalf("one-way dispatch: %v %v", reply, err)
	}
	for _, body := range []string{"ok", "bad"} {
		b.ctx = nil
		reply, value, err := route.OnRoute(s, topic+"?msg_id=1", []byte(body))
		if !reply || (body == "ok" && (value != body || err != nil)) || (body == "bad" && (err == nil || err.Error() != "bad move")) {
			t.Fatalf("typed call %q: reply=%v value=%v err=%v", body, reply, value, err)
		}
		expectRPCCanceled(t, b.ctx)
	}
}
