package gosepp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Logger simple logging interface
type Logger interface {
	Error(format string, v ...interface{})
	Warn(format string, v ...interface{})
	Info(format string, v ...interface{})
	Debug(format string, v ...interface{})
	Trace(format string, v ...interface{})
}

type silentLogger struct{}

func (sl *silentLogger) Error(format string, v ...interface{}) {}
func (sl *silentLogger) Warn(format string, v ...interface{})  {}
func (sl *silentLogger) Info(format string, v ...interface{})  {}
func (sl *silentLogger) Debug(format string, v ...interface{}) {}
func (sl *silentLogger) Trace(format string, v ...interface{}) {}

// SeppEndpoint set default endpoint
const SeppEndpoint string = "wss://sig.eyeson.com/call"

// GoSepp Confserver signaling.
type GoSepp struct {
	wsURL             *url.URL
	wsClientMu        sync.Mutex
	wsClient          *websocket.Conn
	rcvCh             chan MsgInterface
	wsDialer          *websocket.Dialer
	senderWaitGroup   sync.WaitGroup
	receiverWaitGroup sync.WaitGroup
	sendCh            chan []byte
	connectStatusCh   chan bool
	receiverCtx       context.Context
	receiverCtxCancel context.CancelFunc
	authToken         string
	logger            Logger
}

// NewGoSepp returns a new GoSepp client.
func NewGoSepp(baseURL, authToken string, tlsConfig *tls.Config,
	logger Logger) (*GoSepp, error) {
	d := websocket.Dialer{TLSClientConfig: tlsConfig}
	parsedURL, err := url.Parse(baseURL)
	if err != nil {
		return nil, err
	}

	// if logger ist not set, use the silentLogger
	if logger == nil {
		logger = &silentLogger{}
	}

	receiverCtx, receiverCancel := context.WithCancel(context.Background())
	rtm := &GoSepp{
		wsURL:             parsedURL,
		rcvCh:             make(chan MsgInterface, 1),
		wsDialer:          &d,
		sendCh:            make(chan []byte, 1),
		connectStatusCh:   make(chan bool, 1),
		receiverCtx:       receiverCtx,
		receiverCtxCancel: receiverCancel,
		authToken:         authToken,
		logger:            logger}

	rtm.start(receiverCtx)
	rtm.sender(receiverCtx)
	return rtm, nil
}

// CreateTLSConfig helper to create tls-config depending on configuration
// parameters.
func CreateTLSConfig(certFile, keyFile, caFile string, useSystemCAPool bool,
	insecure bool) (*tls.Config, error) {
	// load cert, key, and CA-file
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}

	var caCertPool *x509.CertPool
	if useSystemCAPool {
		caCertPool, err = x509.SystemCertPool()
		if err != nil {
			return nil, err
		}
	} else {
		if len(caFile) > 0 {
			// Load CA cert
			caCert, err := ioutil.ReadFile(caFile)
			if err != nil {
				return nil, err
			}
			caCertPool = x509.NewCertPool()
			if !caCertPool.AppendCertsFromPEM(caCert) {
				return nil, fmt.Errorf("Failed to append CAcert")
			}
		}
	}

	// Setup HTTPS client
	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      caCertPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}

	if insecure {
		tlsConfig.InsecureSkipVerify = insecure
	}

	tlsConfig.BuildNameToCertificate()
	return tlsConfig, nil
}

// RcvCh get the channel where message adhering to the ConfMsgInterface
// can be retrieved.
func (rtm *GoSepp) RcvCh() chan MsgInterface {
	return rtm.rcvCh
}

// ConnectStatusCh allow to monitor the websockets connection status.
func (rtm *GoSepp) ConnectStatusCh() chan bool {
	return rtm.connectStatusCh
}

func (rtm *GoSepp) connect(parentCtx context.Context) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeout(parentCtx, 8*time.Second)
	defer cancel()

	requestHeader := make(http.Header)
	if len(rtm.authToken) > 0 {
		requestHeader.Add("Authorization", fmt.Sprintf("Bearer %s", rtm.authToken))
	}
	c, _, err := rtm.wsDialer.DialContext(ctx, rtm.wsURL.String(), requestHeader)
	if err != nil {
		return nil, err
	}

	rtm.wsClientMu.Lock()
	defer rtm.wsClientMu.Unlock()
	// Stop might have closed the previous client while dialing.
	if parentCtx.Err() != nil {
		c.Close()
		return nil, parentCtx.Err()
	}
	rtm.wsClient = c
	return c, nil
}

