package arena

import (
	"errors"
	"io"
)

// Stream is a sink or a source that the call was given which made it. What the caller gave runs as a call of the code
// that uses it, which is that of the call, or of one that it passed the stream on to. A Stream is zero once its call
// is over.
type Stream struct {
	a    *Arena
	call *Call
}

// NewStream returns a stream of the call that runs.
func (a *Arena) NewStream() Stream { return Stream{a, a.Call()} }

// In reports whether s is of a call that runs in a.
func (s *Stream) In(a *Arena) bool { return s.a == a }

// Given is a Writer, a Reader or the Values of package laze that a call was given. Its method returns what the
// caller gave, or nil if that drops what is put to it.
type Given interface{ Given() any }

var errEnded = errors.New("laze: a sink or a source used after its call")

// Use runs f, a use of what the caller gave, unless one of the calls that s was given to failed before. They are those
// from the call of s to the one that runs. What f adds belongs to the code that made the call of s. An error of f fails
// them all, and one from before those in the call that has it.
func (s *Stream) Use(f func(a *Arena) error) error {
	a := s.a
	if a == nil {
		return errEnded
	}
	start, calls := a.lo, a.calls[s.call.depth-1:a.depth]
	var err error
	for _, c := range calls {
		if c.Err == nil && err != nil {
			c.Err, c.Refused = err, true
		}
		err = c.Err
	}
	if err != nil {
		return err
	}
	err = f(a)
	for _, c := range calls {
		if a.lo > start {
			c.base = a.lo
		}
		if err != nil && c.Err == nil {
			c.Err, c.Refused = err, true
		}
	}
	return a.Call().Err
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
	for n < len(b) && err == nil {
		err = s.Use(func(a *Arena) error {
			k, err := a.Write(s.To, b[n:min(n+Chunk, len(b))])
			n += k
			return err
		})
	}
	return n, err
}

// Reader is the io.Reader that a call was given, as its code has it.
type Reader struct {
	Stream
	From io.Reader
}

func (s *Reader) Given() any { return s.From }

func (s *Reader) Read(b []byte) (n int, err error) {
	var end error
	err = s.Use(func(a *Arena) (err error) {
		if n, err = a.Read(s.From, b); err == io.EOF {
			end, err = err, nil
		}
		return err
	})
	if err == nil {
		err = end
	}
	return n, err
}

// Write writes all of b to w, whose code runs as a call.
func (a *Arena) Write(w io.Writer, b []byte) (n int, err error) {
	if s, ok := w.(*Writer); ok && s.a == a {
		return s.Write(b)
	}
	err = a.Run(func() (err error) {
		if n, err = w.Write(b); err == nil && n < len(b) {
			err = io.ErrShortWrite
		}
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

// Read is ReadSome, where the code of r runs as a call.
func (a *Arena) Read(r io.Reader, b []byte) (n int, err error) {
	if s, ok := r.(*Reader); ok && s.a == a {
		return s.Read(b)
	}
	var end error
	err = a.Run(func() (err error) {
		if n, err = ReadSome(r, b); err == io.EOF {
			end, err = err, nil
		}
		return err
	})
	if err == nil {
		err = end
	}
	return n, err
}
