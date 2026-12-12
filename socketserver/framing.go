package socketserver

import (
	"bufio"
	"encoding/binary"
	"io"
)

// A fresh codec is constructed per TCP session. ReadFrame must preserve stream
// boundaries; a non-nil payload with an error is delivered before termination.
type FrameCodec interface {
	ReadFrame(*bufio.Reader) ([]byte, error)
	WriteFrame(io.Writer, []byte) error
}
type rawCodec struct{ size int }

func (c *rawCodec) ReadFrame(r *bufio.Reader) ([]byte, error) {
	return c.readFrame(r, nil)
}
func (c *rawCodec) readFrame(r *bufio.Reader, b *readReservation) ([]byte, error) {
	// Do not retain a full read buffer per queued tiny message.
	if _, err := r.Peek(1); err != nil {
		return nil, err
	}
	size := min(c.size, r.Buffered())
	if err := b.take(int64(size)); err != nil {
		return nil, err
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, err
	}
	return data, nil
}
func (c *rawCodec) WriteFrame(w io.Writer, data []byte) error { return writeAll(w, data) }

type lineCodec struct {
	delimiter byte
	limit     int64
}

func (c *lineCodec) ReadFrame(r *bufio.Reader) ([]byte, error) {
	return c.readFrame(r, nil)
}
func (c *lineCodec) readFrame(r *bufio.Reader, b *readReservation) ([]byte, error) {
	data := []byte{}
	for {
		part, err := r.ReadSlice(c.delimiter)
		if err == nil {
			part = part[:len(part)-1]
		}
		if int64(len(part)) > c.limit-int64(len(data)) {
			return nil, ErrMessageTooLarge
		}
		if e := b.take(int64(len(part))); e != nil {
			return nil, e
		}
		data = append(data, part...)
		if err == nil {
			return data, nil
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF && len(data) > 0 {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
}
func (c *lineCodec) WriteFrame(w io.Writer, data []byte) error {
	if err := writeAll(w, data); err != nil {
		return err
	}
	return writeAll(w, []byte{c.delimiter})
}

type lengthCodec struct{ limit int64 }

func (c *lengthCodec) ReadFrame(r *bufio.Reader) ([]byte, error) {
	return c.readFrame(r, nil)
}
func (c *lengthCodec) readFrame(r *bufio.Reader, b *readReservation) ([]byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	size := binary.BigEndian.Uint32(header[:])
	if int64(size) > c.limit || uint64(size) > uint64(^uint(0)>>1) {
		return nil, ErrMessageTooLarge
	}
	if err := b.take(int64(size)); err != nil {
		return nil, err
	}
	data := make([]byte, int(size))
	_, err := io.ReadFull(r, data)
	if err != nil {
		return nil, err
	}
	return data, nil
}
func (c *lengthCodec) WriteFrame(w io.Writer, data []byte) error {
	if uint64(len(data)) > uint64(^uint32(0)) {
		return ErrMessageTooLarge
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(data)))
	if err := writeAll(w, header[:]); err != nil {
		return err
	}
	return writeAll(w, data)
}
func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if n < 0 || n > len(data) {
			return io.ErrShortWrite
		}
		data = data[n:]
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}
func (s *Server) newCodec() FrameCodec {
	if s.settings.codec != nil {
		return s.settings.codec()
	}
	switch s.options.TCPFraming {
	case "line":
		return &lineCodec{delimiter: s.options.LineDelimiter[0], limit: s.options.MaxMessageBytes}
	case "length-prefix":
		return &lengthCodec{limit: s.options.MaxMessageBytes}
	default:
		size := s.options.ReadBufferSize
		if s.options.MaxMessageBytes > 0 && int64(size) > s.options.MaxMessageBytes {
			size = int(s.options.MaxMessageBytes)
		}
		return &rawCodec{size: size}
	}
}
