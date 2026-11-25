package exit

import (
	"sync"
	"sync/atomic"
)

// held counts the critical sections in progress (Hold).
var held atomic.Int64

// Hold marks a section an interrupt should let finish, such as storing a
// refresh token the issuer already rotated: the process's signal handling
// waits for it (within its own bound) before exiting. release ends it.
func Hold() (release func()) {
	held.Add(1)

	var once sync.Once

	return func() { once.Do(func() { held.Add(-1) }) }
}

// Held reports whether a Hold is in progress.
func Held() bool { return held.Load() > 0 }
