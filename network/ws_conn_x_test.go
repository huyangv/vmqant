package network

import (
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

func TestWSConcurrentClose(t *testing.T) {
	done := make(chan struct{})
	srv := httptest.NewServer(websocket.Handler(func(c *websocket.Conn) {
		defer close(done)
		conn := newWSConn(c)
		_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
		var wg sync.WaitGroup
		for i := range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if i%2 == 0 {
					conn.Destroy()
				} else {
					_ = conn.Close()
				}
			}()
		}
		wg.Wait()
	}))
	defer srv.Close()
	peer, err := websocket.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/mqtt", "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("websocket close did not return")
	}
}
