// Copyright 2014 loolgame Author. All Rights Reserved.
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
package basegate

import (
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
)

func TestSettingsRangeReentrant(t *testing.T) {
	s, err := NewSessionByMap(nil, map[string]interface{}{
		"Topic": "original", "Settings": map[string]string{"a": "1", "b": "2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	seen := make(map[string]string)
	var topic string
	go func() {
		defer close(done)
		s.SettingsRange(func(k, v string) bool {
			if len(seen) == 0 {
				topic = s.GetTopic()
				s.SetTopic("changed")
				s.SetSettings(map[string]string{"c": "3"})
			}
			seen[k] = v
			return true
		})
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("session callback deadlocked")
	}
	if topic != "original" || s.GetTopic() != "changed" || !maps.Equal(seen, map[string]string{"a": "1", "b": "2"}) ||
		!maps.Equal(s.CloneSettings(), map[string]string{"c": "3"}) {
		t.Fatalf("unexpected snapshot or session updates: %q %q %v %v", topic, s.GetTopic(), seen, s.CloneSettings())
	}
	s.SetSettings(seen)
	calls := 0
	s.SettingsRange(func(string, string) bool { calls++; return false })
	if calls != 1 {
		t.Fatalf("callback invoked %d times after early stop", calls)
	}
}

func TestSession(t *testing.T) {
	session := &SessionImp{ // 使用辅助函数设置域的值
		IP:      *proto.String("127.0.0.1"),
		Network: *proto.String("tcp"),
	} // 进行编码
	session.Settings = map[string]string{"isLogin": "true"}
	data, err := proto.Marshal(session)
	if err != nil {
		t.Fatalf("marshaling error: %v", err)
	} // 进行解码
	newSession := &SessionImp{}
	err = proto.Unmarshal(data, newSession)
	if err != nil {
		t.Fatalf("unmarshaling error: %v", err)
	} // 测试结果
	if newSession.GetSettings() == nil {
		t.Fatalf("data mismatch Settings == nil")
	} else {
		if newSession.GetSettings()["isLogin"] != "true" {
			t.Fatalf("data mismatch %q != %q", session.GetSettings()["isLogin"], newSession.GetSettings()["isLogin"])
		}
	}

}

func TestSessionagent_Serializable(t *testing.T) {
	session, err := NewSessionByMap(nil, map[string]interface{}{
		"IP": "IP",
	})
	if err != nil {
		t.Fatalf("NewSessionByMap error: %v", err)
	}
	settings := map[string]string{"a": "a"}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { //開一個協程寫map
		defer wg.Done()
		for j := 0; j < 1000000; j++ {
			_session := session.Clone()
			session.Serializable()
			session.SetLocalKV("ff", "sss")
			session.ImportSettings(settings)
			_session.Set("TestTopic", fmt.Sprintf("set %v", j))
			_session.SetTopic("ttt")
			_session.Serializable()
			a, ok := session.Load("a")
			if a != "a" || ok != true {
				t.Errorf("Load(a) = %q, %t", a, ok)
				return
			}
			cs := session.CloneSettings()
			for k, v := range settings {
				if _, ok := cs[k]; ok {
					//不用替换
				} else {
					cs[k] = v
				}
			}
		}
	}()
	wg.Add(1)
	go func() { //開一個協程讀map
		for j := 0; j < 1000000; j++ {
			session.Clone()
			session.Serializable()
			session.SetLocalKV("ff", "sss")
			session.ImportSettings(settings)
			session.SetTopic("ttt")
			//fmt.Println("Serializable", b)
		}
		wg.Done()
	}()
	wg.Wait()
}
