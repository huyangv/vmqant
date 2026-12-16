package defaultrpc

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/huyangv/vmqant/conf"
	"github.com/huyangv/vmqant/module"
	mqrpc "github.com/huyangv/vmqant/rpc"
	rpcpb "github.com/huyangv/vmqant/rpc/pb"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type requestTestApp struct{ clientTestApp }

func (requestTestApp) GetSettings() conf.Config { return conf.Config{} }

type requestModule struct{ module.Module }

func (requestModule) GetType() string { return "test" }

type limitedRequestModule struct {
	requestModule
	messages, bytes int
}

func (m limitedRequestModule) NATSRequestPendingLimits() (int, int) {
	return m.messages, m.bytes
}

// 用真实串行回调阻塞第一条请求，独立触发条数和字节上限。NATS 会把执行中的回调计入积压。
func TestNATSRequestPendingLimits(t *testing.T) {
	block, err := proto.Marshal(&rpcpb.RPCInfo{Fn: "block"})
	require.NoError(t, err)
	ping, err := proto.Marshal(&rpcpb.RPCInfo{Fn: "ping"})
	require.NoError(t, err)
	const count = 8
	size := len(block) + (count-1)*len(ping)
	for name, limits := range map[string]limitedRequestModule{
		"messages": {messages: count, bytes: 2 * size},
		"bytes":    {messages: 2 * count, bytes: size},
	} {
		t.Run(name, func(t *testing.T) {
			nc := testClientConn(t)
			app := requestTestApp{clientTestApp{conn: nc}}
			slow := make(chan *nats.Subscription, 1)
			nc.SetErrorHandler(func(_ *nats.Conn, sub *nats.Subscription, err error) {
				if err == nats.ErrSlowConsumer {
					select {
					case slow <- sub:
					default:
					}
				}
			})
			rpc := &RPCServer{app: app, module: limits, functions: make(map[string]*mqrpc.FunctionInfo)}
			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			rpc.Register("block", func() (interface{}, string) {
				close(started)
				<-release
				return nil, ""
			})
			var calls atomic.Int32
			rpc.Register("ping", func() (interface{}, string) {
				calls.Add(1)
				return nil, ""
			})
			server, err := NewNatsServer(app, rpc)
			require.NoError(t, err)
			t.Cleanup(func() { _ = server.Shutdown() })
			waitSubscribed := func() {
				require.Eventually(t, func() bool { return nc.NumSubscriptions() == 1 }, 5*time.Second, time.Millisecond)
				require.NoError(t, nc.Flush())
			}
			waitSubscribed()
			require.NoError(t, nc.Publish(server.Addr(), block))
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("first request did not start")
			}
			for range count {
				require.NoError(t, nc.Publish(server.Addr(), ping))
			}
			var sub *nats.Subscription
			select {
			case sub = <-slow:
			case <-time.After(5 * time.Second):
				t.Fatal("expected slow consumer on first excess request")
			}
			messages, bytes, err := sub.PendingLimits()
			require.NoError(t, err)
			require.Equal(t, limits.messages, messages)
			require.Equal(t, limits.bytes, bytes)
			drops, err := sub.Dropped()
			require.NoError(t, err)
			require.Equal(t, 1, drops)
			require.Zero(t, calls.Load())
			unblock()
			require.Eventually(t, func() bool { return calls.Load() == count-1 }, 5*time.Second, time.Millisecond)

			require.NoError(t, sub.Unsubscribe())
			waitSubscribed()
			require.NoError(t, nc.Publish(server.Addr(), ping))
			require.Eventually(t, func() bool { return calls.Load() == count }, 5*time.Second, time.Millisecond)
			require.NoError(t, server.Shutdown())
			require.Zero(t, nc.NumSubscriptions())
		})
	}
}

func TestNATSRequestDefaults(t *testing.T) {
	nc := testClientConn(t)
	app := requestTestApp{clientTestApp{conn: nc}}
	server, err := NewNatsServer(app, &RPCServer{module: requestModule{}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Shutdown() })
	require.Eventually(t, func() bool { return nc.NumSubscriptions() == 1 }, 5*time.Second, time.Millisecond)
	require.NoError(t, server.Shutdown())
	require.NotNil(t, server.subs)
	require.Equal(t, nats.SyncSubscription, server.subs.Type())
}

// 旧连接关闭后，前两次重订阅仍只能拿到旧连接，第三次才能取得新连接。
func TestNATSRequestResubscribeRetry(t *testing.T) {
	for _, mode := range []string{"recover", "stop"} {
		t.Run(mode, func(t *testing.T) {
			initial := testClientConn(t)
			restored, err := nats.Connect(initial.ConnectedUrl(), nats.NoReconnect())
			require.NoError(t, err)
			t.Cleanup(restored.Close)
			app := &retryClientTestApp{
				App:      requestTestApp{clientTestApp{conn: initial}},
				initial:  initial,
				restored: restored,
				attempts: make(chan time.Time, 8),
			}
			limits := limitedRequestModule{messages: 8, bytes: 128}
			rpc := &RPCServer{app: app, module: limits, functions: make(map[string]*mqrpc.FunctionInfo)}
			var calls atomic.Int32
			rpc.Register("ping", func() (interface{}, string) {
				calls.Add(1)
				return nil, ""
			})
			server, err := NewNatsServer(app, rpc)
			require.NoError(t, err)
			t.Cleanup(func() { _ = server.Shutdown() })
			ping, err := proto.Marshal(&rpcpb.RPCInfo{Fn: "ping"})
			require.NoError(t, err)
			checkDelivery := func(nc *nats.Conn, want int32) {
				t.Helper()
				require.Eventually(t, func() bool { return nc.NumSubscriptions() == 1 }, 2*time.Second, time.Millisecond)
				require.NoError(t, nc.Flush())
				require.NoError(t, nc.Publish(server.Addr(), ping))
				require.Eventually(t, func() bool { return calls.Load() == want }, 2*time.Second, time.Millisecond)
			}
			checkDelivery(initial, 1)
			initial.Close()
			var previous time.Time
			for i := range 3 {
				select {
				case now := <-app.attempts:
					if i > 0 {
						require.GreaterOrEqual(t, now.Sub(previous), time.Duration(i)*100*time.Millisecond)
					}
					previous = now
				case <-server.stopeds:
					t.Fatal("request loop exited before transport recovery")
				case <-time.After(2 * time.Second):
					t.Fatal("request subscription did not retry")
				}
				if mode == "stop" && i == 1 {
					start := time.Now()
					require.NoError(t, server.Shutdown())
					require.Less(t, time.Since(start), 150*time.Millisecond)
					require.Zero(t, restored.NumSubscriptions())
					return
				}
			}
			checkDelivery(restored, 2)
			// 通过真实的慢消费回调检查新订阅上的两个上限。
			slow := make(chan *nats.Subscription, 1)
			restored.SetErrorHandler(func(_ *nats.Conn, sub *nats.Subscription, err error) {
				if err == nats.ErrSlowConsumer {
					slow <- sub
				}
			})
			require.NoError(t, restored.Publish(server.Addr(), make([]byte, limits.bytes+1)))
			select {
			case sub := <-slow:
				messages, bytes, err := sub.PendingLimits()
				require.NoError(t, err)
				require.Equal(t, limits.messages, messages)
				require.Equal(t, limits.bytes, bytes)
			case <-time.After(2 * time.Second):
				t.Fatal("restored subscription did not enforce its byte limit")
			}
			require.NoError(t, server.Shutdown())
			require.Zero(t, restored.NumSubscriptions())
		})
	}
}
