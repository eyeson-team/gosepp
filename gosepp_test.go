package gosepp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// newServer starts a local websocket server which answers every received
// text message with reply. If dropAfterFirst is set, the
// connection is closed after the first message to force a reconnect.
func newServer(t *testing.T, reply string, dropAfterFirst bool) *httptest.Server {
	upgrader := websocket.Upgrader{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			mt, _, err := c.ReadMessage()
			if err != nil {
				return
			}
			if mt == websocket.TextMessage {
				c.WriteMessage(websocket.TextMessage, []byte(reply))
				if dropAfterFirst {
					return
				}
			}
		}
	}))
}

const memberlistMsg = `{"type":"memberlist","data":{}}`

func wsURL(s *httptest.Server) string {
	return "ws" + strings.TrimPrefix(s.URL, "http")
}

func waitConnected(t *testing.T, sepp *GoSepp) {
	t.Helper()
	select {
	case connected := <-sepp.ConnectStatusCh():
		if !connected {
			t.Fatal("failed to connect")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout connecting")
	}
}

// drain keeps reading the channels of sepp so the receiver never blocks.
func drain(sepp *GoSepp) {
	go func() {
		for range sepp.RcvCh() {
		}
	}()
	go func() {
		for range sepp.ConnectStatusCh() {
		}
	}()
}

func TestSendWhileStopping(t *testing.T) {
	srv := newServer(t, memberlistMsg, false)
	defer srv.Close()

	sepp, err := NewGoSepp(wsURL(srv), "token", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitConnected(t, sepp)
	drain(sepp)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for sepp.SendMsg(MsgBase{Type: MsgTypeCallStart}) == nil {
			}
		}()
	}

	time.Sleep(20 * time.Millisecond)
	sepp.Stop()
	wg.Wait()
}

func TestSendWhileReconnecting(t *testing.T) {
	srv := newServer(t, memberlistMsg, true)
	defer srv.Close()

	sepp, err := NewGoSepp(wsURL(srv), "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitConnected(t, sepp)
	drain(sepp)

	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		sepp.SendMsg(MsgBase{Type: MsgTypeCallStart})
	}
	sepp.Stop()
}

func TestStopWhileReconnecting(t *testing.T) {
	srv := newServer(t, memberlistMsg, false)
	url := wsURL(srv)
	srv.Close() // nothing listening: connect keeps failing

	sepp, err := NewGoSepp(url, "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// let it fail to connect twice without anyone reading ConnectStatusCh
	time.Sleep(2500 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		sepp.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return")
	}
}

func TestCallUseWhileClosing(t *testing.T) {
	srv := newServer(t, `{"type":"call_accepted","data":{"call_id":"call-1"}}`, false)
	defer srv.Close()

	call, err := NewCall(&CallInfo{SigEndpoint: wsURL(srv)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, _, err := call.Start(ctx, Sdp{}, "test"); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for call.TurnOffVideo(ctx, true) == nil {
		}
	}()

	time.Sleep(20 * time.Millisecond)
	call.Close()
	wg.Wait()
}
