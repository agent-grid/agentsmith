//go:build !windows

package server

import (
	"testing"
	"time"
)

// Each such job sounds once, several in one look are one message, and none is
// said to have been lost at a stop.
func TestJobNotTakenAlarm(t *testing.T) {
	e := newNotTakenEnv(t)
	e.job(1, time.Minute, notes(gaveUp))
	e.sync()
	x := listen(e.testEnv)
	const word = "GitHub gave up"
	x.want("one", x.hear(word), "sound|ACT NOW · No. 1\nGitHub gave up on a job because no runner took it. Run it again.")
	e.advance(2 * time.Hour)
	x.want("not again", x.hear(word))
	for id := int64(2); id <= 4; id++ {
		e.job(id, time.Minute, notes(gaveUp))
	}
	e.sync()
	x.want("three more", x.hear(word), "sound|ACT NOW · No. 2, 3, 4\nGitHub gave up on 3 jobs because no runner took them. Run them again.")
	e.advance(23 * time.Hour)
	x.want("no end", x.hear(word, "ENDED", "lost"))
}
