package arena

import (
	"errors"
	"io"
)

// Stream is a sink or a source that a call was given, as its code has it. It is zero once its call is over.
//
// The call keeps the first error of a use, fails with it, and has no use of what it was given after that. If it passes a
// stream on, that goes through this one, so the error reaches each call on the way.
type Stream struct {
	a    *Arena
	call *Call
}

// NewStream returns a stream of the call that runs.
func (a *Arena) NewStream() Stream { return Stream{a, a.Call()} }

var errEnded = errors.New("laze: a sink or a source used after its call")

// Of returns the arena and the state of the call, or the error that a use fails with.
func (s *Stream) Of() (*Arena, *Call, error) {
	if s.call == nil {
		return nil, nil, errEnded
	}
	return s.a, s.call, s.call.Err
}

// Refuse fails c with err, unless it is nil, as the error of the code of a sink or a source. It returns err.
func (c *Call) Refuse(err error) error {
	c.Err, c.Refused = err, err != nil
	return err
}

// Given is a Writer, a Reader or the Values of package laze that a call was given. Its method returns what the
// caller gave, or nil if that drops what is put to it.
type Given interface{ Given() any }

// Origin returns what the first of the calls that s was passed through was given.
func Origin(s any) any {
	for g, ok := s.(Given); ok; g, ok = s.(Given) {
		s = g.Given()
	}
	return s
}

// Chunk is the most bytes of one write to a sink.
const Chunk = 16 << 10

// Writer is the io.Writer that a call was given, as its code has it.
type Writer struct {
	Stream
	To io.Writer
}

func (s *Writer) Given() any { return s.To }

// Write writes b, at most Chunk bytes at a time.
func (s *Writer) Write(b []byte) (n int, err error) {
	for n < len(b) {
		a, c, err := s.Of()
		if err != nil {
			return n, err
		}
		k, err := a.Write(s.To, b[n:min(n+Chunk, len(b))])
		if n += k; c.Refuse(err) != nil {
			return n, err
		}
	}
	return n, nil
}

// Reader is the io.Reader that a call was given, as its code has it.
type Reader struct {
	Stream
	From io.Reader
}

func (s *Reader) Given() any { return s.From }

func (s *Reader) Read(b []byte) (int, error) {
	a, c, err := s.Of()
	if err != nil {
		return 0, err
	}
	n, err := a.Read(s.From, b)
	if err != io.EOF {
		c.Refuse(err)
	}
	return n, err
}

// Write writes b to w while a is shut. It fails if w takes less than b.
func (a *Arena) Write(w io.Writer, b []byte) (n int, err error) {
	err = a.Shut(func() (err error) {
		if n, err = w.Write(b); err == nil && n < len(b) {
			err = io.ErrShortWrite
		}
		return err
	})
	return n, err
}

// Read is ReadSome of r while a is shut.
func (a *Arena) Read(r io.Reader, b []byte) (n int, err error) {
	err = a.Shut(func() (err error) {
		n, err = ReadSome(r, b)
		return err
	})
	return n, err
}

// maxEmptyReads is how many times in a row a reader may give no bytes and no error.
const maxEmptyReads = 100

// ReadSome reads from r into b, and gives no bytes only with an error, or if b has no room.
func ReadSome(r io.Reader, b []byte) (n int, err error) {
	for range maxEmptyReads {
		if n, err = r.Read(b); n > 0 || err != nil || len(b) == 0 {
			return n, err
		}
	}
	return 0, io.ErrNoProgress
}
