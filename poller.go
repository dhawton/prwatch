package main

import (
	"context"
	"sync"
	"time"
)

// Snapshot is what the page shows.
type Snapshot struct {
	Rows      []Row      `json:"rows"`
	FetchedAt *time.Time `json:"fetched_at"`
	NextAt    *time.Time `json:"next_at"`
	Error     string     `json:"error,omitempty"`
	Rate      *RateLimit `json:"rate,omitempty"`
}

// Poller polls GitHub on its own clock. Browsers read the cached snapshot, so
// more screens do not cost more API calls.
type Poller struct {
	GH          *GitHub
	MinInterval time.Duration
	ErrInterval time.Duration
	RateFloor   int // GraphQL points left for gh and everything else

	mu   sync.Mutex
	snap Snapshot
	subs map[chan Snapshot]struct{}
}

func (p *Poller) Snapshot() Snapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.snap
}

// interval spreads the points left above RateFloor over the time to reset.
func (p *Poller) interval(rl RateLimit, now time.Time) time.Duration {
	untilReset := rl.ResetAt.Sub(now)
	if untilReset <= 0 {
		return p.MinInterval
	}
	cost := max(rl.Cost, 1)
	calls := (rl.Remaining - p.RateFloor) / cost
	if calls <= 0 {
		return untilReset + 5*time.Second
	}
	return max(p.MinInterval, untilReset/time.Duration(calls))
}

// NewPoller returns a Poller with the default timings.
func NewPoller(gh *GitHub, minInterval time.Duration) *Poller {
	return &Poller{
		GH:          gh,
		MinInterval: minInterval,
		ErrInterval: 45 * time.Second,
		RateFloor:   300,
		subs:        map[chan Snapshot]struct{}{},
	}
}

// Subscribe returns a channel that gets the current snapshot now and a new
// one after every poll. Call the returned func to stop.
func (p *Poller) Subscribe() (<-chan Snapshot, func()) {
	ch := make(chan Snapshot, 1)
	p.mu.Lock()
	p.subs[ch] = struct{}{}
	ch <- p.snap
	p.mu.Unlock()
	return ch, func() {
		p.mu.Lock()
		delete(p.subs, ch)
		p.mu.Unlock()
	}
}

// publish sends s to every subscriber, replacing a snapshot not yet read.
// Callers hold p.mu.
func (p *Poller) publish(s Snapshot) {
	for ch := range p.subs {
		select {
		case <-ch:
		default:
		}
		ch <- s
	}
}

func (p *Poller) Run(ctx context.Context) {
	for {
		fctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		rows, rl, err := p.GH.Fetch(fctx)
		cancel()

		now := time.Now()
		wait := p.ErrInterval
		p.mu.Lock()
		if err != nil {
			p.snap.Error = err.Error() // keep the old rows on screen
		} else {
			wait = p.interval(rl, now)
			p.snap = Snapshot{Rows: rows, FetchedAt: &now, Rate: &rl}
		}
		next := now.Add(wait)
		p.snap.NextAt = &next
		p.publish(p.snap)
		p.mu.Unlock()

		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// Ack acknowledges PR id's reply-needed and sends the page the row without it
// now, not at the next poll. It is false when nothing waits on that PR.
func (p *Poller) Ack(id string) bool {
	if !p.GH.Ack(id) {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	rows := append([]Row(nil), p.snap.Rows...)
	for i, r := range rows {
		if r.ID == id && r.Reply {
			rows[i].Reply = false
			rows[i].Color, rows[i].Status = r.baseColor, r.baseStatus
		}
	}
	sortRows(rows)
	p.snap.Rows = rows
	p.publish(p.snap)
	return true
}
