package vmcost

// MaxGapS is the longest silence that always counts as on: an agent restart,
// a reboot or a short network failure.
const MaxGapS = 600

// State is what a machine was at Track.Through.
type State int

const (
	On   State = iota // on, with a busy runner or runner counts not known
	Idle              // on, no runner busy
	Off               // stopped, as a power event said
)

// Kind is what happened to a machine's power. A boot is worked out from the
// uptime its agent reports. PowerOn and PowerOff are recorded by whoever
// started or stopped the machine, and win over boots.
type Kind string

const (
	Boot     Kind = "boot"
	PowerOn  Kind = "on"
	PowerOff Kind = "off"
)

// Event is one Kind at a Unix time.
type Event struct {
	At   int64
	Kind Kind
}

// Hour is the seconds a machine was on within one hour, and of those idle.
type Hour struct{ OnS, IdleS int64 }

// Track adds up a machine's hours from its samples and power events, both in
// time order. Through is the time accounted for so far.
type Track struct {
	Through int64
	State   State
	Started bool // false until the first sample
	Events  []Event
	Hours   map[int64]Hour // by the Unix start of the UTC hour
}

// Sample accounts for the time up to a sample at t. busy is nil when the
// runner counts were not known.
func (k *Track) Sample(t int64, busy *int64) {
	if k.Started && t <= k.Through {
		return
	}
	if k.Started {
		k.span(t)
	}
	k.Through, k.Started, k.State = t, true, On
	if busy != nil && *busy == 0 {
		k.State = Idle
	}
}

// Finish accounts for a recorded stop that no sample followed.
func (k *Track) Finish() {
	if !k.Started {
		return
	}
	var off int64
	for _, e := range k.Events {
		if e.Kind == PowerOff && e.At > k.Through {
			off = e.At
		}
	}
	if off > 0 {
		k.span(off)
		k.Through, k.State = off, Off
	}
}

// PendingOn is when the machine was recorded as started after Through, or 0.
func (k *Track) PendingOn() int64 {
	var at int64
	for _, e := range k.Events {
		switch {
		case e.At <= k.Through && k.Started:
		case e.Kind == PowerOn && at == 0:
			at = e.At
		case e.Kind == PowerOff:
			at = 0
		}
	}
	return at
}

// span adds the time from Through to b in which the machine was on.
func (k *Track) span(b int64) {
	a := k.Through
	var boot int64
	power, known := false, false
	for _, e := range k.Events {
		switch {
		case e.At > b:
		case e.Kind == Boot && e.At <= a:
			known = true
		case e.At <= a:
		case e.Kind == Boot:
			boot = e.At
		default:
			power = true
		}
	}
	short := b-a <= MaxGapS
	switch {
	case power:
		on, idle := k.State != Off, k.State == Idle && short
		for _, e := range k.Events {
			if e.At <= a || e.At > b || e.Kind == Boot {
				continue
			}
			if on {
				k.add(a, e.At, idle)
			}
			a, on, idle = e.At, e.Kind == PowerOn, false
		}
		if on {
			k.add(a, b, false)
		}
	case short:
		k.add(a, b, k.State == Idle)
	case boot > 0:
		// It came back with a boot in the gap: on since then.
		k.add(boot, b, false)
	case known && k.State != Off:
		// Still the boot from before the gap: it was on all along.
		k.add(a, b, false)
	}
}

func (k *Track) add(a, b int64, idle bool) {
	if k.Hours == nil {
		k.Hours = map[int64]Hour{}
	}
	for a < b {
		hour := a - a%3600
		end := min(b, hour+3600)
		h := k.Hours[hour]
		h.OnS += end - a
		if idle {
			h.IdleS += end - a
		}
		k.Hours[hour] = h
		a = end
	}
}
