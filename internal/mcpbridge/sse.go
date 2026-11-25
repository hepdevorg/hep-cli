package mcpbridge

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strconv"
	"time"
)

// errEventTooLarge stops a stream whose event would not fit in memory bounds.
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

// streamState is what a Server-Sent Events stream leaves for its resumption.
type streamState struct {
	lastEventID string
	retry       time.Duration
}

// sseReader parses a text/event-stream body. Only the fields the MCP transport uses matter:
// data, event, id and retry.
type sseReader struct {
	r     *bufio.Reader
	state *streamState
}

func newSSEReader(body io.Reader, state *streamState) *sseReader {
	return &sseReader{r: bufio.NewReaderSize(body, 64<<10), state: state}
}

// next returns the data of the next "message" event that carries any, or the error that
// ended the stream (io.EOF for a clean end; an event cut off by the end is dropped).
func (s *sseReader) next() ([]byte, error) {
	var (
		data    []byte
		hasData bool
		kind    string
	)

	for {
		line, tooLong, err := readLine(s.r, maxEventBytes)
		if tooLong {
			return nil, errEventTooLarge
		}

		if len(line) == 0 && err == nil {
			if hasData && (kind == "" || kind == "message") && len(bytes.TrimSpace(data)) > 0 {
				return data, nil
			}

			data, hasData, kind = data[:0], false, ""

			continue
		}

		if err != nil {
			return nil, err
		}

		field, value, _ := bytes.Cut(line, []byte{':'})
		value = bytes.TrimPrefix(value, []byte{' '})

		switch string(field) {
		case "data":
			if len(data)+len(value) >= maxEventBytes {
				return nil, errEventTooLarge
			}

			if hasData {
				data = append(data, '\n')
			}

			data = append(data, value...)
			hasData = true
		case "event":
			kind = string(value)
		case "id":
			if bytes.IndexByte(value, 0) < 0 {
				s.state.lastEventID = string(value)
			}
		case "retry":
			if ms, err := strconv.Atoi(string(value)); err == nil && ms >= 0 {
				s.state.retry = time.Duration(ms) * time.Millisecond
			}
		}
	}
}
