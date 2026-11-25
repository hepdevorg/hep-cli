package mcpbridge

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strconv"
	"sync/atomic"
	"time"
)

// errEventTooLarge stops a stream whose event would not fit in memory bounds: over
// maxEventBytes, or over what the bridge buffers across every stream at once.
var errEventTooLarge = errors.New("server-sent event over the size limit")

// readLine returns the next line of r without its LF or CRLF terminator. A line longer than
// limit comes back cut to limit with tooLong set; the rest of it is read and discarded. The
// last line before EOF is returned together with io.EOF.
func readLine(r *bufio.Reader, limit int) (line []byte, tooLong bool, err error) {
	for {
		chunk, readErr := r.ReadSlice('\n')
		if room := limit + 2 - len(line); room > 0 {
			line = append(line, chunk[:min(len(chunk), room)]...)
		} else if len(chunk) > 0 {
			tooLong = true
		}

		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}

		line = bytes.TrimSuffix(line, []byte{'\n'})
		line = bytes.TrimSuffix(line, []byte{'\r'})

		if len(line) > limit {
			tooLong = true
			line = line[:limit]
		}

		return line, tooLong, readErr
	}
}

// budget bounds the bytes the bridge holds for server messages across every stream and body
// at once, so concurrent large answers cannot exhaust memory.
type budget struct {
	used  atomic.Int64
	limit int64
}

// take reserves n bytes, or reports false when they would exceed the limit.
func (b *budget) take(n int) bool {
	if b.used.Add(int64(n)) > b.limit {
		b.used.Add(-int64(n))

		return false
	}

	return true
}

func (b *budget) give(n int) {
	b.used.Add(-int64(n))
}

// readBody reads a JSON answer of at most maxEventBytes within the budget.
func readBody(r io.Reader, mem *budget) (body []byte, release func(), err error) {
	held := 0
	release = func() { mem.give(held) }

	chunk := make([]byte, 32<<10)

	for {
		n, readErr := r.Read(chunk)
		if n > 0 {
			if len(body)+n > maxEventBytes || !mem.take(n) {
				return nil, release, errEventTooLarge
			}

			held += n
			body = append(body, chunk[:n]...)
		}

		if errors.Is(readErr, io.EOF) {
			return body, release, nil
		}

		if readErr != nil {
			return nil, release, readErr
		}
	}
}

// maxEventIDBytes is the longest event id the bridge keeps; a longer one is ignored.
const maxEventIDBytes = 1 << 10

// streamState is what a Server-Sent Events stream leaves for its resumption. Its last event
// id is charged to mem until it is replaced or released. lost is set while the last event
// that carried an id had one the bridge could not keep: resuming from the id before it would
// repeat events the harness already has.
type streamState struct {
	mem         *budget
	lastEventID string
	retry       time.Duration
	lost        bool
}

// setID makes id the last event id, unless the budget cannot hold it.
func (s *streamState) setID(id []byte) bool {
	if !s.mem.take(len(id)) {
		return false
	}

	s.mem.give(len(s.lastEventID))
	s.lastEventID = string(id)

	return true
}

// release returns the last event id's bytes to the budget and forgets it: the stream has
// no cursor after it.
func (s *streamState) release() {
	s.mem.give(len(s.lastEventID))
	s.lastEventID, s.lost = "", false
}

// sseReader parses a text/event-stream body. Only the fields the MCP transport uses matter:
// data, event, id and retry.
type sseReader struct {
	r     *bufio.Reader
	state *streamState
	mem   *budget
	held  int // bytes of the current event charged to mem
}

func newSSEReader(body io.Reader, state *streamState) *sseReader {
	return &sseReader{r: bufio.NewReaderSize(body, 64<<10), state: state, mem: state.mem}
}

// close returns what the reader still holds for the current event to the budget.
func (s *sseReader) close() {
	s.mem.give(s.held)
	s.held = 0
}

// charge accounts n more bytes to the current event.
func (s *sseReader) charge(n int) error {
	if s.held+n > 2*maxEventBytes || !s.mem.take(n) {
		return errEventTooLarge
	}

	s.held += n

	return nil
}

// line returns the next line without its terminator. A line that fits the read buffer is
// returned in place (valid until the next read); a longer one is assembled and charged.
func (s *sseReader) line() ([]byte, error) {
	var line []byte

	for {
		chunk, err := s.r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			if chargeErr := s.charge(len(chunk)); chargeErr != nil {
				return nil, chargeErr
			}

			line = append(line, chunk...)

			continue
		}

		if line == nil {
			line = chunk
		} else {
			if chargeErr := s.charge(len(chunk)); chargeErr != nil {
				return nil, chargeErr
			}

			line = append(line, chunk...)
		}

		line = bytes.TrimSuffix(line, []byte{'\n'})
		line = bytes.TrimSuffix(line, []byte{'\r'})

		return line, err
	}
}

// next returns the data of the next "message" event that carries any, or the error that
// ended the stream (io.EOF for a clean end; an event cut off by the end is dropped, and so
// is its id). The returned data stays valid, and charged, until the next call or close.
func (s *sseReader) next() ([]byte, error) {
	s.close()

	var (
		data    []byte
		hasData bool
		kind    string
		id      []byte
		hasID   bool
		idLost  bool
	)

	for {
		line, err := s.line()
		if err != nil {
			// io.EOF included: a last line without its terminator is inside an event the end
			// cut off.
			return nil, err
		}

		if len(line) == 0 {
			// The event is complete: its id counts now, even when it has no data (an
			// empty priming event).
			switch {
			case hasID:
				s.state.lost = !s.state.setID(id)
			case idLost:
				s.state.lost = true
			}

			if hasData && (kind == "" || kind == "message") && len(bytes.TrimSpace(data)) > 0 {
				return data, nil
			}

			s.close()

			data, hasData, kind, id, hasID, idLost = nil, false, "", nil, false, false

			continue
		}

		field, value, _ := bytes.Cut(line, []byte{':'})
		value = bytes.TrimPrefix(value, []byte{' '})

		switch string(field) {
		case "data":
			grow := len(value)
			if hasData {
				grow++
			}

			if len(data)+grow > maxEventBytes {
				return nil, errEventTooLarge
			}

			if err := s.charge(grow); err != nil {
				return nil, err
			}

			if hasData {
				data = append(data, '\n')
			}

			data = append(data, value...)
			hasData = true
		case "event":
			kind = "other"
			if len(value) <= len("message") {
				kind = string(value)
			}
		case "id":
			// An id with NUL is ignored, as SSE says.
			if bytes.IndexByte(value, 0) >= 0 {
				continue
			}

			// One too long to keep leaves the stream without a usable cursor.
			if len(value) > maxEventIDBytes {
				id, hasID, idLost = id[:0], false, true

				continue
			}

			if err := s.charge(len(value)); err != nil {
				return nil, err
			}

			id, hasID, idLost = append(id[:0], value...), true, false
		case "retry":
			if ms, err := strconv.Atoi(string(value)); err == nil && ms >= 0 {
				s.state.retry = min(max(time.Duration(ms)*time.Millisecond, firstRetry), maxRetry)
			}
		}
	}
}
