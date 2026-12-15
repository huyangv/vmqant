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
package mqtt

import (
	"bufio"
	"io"
	"net"
	"testing"
	"time"
)

func TestConnet(t *testing.T) {
	// Set the listener
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	peer, err := net.DialTimeout("tcp", l.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	deadline := time.Now().Add(3 * time.Second)
	if err := peer.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	// MQTT 3.1.1 CONNECT, client ID "id", user "u", password "p".
	if _, err := peer.Write([]byte("\x10\x14\x00\x04MQTT\x04\xc2\x00\x3c\x00\x02id\x00\x01u\x00\x01p")); err != nil {
		t.Fatal(err)
	}
	conn, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	pack, err := ReadPack(r, 65535)
	if err != nil {
		t.Fatal(err)
	}
	// Check the pack
	c := pack.variable.(*Connect)
	if *c.uname != "u" || *c.upassword != "p" || *c.id != "id" {
		t.Fatal("incorrect CONNECT fields")
	}
	// Return the connection ack
	pack = new(Pack)
	pack.msg_type = CONNACK

	ack := new(Connack)
	ack.return_code = 0
	pack.variable = ack

	if err := WritePack(pack, w); err != nil {
		t.Error(err)
		return
	}

	pack = new(Pack)
	pack.qos_level = 1
	pack.dup_flag = 0
	pack.msg_type = PUBLISH
	pub := new(Publish)
	pub.mid = 1
	s := "chat"
	pub.topic_name = &s
	pub.msg = []byte("Hello push server")
	pack.variable = pub
	if err := WritePack(pack, w); err != nil {
		t.Error(err)
		return
	}

	in := bufio.NewReader(peer)
	var header [4]byte
	if _, err := io.ReadFull(in, header[:]); err != nil || header != [4]byte{0x20, 2, 0, 0} {
		t.Fatalf("CONNACK %x: %v", header, err)
	}
	got, err := ReadPack(in, 65535)
	if err != nil || got.GetType() != PUBLISH || string(got.variable.(*Publish).msg) != "Hello push server" {
		t.Fatalf("bad push: %v", err)
	}
	if _, err := peer.Write([]byte{0x40, 2, 0, 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPack(r, 65535); err != nil {
		t.Error(err)
	}
}