// client returns the current websocket client, or nil if not connected yet.
func (rtm *GoSepp) client() *websocket.Conn {
	rtm.wsClientMu.Lock()
	defer rtm.wsClientMu.Unlock()
	return rtm.wsClient
}

// Stop the internal messaging loop.
func (rtm *GoSepp) Stop() {

	// cancel receiver-ctx. So any possible running connect
	// will return and sender and receiver are signaled to exit.
	rtm.receiverCtxCancel()

	// stop receive-path
	rtm.wsClientMu.Lock()
	if rtm.wsClient != nil {
		rtm.wsClient.Close()
	}
	rtm.wsClientMu.Unlock()

	rtm.receiverWaitGroup.Wait()
	// receiver is done now. So it's save to close the rcvCh
	close(rtm.rcvCh)
	close(rtm.connectStatusCh)

	rtm.senderWaitGroup.Wait()
}

// SendMsg sends a message over the underlying websocket.
// In order to support concurrent writes, messages
// are send through an internal channel.
// Therefore messages are not sent immediately down
// the wire.
func (rtm *GoSepp) SendMsg(msg interface{}) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	// check first, as select picks randomly if both cases are ready
	if rtm.receiverCtx.Err() != nil {
		return fmt.Errorf("Not running")
	}
	select {
	case rtm.sendCh <- b:
	case <-rtm.receiverCtx.Done():
		return fmt.Errorf("Not running")
	}
	return nil

}

func (rtm *GoSepp) sender(ctx context.Context) {
	rtm.senderWaitGroup.Add(1)
	go func() {
		defer rtm.senderWaitGroup.Done()
		for {
			pingInterval := time.After(3 * time.Second)
			select {
			case <-ctx.Done():
				// exit sender
				return
			case <-pingInterval:
				if wsClient := rtm.client(); wsClient != nil {
					err := wsClient.WriteMessage(websocket.PingMessage, []byte("keepalive"))
					if err != nil {
						rtm.logger.Warn("failed to send ping")
					}
				}
			case msg := <-rtm.sendCh:
				if wsClient := rtm.client(); wsClient != nil {
					err := wsClient.WriteMessage(websocket.TextMessage, msg)
					if err != nil {
						rtm.logger.Warn("failed to send.")
					}
				}
			}
		}
	}()
}

func (rtm *GoSepp) start(ctx context.Context) {
	rtm.receiverWaitGroup.Add(1)

	go func() {
		defer rtm.receiverWaitGroup.Done()
		for ctx.Err() == nil {
			// try to connect
			wsClient, err := rtm.connect(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				rtm.logger.Warn("Failed to connect to %s [%s]. Retrying.", rtm.wsURL, err)
				select {
				case rtm.connectStatusCh <- false:
				case <-ctx.Done():
					return
				}
				select {
				case <-time.After(2 * time.Second):
				case <-ctx.Done():
					return
				}
				continue
			}
			select {
			case rtm.connectStatusCh <- true:
			case <-ctx.Done():
				return
			}

			// start recv and send loop
			for {
				messageType, message, err := wsClient.ReadMessage()
				if err != nil {
					rtm.logger.Warn("read failed with: %s.", err)
					wsClient.Close()
					// Note, breaking the inner for loop here, triggering
					// a new reconnect.
					break
				}

				if messageType == websocket.TextMessage {
					// parse
					var msgBase MsgBase
					err := json.Unmarshal(message, &msgBase)
					if err != nil {
						rtm.logger.Warn("Failed to unmarshal [%s].\n", err)
						continue
					}
					msgInitFunc, ok := SeppMsgTypes[msgBase.Type]
					if !ok {
						rtm.logger.Warn("Message-type %s not supported.", msgBase.Type)
						continue
					}
					interf := msgInitFunc()
					err = json.Unmarshal(message, interf)
					if err != nil {
						rtm.logger.Warn("Failed to unmarshal.")
						continue
					}
					select {
					case rtm.rcvCh <- interf:
					case <-ctx.Done():
						return
					}
				}
			}
		}
	}()
}
