package socketserver

import (
	"io"
	"net"
	"net/http"
	"time"

	ws "github.com/gorilla/websocket"
)

type websocketConn struct {
	conn    *ws.Conn
	scratch []byte
}

func (c *websocketConn) ReadMessage(b *readReservation) (Message, error) {
	kind, reader, err := c.conn.NextReader()
	if err != nil {
		return Message{}, err
	}
	// Never dispatch bytes from a truncated or over-limit fragmented message.
	if c.scratch == nil {
		c.scratch = make([]byte, 1024)
	}
	data := []byte{}
	for {
		n, readErr := reader.Read(c.scratch)
		if n > 0 {
			if e := b.take(int64(n)); e != nil {
				return Message{}, e
			}
			data = append(data, c.scratch[:n]...)
		}
		if readErr == io.EOF {
			return Message{Type: MessageType(kind), Data: data}, nil
		}
		if readErr != nil {
			return Message{}, readErr
		}
	}
}
func (c *websocketConn) WriteMessage(message Message, deadline time.Time) error {
	if err := c.conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	return c.conn.WriteMessage(int(message.Type), message.Data)
}
func (c *websocketConn) Close() error         { return c.conn.Close() }
func (c *websocketConn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }
func (s *Server) websocketHandler(w http.ResponseWriter, r *http.Request) {
	upgrader := ws.Upgrader{ReadBufferSize: s.options.ReadBufferSize, WriteBufferSize: s.options.ReadBufferSize, HandshakeTimeout: s.options.HookTimeout}
	if s.options.AllowAllOrigins {
		upgrader.CheckOrigin = func(*http.Request) bool { return true }
	} else if len(s.options.AllowedOrigins) > 0 {
		upgrader.CheckOrigin = func(r *http.Request) bool {
			origin := r.Header.Get("Origin")
			if origin == "" {
				return true
			}
			for _, allowed := range s.options.AllowedOrigins {
				if origin == allowed {
					return true
				}
			}
			return false
		}
	}
	if err := s.reserveAdmission(); err != nil {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		s.report(nil, "admit", err)
		return
	}
	reserved := true
	defer func() {
		if reserved {
			s.completeAdmission(nil)
		}
	}()
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.report(nil, "upgrade", err)
		return
	}
	if s.options.MaxMessageBytes > 0 {
		conn.SetReadLimit(s.options.MaxMessageBytes)
	}
	reserved = false
	if err = s.completeAdmission(&websocketConn{conn: conn}); err != nil {
		s.report(nil, "admit", err)
	}
}
