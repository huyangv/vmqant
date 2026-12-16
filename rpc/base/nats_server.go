// Copyright 2014 mqant Author. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package defaultrpc

import (
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/huyangv/vmqant/log"
	"github.com/huyangv/vmqant/module"
	mqrpc "github.com/huyangv/vmqant/rpc"
	rpcpb "github.com/huyangv/vmqant/rpc/pb"
	"github.com/nats-io/nats.go"
	"google.golang.org/protobuf/proto"
)

// NATSRequestLimiter 允许模块独立设置 RPC 请求订阅的最大积压条数和字节数。
// 未实现此接口的模块沿用共享连接的同步订阅配置。
type NATSRequestLimiter interface {
	NATSRequestPendingLimits() (messages, bytes int)
}

type NatsServer struct {
	call_chan chan mqrpc.CallInfo
	addr      string
	app       module.App
	server    *RPCServer
	done      chan bool
	stopeds   chan bool
	subs      *nats.Subscription
	isClose   atomic.Bool
}

func setAddrs(addrs []string) []string {
	var cAddrs []string
	for _, addr := range addrs {
		if len(addr) == 0 {
			continue
		}
		if !strings.HasPrefix(addr, "nats://") {
			addr = "nats://" + addr
		}
		cAddrs = append(cAddrs, addr)
	}
	if len(cAddrs) == 0 {
		cAddrs = []string{nats.DefaultURL}
	}
	return cAddrs
}

func NewNatsServer(app module.App, s *RPCServer) (*NatsServer, error) {
	server := new(NatsServer)
	server.server = s
	server.done = make(chan bool)
	server.stopeds = make(chan bool)
	server.isClose.Store(false)
	server.app = app
	server.addr = nats.NewInbox()
	go func() {
		server.on_request_handle()
		safeClose(server.stopeds)
	}()
	return server, nil
}
func (s *NatsServer) Addr() string {
	return s.addr
}

func safeClose(ch chan bool) {
	defer func() {
		if recover() != nil {
			// close(ch) panic occur
		}
	}()

	close(ch) // panic if ch is closed
}

/*
*
注销消息队列
*/
func (s *NatsServer) Shutdown() (err error) {
	s.isClose.Store(true)
	safeClose(s.done)
	select {
	case <-s.stopeds:
		//等待nats注销完成
	}
	return
}

func (s *NatsServer) Callback(callinfo *mqrpc.CallInfo) error {
	body, err := s.MarshalResult(callinfo.Result)
	if err != nil {
		return err
	}
	reply_to := callinfo.Props["reply_to"].(string)
	return s.app.Transport().Publish(reply_to, body)
}

/*
*
接收请求信息
*/
func (s *NatsServer) on_request_handle() (err error) {
	defer recoverRequest()
	if limits, ok := s.server.module.(NATSRequestLimiter); ok {
		messages, bytes := limits.NATSRequestPendingLimits()
		const initialDelay = 100 * time.Millisecond
		delay := initialDelay
		for !s.isClose.Load() {
			err := s.serveLimited(messages, bytes)
			switch err {
			case nil:
				delay = initialDelay
				continue
			case nats.ErrConnectionClosed, nats.ErrConnectionDraining, nats.ErrInvalidConnection, nats.ErrBadSubscription:
				// 旧连接已关闭或订阅在设置上限时失效，等待后重新获取连接。
				log.Warning("NatsServer subscribe %s: %v, retry in %v", s.server.module.GetType(), err, delay)
			default:
				log.Error("NatsServer subscribe %s: %v", s.server.module.GetType(), err)
				return err
			}
			select {
			case <-s.done:
				return nil
			case <-time.After(delay):
				delay = min(delay*2, time.Second)
			}
		}
		return nil
	}
	s.subs, err = s.app.Transport().SubscribeSync(s.addr)
	if err != nil {
		return err
	}

	go func() {
		select {
		case <-s.done:
			//服务关闭
		}
		s.subs.Unsubscribe()
	}()

	for !s.isClose.Load() {
		m, err := s.subs.NextMsg(time.Minute)
		if s.isClose.Load() {
			break
		}
		if err != nil && err == nats.ErrTimeout {
			//fmt.Println(err.Error())
			//log.Warning("NatsServer error with '%v'",err)
			if !s.subs.IsValid() {
				//订阅已关闭，需要重新订阅
				s.subs, err = s.app.Transport().SubscribeSync(s.addr)
				if err != nil {
					log.Error("NatsServer SubscribeSync[1] error with '%v'", err)
					continue
				}
			}
			continue
		} else if err != nil {
			log.Warning("NatsServer error with '%v'", err)
			if !s.subs.IsValid() {
				//订阅已关闭，需要重新订阅
				s.subs, err = s.app.Transport().SubscribeSync(s.addr)
				if err != nil {
					log.Error("NatsServer SubscribeSync[2] error with '%v'", err)
					continue
				}
			}
			continue
		}

		s.handleRequest(m)
	}
	return nil
}

// SubscribeSync 的通道容量由整条连接决定。自定义上限时使用 NATS 的串行回调，
// 让两个上限只作用于这个请求订阅，保持共享连接和单路 RPC 分发。
func (s *NatsServer) serveLimited(messages, bytes int) error {
	sub, err := s.app.Transport().Subscribe(s.addr, func(m *nats.Msg) {
		defer recoverRequest()
		if !s.isClose.Load() {
			s.handleRequest(m)
		}
	})
	if err != nil {
		return err
	}
	closed := make(chan struct{})
	sub.SetClosedHandler(func(string) { close(closed) })
	if err := sub.SetPendingLimits(messages, bytes); err != nil {
		_ = sub.Unsubscribe()
		return err
	}
	slow := sub.StatusChanged(nats.SubscriptionSlowConsumer)
	for {
		select {
		case <-slow:
			log.Warning("NatsServer error with '%v'", nats.ErrSlowConsumer)
		case <-closed:
			return nil
		case <-s.done:
			_ = sub.Unsubscribe()
			<-closed // 等待正在执行的分发退出。
			return nil
		}
	}
}

func recoverRequest() {
	if r := recover(); r != nil {
		buf := make([]byte, 1024)
		n := runtime.Stack(buf, false)
		log.Error("%v\n ----Stack----\n%s", r, buf[:n])
		fmt.Println(string(buf[:n]))
	}
}

func (s *NatsServer) handleRequest(m *nats.Msg) {
	info, err := s.Unmarshal(m.Data)
	if err != nil {
		fmt.Println("error ", err)
		return
	}
	s.server.Call(&mqrpc.CallInfo{
		RPCInfo: info,
		Props:   map[string]interface{}{"reply_to": info.ReplyTo},
		Agent:   s,
	})
}

func (s *NatsServer) Unmarshal(data []byte) (*rpcpb.RPCInfo, error) {
	//fmt.Println(msg)
	//保存解码后的数据，Value可以为任意数据类型
	var rpcInfo rpcpb.RPCInfo
	err := proto.Unmarshal(data, &rpcInfo)
	if err != nil {
		return nil, err
	} else {
		return &rpcInfo, err
	}

	panic("bug")
}

// goroutine safe
func (s *NatsServer) MarshalResult(resultInfo *rpcpb.ResultInfo) ([]byte, error) {
	//log.Error("",map2)
	b, err := proto.Marshal(resultInfo)
	return b, err
}
