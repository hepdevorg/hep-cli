package daemon

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// logLimit bounds the log; at the limit its older half goes.
const logLimit = 128 << 10

// Log is the daemon's log. It holds times, operations, durations, counts and
// error codes. Whoever writes to it must never hand it text a person wrote, a
// question, a quote, or a name or path of theirs.
type Log struct {
	lines chan string
	done  chan struct{}
	file  *os.File
}

// OpenLog opens the log for the holder of the lock.
func (l *Lock) OpenLog() (*Log, error) {
	file, err := os.OpenFile(l.place.Log(), os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}

	log := &Log{lines: make(chan string, 64), done: make(chan struct{}), file: file}

	go func() {
		defer close(log.done)

		for line := range log.lines {
			log.write(line)
		}
	}()

	return log, nil
}

// Add writes a line. format and args follow the rule of Log.
func (l *Log) Add(format string, args ...any) {
	l.lines <- time.Now().UTC().Format(time.RFC3339) + " " + fmt.Sprintf(format, args...) + "\n"
}

// Close writes what is left.
func (l *Log) Close() error {
	close(l.lines)
	<-l.done

	return l.file.Close()
}

// write appends line. A log that can't be written stops no work.
func (l *Log) write(line string) {
	size, err := l.file.Seek(0, io.SeekEnd)
	if err != nil {
		return
	}

	if size+int64(len(line)) > logLimit {
		kept := make([]byte, logLimit/2)

		n, err := l.file.ReadAt(kept, max(0, size-logLimit/2))
		if err != nil && !errors.Is(err, io.EOF) {
			return
		}

		_, whole, _ := bytes.Cut(kept[:n], []byte("\n"))

		if l.file.Truncate(0) != nil {
			return
		}

		if size, err = l.file.Seek(0, io.SeekStart); err != nil {
			return
		}

		line = string(whole) + line
	}

	l.file.WriteAt([]byte(line), size) //nolint:errcheck,gosec // As above.
}
