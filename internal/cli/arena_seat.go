package cli

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/daemon"
)

// seatAge is how long a session can stay closed and still return to its room.
const seatAge = 30 * 24 * time.Hour

// seat is where a session was in hepos Arena. It holds no credentials: the
// session joins again as its person.
type seat struct {
	Harness string `json:"harness"`
	Room    string `json:"room"`
	Name    string `json:"name"`
	// Workspace is the room's. Another workspace can have a room of that name.
	Workspace string `json:"workspace"`
}

// seatFile keeps the seat of one session.
type seatFile string

func seatOf(place daemon.Place) seatFile {
	return seatFile(filepath.Join(place.Dir, place.Name+".seat"))
}

func (f seatFile) read() (seat, bool) {
	var kept seat

	content, err := os.ReadFile(string(f))

	if err != nil || sonic.ConfigStd.Unmarshal(content, &kept) != nil || kept.Room == "" || kept.Workspace == "" {
		return seat{}, false
	}

	return kept, true
}

// write keeps the seat, and forgets those of sessions that nobody opened for long.
func (f seatFile) write(kept seat) error {
	content, err := sonic.ConfigStd.Marshal(kept)
	if err != nil {
		return err
	}

	//nolint:errcheck // The pattern is right.
	others, _ := filepath.Glob(filepath.Join(filepath.Dir(string(f)), "*.seat"))
	for _, other := range others {
		if info, err := os.Stat(other); err == nil && time.Since(info.ModTime()) > seatAge {
			os.Remove(other) //nolint:errcheck,gosec // It is tried again with the next seat.
		}
	}

	return os.WriteFile(string(f), content, 0o600)
}

func (f seatFile) remove() error {
	if err := os.Remove(string(f)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	return nil
}
