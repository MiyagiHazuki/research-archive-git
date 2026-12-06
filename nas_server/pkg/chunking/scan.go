package chunking

import (
	"errors"
	"io"
	"sync"
)

// readBufBytes is the size of the read buffer Scan fills between chunks. Read
// sizes never influence boundaries, so it only trades memory against syscalls.
const readBufBytes = 1 << 16

// maxIdleReads is the number of consecutive empty Read calls tolerated before
// Scan gives up with io.ErrNoProgress, as bufio.Reader does.
const maxIdleReads = 100

type buffers struct {
	chunk [MaxBytes]byte
	read  [readBufBytes]byte
}

var bufferPool = sync.Pool{New: func() any { return new(buffers) }}

// Scan reads r to EOF and calls emit once per chunk of profile fastcdc-rag-v1
// in file order. Files of at most WholeFileBytes produce exactly one chunk and
// empty input produces none, so one pass implements the whole-file rule too.
// Boundaries depend only on the content: read sizes, short reads and a Read
// that returns data together with io.EOF have no effect on them.
//
// The slice passed to emit is valid only for the duration of the call. It
// points into the chunk buffer that Scan reuses for the next chunk, so emit
// must copy bytes it needs afterwards and must not modify the slice.
//
// Scan returns the first error from emit or r unchanged; a read error is
// returned after the bytes delivered with it have been processed, so chunks
// completed before the error have been emitted and an incomplete remainder is
// dropped. Scan stops reading r as soon as emit fails. A reader that keeps
// returning neither data nor an error is given up with io.ErrNoProgress.
//
// Scan holds one MaxBytes chunk buffer and one 64 KiB read buffer, recycled
// between calls, regardless of the input size.
func Scan(r io.Reader, emit func([]byte) error) error {
	b := bufferPool.Get().(*buffers)
	defer bufferPool.Put(b)
	s := scanner{buf: b.chunk[:], emit: emit}
	idle := 0
	for {
		n, err := r.Read(b.read[:])
		if n < 0 || n > len(b.read) {
			return errors.New("chunking: reader returned an invalid byte count")
		}
		if n > 0 {
			idle = 0
			if err := s.feed(b.read[:n]); err != nil {
				return err
			}
		} else if err == nil {
			if idle++; idle >= maxIdleReads {
				return io.ErrNoProgress
			}
			continue
		}
		if errors.Is(err, io.EOF) {
			return s.finish()
		}
		if err != nil {
			return err
		}
	}
}

type scanner struct {
	buf  []byte // buf[:n] is the candidate chunk
	n    int
	h    uint64
	emit func([]byte) error
}

// feed treats data as the continuation of the input and emits every chunk it
// completes.
func (s *scanner) feed(data []byte) error {
	for len(data) > 0 {
		if s.n < MinBytes {
			m := MinBytes - s.n
			if m > len(data) {
				m = len(data)
			}
			copy(s.buf[s.n:], data[:m])
			s.n += m
			data = data[m:]
			continue
		}
		b := data[0]
		data = data[1:]
		s.buf[s.n] = b
		s.n++
		s.h = s.h<<1 + gear[b]
		if s.n < TargetBytes {
			if s.h&maskBelowTarget != 0 {
				continue
			}
		} else if s.h&maskFromTarget != 0 && s.n < MaxBytes {
			continue
		}
		if err := s.emit(s.buf[:s.n]); err != nil {
			return err
		}
		s.n, s.h = 0, 0
	}
	return nil
}

// finish emits the nonempty remainder at EOF.
func (s *scanner) finish() error {
	if s.n == 0 {
		return nil
	}
	return s.emit(s.buf[:s.n])
}
