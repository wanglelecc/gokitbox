package socketserver

import (
	"net"
	"time"
)

type wireConn interface {
	ReadMessage(*readReservation) (Message, error)
	WriteMessage(Message, time.Time) error
	Close() error
	RemoteAddr() net.Addr
}

// The session's single reader owns this reservation until a complete frame
// is handed to the queue. Failed or interrupted frames never reach a hook.
type readReservation struct {
	session *Session
	size    int64
}

func (r *readReservation) take(size int64) error {
	if r == nil || size == 0 {
		return nil
	}
	s := r.session
	opts := &s.server.options
	if opts.MaxMessageBytes > 0 && size > opts.MaxMessageBytes-r.size {
		return ErrMessageTooLarge
	}
	if !reserveBytes(&s.queuedBytes, opts.ReadQueueBytes, size) {
		return ErrMessageTooLarge
	}
	if !reserveBytes(&s.server.readBytes, opts.MaxReadBytes, size) {
		s.queuedBytes.Add(-size)
		return ErrReadBudgetExceeded
	}
	r.size += size
	return nil
}

func (r *readReservation) release() {
	if r.size != 0 {
		r.session.queuedBytes.Add(-r.size)
		r.session.server.readBytes.Add(-r.size)
		r.size = 0
	}
}
