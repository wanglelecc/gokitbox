package socketserver

import (
	"bufio"
	"errors"
	"net"
	"time"
)

type tcpConn struct {
	net.Conn
	reader *bufio.Reader
	codec  FrameCodec
}

func (c *tcpConn) ReadMessage(b *readReservation) (Message, error) {
	var data []byte
	var err error
	if codec, ok := c.codec.(interface {
		readFrame(*bufio.Reader, *readReservation) ([]byte, error)
	}); ok {
		data, err = codec.readFrame(c.reader, b)
	} else {
		// A custom codec owns its scratch space. Charge before copying and
		// preserve its contract of delivering non-nil data even with EOF.
		data, err = c.codec.ReadFrame(c.reader)
		if data != nil {
			if e := b.take(int64(len(data))); e != nil {
				return Message{}, e
			}
			data = append([]byte{}, data...)
		}
	}
	return Message{Type: BinaryMessage, Data: data}, err
}
func (c *tcpConn) WriteMessage(message Message, deadline time.Time) error {
	if err := c.Conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	return c.codec.WriteFrame(c.Conn, message.Data)
}
func (s *Server) serveTCP(listener net.Listener) error {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		// Admission and route hooks run per session, never in the accept loop.
		var codec FrameCodec
		if err = invoke(func() error {
			codec = s.newCodec()
			if codec == nil {
				return errors.New("socketserver: codec factory returned nil")
			}
			return nil
		}); err == nil {
			err = s.admit(&tcpConn{Conn: conn, reader: bufio.NewReaderSize(conn, s.options.ReadBufferSize), codec: codec})
		}
		if err != nil {
			conn.Close()
			s.report(nil, "admit", err)
		}
	}
}
