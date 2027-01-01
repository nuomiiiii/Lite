package connection

import (
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

var ErrMessageTooLarge = errors.New("websocket message exceeds read limit")

var connIDSeq atomic.Int64

func init() {
	connIDSeq.Store(time.Now().UnixNano())
}

// NextID returns a process-unique monotonically increasing connection session ID.
func NextID() int64 {
	return connIDSeq.Add(1)
}

type SafeConn struct {
	conn *websocket.Conn
	mu   sync.Mutex
	ID   int64
}

func NewSafeConn(conn *websocket.Conn) *SafeConn {
	return &SafeConn{
		conn: conn,
		mu:   sync.Mutex{},
		ID:   NextID(),
	}
}

func (sc *SafeConn) WriteJSON(v interface{}) error {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	_ = sc.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return sc.conn.WriteJSON(v)
}

func (sc *SafeConn) WriteControl(messageType int, data []byte, deadline time.Time) error {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return sc.conn.WriteControl(messageType, data, deadline)
}

func (sc *SafeConn) SetPingHandler(handler func(appData string) error) {
	sc.conn.SetPingHandler(handler)
}

func (sc *SafeConn) Close() error {
	if sc == nil || sc.conn == nil {
		return nil
	}
	if netConn := sc.conn.NetConn(); netConn != nil {
		_ = netConn.SetDeadline(time.Now())
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	return sc.conn.Close()
}
func (sc *SafeConn) ReadMessage() (int, []byte, error) {
	return sc.conn.ReadMessage()
}

// ReadMessageLimited reads a single WebSocket message while bounding the
// post-decompression payload size (closing with CloseMessageTooBig on overflow),
// preventing permessage-deflate decompression bombs that bypass SetReadLimit.
func (sc *SafeConn) ReadMessageLimited(maxBytes int64) (int, []byte, error) {
	msgType, reader, err := sc.conn.NextReader()
	if err != nil {
		return 0, nil, err
	}
	if maxBytes <= 0 {
		payload, readErr := io.ReadAll(reader)
		return msgType, payload, readErr
	}
	payload, readErr := io.ReadAll(io.LimitReader(reader, maxBytes+1))
	if readErr != nil {
		return 0, nil, readErr
	}
	if int64(len(payload)) > maxBytes {
		_ = sc.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseMessageTooBig, "message too large"),
			time.Now().Add(time.Second),
		)
		return 0, nil, ErrMessageTooLarge
	}
	return msgType, payload, nil
}
func (sc *SafeConn) ReadJSON(v interface{}) error {
	return sc.conn.ReadJSON(v)
}
func (sc *SafeConn) SetReadDeadline(t time.Time) error {
	return sc.conn.SetReadDeadline(t)
}
