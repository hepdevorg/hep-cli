package arena

import (
	"testing"
	"time"
)

// A restart of Arena ends every connection at once. A thousand agents that all
// return in the same second would be too much for it.
func TestAgentsDoNotReconnectAtTheSameMoment(t *testing.T) {
	t.Parallel()

	const agents = 1000

	for wait, longest := range map[time.Duration]time.Duration{
		minBackoff: minBackoff + minSpread,
		maxBackoff: 2 * maxBackoff,
	} {
		perSecond := map[time.Duration]int{}

		for range agents {
			pause := reconnectPause(wait)
			if pause < wait || pause >= longest {
				t.Fatalf("a pause of %s after waiting %s", pause, wait)
			}

			perSecond[pause/time.Second]++
		}

		for second, count := range perSecond {
			if count > agents/2 {
				t.Errorf("after %s, %d of %d agents return in second %d", wait, count, agents, second)
			}
		}
	}
}
