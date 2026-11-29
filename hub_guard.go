package main

import (
	"fmt"
	"log"
	"sync"
	"time"
)

// The hub locks everyone out, the right secret included, after enough refused
// requests. So once it refuses the secret, the guard lets nothing through
// until a pause is over, and then a single try; the pauses grow. A hub that
// doesn't answer (rebooting, off the network, struggling) gets shorter ones.
var (
	refusedPauses = []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute}
	silentPauses  = []time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute}
)

// PausedError is what a request gets, without reaching the hub, while the
// guard is pausing.
type PausedError struct {
	Until   time.Time
	Refused bool // the hub refused the secret; otherwise it didn't answer
}

func (e *PausedError) Error() string {
	why := "the hub isn't answering"
	if e.Refused {
		why = "the hub refused the secret"
	}
	return fmt.Sprintf("%s; next try at %s", why, e.Until.Local().Format("15:04:05"))
}

type hubGuard struct {
	mu      sync.Mutex
	until   time.Time
	refused bool
	strikes int // refusals or silences in a row
}

// check says whether a request may go to the hub now.
func (g *hubGuard) check(now time.Time) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if now.Before(g.until) {
		return &PausedError{Until: g.until, Refused: g.refused}
	}
	return nil
}

// record learns from how a request went: status 0 means no answer at all. An
// answer cut off part-way still has its status: the hub did answer. Starting
// to pause, and the hub answering again, are logged once each.
func (g *hubGuard) record(now time.Time, status int, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	refused := status == 401
	silent := status == 0 || status >= 500
	if !refused && !silent {
		if g.strikes > 0 {
			log.Printf("the hub is answering again")
		}
		g.strikes = 0
		return
	}
	if refused != g.refused || g.strikes == 0 {
		g.strikes = 0 // a different trouble: its own pauses, from the start
		why := fmt.Sprintf("the hub isn't answering (HTTP %d)", status)
		if refused {
			why = "the hub refused the secret"
		} else if err != nil {
			why = "the hub isn't answering (" + err.Error() + ")"
		}
		log.Printf("%s: pausing requests to it, longer after each failed try", why)
	}
	pauses := silentPauses
	if refused {
		pauses = refusedPauses
	}
	g.until = now.Add(pauses[min(g.strikes, len(pauses)-1)])
	g.refused = refused
	g.strikes++
}

// reset forgets the trouble: a new hub or secret is tried at once.
func (g *hubGuard) reset() {
	g.mu.Lock()
	g.until, g.refused, g.strikes = time.Time{}, false, 0
	g.mu.Unlock()
}
