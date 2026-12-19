package install

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// What a request changes of the VM, in the event journal: its network, who may log in over SSH,
// the uplinks' mode, a service stopped or started, a set's elements. Each entry says what changed
// the socket the request came by (Via) and, through the app's, the service it came from (Service),
// never a secret.

// The sockets a request comes by.
const (
	viaApp      = "app"
	viaOperator = "operator"
)

// origin is where a request came from: the socket it came by and, through the app's, the service.
type origin struct{ via, service string }

// originOf is where r came from.
func originOf(r *http.Request) origin {
	if c, ok := callerOf(r); ok {
		return origin{via: viaApp, service: c.service}
	}
	return origin{via: viaOperator}
}

// change is e, asked for by o.
func (o origin) change(e Event) Event {
	e.Via, e.Service = o.via, o.service
	return e
}

// The actions of a change that may await confirmation.
const (
	changeSet       = "set"
	changeReset     = "reset"
	changeConfirmed = "confirmed"
	changeReverted  = "reverted"
)

// revertBy is the why of a revert r asks: through the app socket, followed by the service.
func revertBy(r *http.Request) string {
	if c, ok := callerOf(r); ok {
		return revertAskedApp + c.service
	}
	return revertAsked
}

// revertedEvent is the entry of owner's change (a NIC's role, empty the primary's; or sshOwner)
// undone for why; none for a change that could not be applied, which was never journaled, nor for
// a record applied again, which changes nothing.
func revertedEvent(owner, why string) (Event, bool) {
	e := Event{Kind: evNetworkChanged, Target: owner, Action: changeReverted}
	if owner == sshOwner {
		e.Kind, e.Target = evSSHChanged, ""
	}
	if service, ok := strings.CutPrefix(why, revertAskedApp); ok {
		return origin{via: viaApp, service: service}.change(e), true
	}
	switch why {
	case revertAsked:
		e.Via = viaOperator
	case notConfirmed, restartedUnconfirmed, rebootedUnconfirmed:
		e.Reason = why
	default:
		return Event{}, false
	}
	return e, true
}

// settledPrefix starts the name of a settlement's file, in the install's directory.
const settledPrefix = ".stowage-settled-"

// settlement is how a change awaiting confirmation ends: the entry that says so, kept in a file of
// its own from before the change's record settles until the journal holds it. A daemon stopped
// between, and the boot's undo, which writes no journal, so leave the next start what happened
// rather than a guess. An older release reads the records strictly, and never this file.
type settlement struct {
	// Owner is the change's (a NIC's role, empty the primary's; or sshOwner), ID its window's (its
	// record's Pending), which names the file.
	Owner string `json:"owner"`
	ID    string `json:"id"`
	Event Event  `json:"event"`
}

// settlementOf is the end e, now, of owner's change of the window id.
func settlementOf(owner, id string, e Event) settlement {
	e.At = time.Now().UTC()
	return settlement{Owner: owner, ID: id, Event: e}
}

// settledFile is the file of the settlement of the window id, of the install in dir.
func settledFile(dir, id string) string { return filepath.Join(dir, settledPrefix+id) }

// markSettled records s, before its change's record settles. One that cannot be written leaves
// none: an earlier end of the same window (a confirmation that failed) is not this one.
func markSettled(dir string, s settlement) error {
	raw, err := json.Marshal(s)
	if err == nil {
		err = writePrivate(settledFile(dir, s.ID), raw)
	}
	if err != nil {
		return errors.Join(err, dropSettled(dir, s.ID))
	}
	return nil
}

// dropSettled removes the file of the settlement of the window id, if any.
func dropSettled(dir, id string) error {
	if err := os.Remove(settledFile(dir, id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// settling records, in the file and in the daemon, that e is about to end owner's change of the
// window id; a file that cannot be written is logged, and stops neither a confirmation nor an
// undo. netMu is held.
func (h *Hostd) settling(owner, id string, e Event) {
	s := settlementOf(owner, id, e)
	if err := markSettled(h.O.Dir, s); err != nil {
		h.O.logf("how the change awaiting confirmation ends is not recorded: %v", err)
	}
	if h.endings == nil {
		h.endings = map[string]settlement{}
	}
	h.endings[owner] = s
}

// settled journals the end settling recorded of owner's change, its record having settled, or
// another change taking the place of one whose undo is not over; none without. netMu is held.
func (h *Hostd) settled(owner string) {
	if s, ok := h.endings[owner]; ok {
		delete(h.endings, owner)
		h.journalEnd(s)
	}
}

// journalEnd journals s, whose file goes once the journal holds it.
func (h *Hostd) journalEnd(s settlement) {
	h.change(s.Event, false, func() {
		if err := dropSettled(h.O.Dir, s.ID); err != nil {
			h.O.logf("%v", err)
		}
	})
}

// settleLeft journals, as the daemon starts, the settlements left by one stopped before it did,
// and by the boot, the oldest first. One whose change still awaits confirmation did not happen:
// this daemon's undo of it records its own.
func (h *Hostd) settleLeft() {
	files, _ := filepath.Glob(filepath.Join(h.O.Dir, settledPrefix+"*"))
	var left []settlement
	for _, file := range files {
		var s settlement
		raw, err := os.ReadFile(file)
		if err == nil {
			err = json.Unmarshal(raw, &s)
		}
		if err == nil && settledFile(h.O.Dir, s.ID) != file {
			err = errors.New("it names another window")
		}
		if err != nil {
			h.O.logf("%s does not read (%v): dropped", file, err)
		} else if id, err := h.pendingID(s.Owner); err != nil {
			continue // a record that does not read: left until it does, or is dropped
		} else if id != s.ID {
			left = append(left, s)
			continue
		}
		if err := os.Remove(file); err != nil {
			h.O.logf("%v", err)
		}
	}
	slices.SortStableFunc(left, func(a, b settlement) int { return a.Event.At.Compare(b.Event.At) })
	for _, s := range left {
		h.journalEnd(s)
	}
}

// pendingID is the window of owner's change awaiting confirmation, empty for none.
func (h *Hostd) pendingID(owner string) (string, error) {
	if owner == sshOwner {
		st, _, err := h.sshRead()
		if err != nil || st.Pending == nil {
			return "", err
		}
		return st.Pending.ID, nil
	}
	for _, f := range h.netFiles().all() {
		if f.role == owner {
			st, err := f.read()
			if err != nil || st.Pending == nil {
				return "", err
			}
			return st.Pending.ID, nil
		}
	}
	return "", nil // a role this release no longer has
}

// netText is the settings c in one line; nil is none.
func netText(c *NetConfig) string {
	if c == nil {
		return ""
	}
	out := []string{strings.TrimSpace(c.Mode + " " + c.Address)}
	add := func(k, v string) {
		if v != "" {
			out = append(out, k+" "+v)
		}
	}
	add("gateway", c.Gateway)
	if c.IPv6 {
		out = append(out, "IPv6")
	}
	add("address6", c.Address6)
	add("gateway6", c.Gateway6)
	add("dns", strings.Join(c.DNS, " "))
	add("dhcp pool", c.DHCPPool)
	if n := len(c.Reservations); n > 0 {
		out = append(out, fmt.Sprintf("%d kept addresses", n))
	}
	return strings.Join(out, ", ")
}

// maxSourcesText bounds the sources an entry lists.
const maxSourcesText = 20

// sourcesText lists SSH's sources, the first maxSourcesText of them.
func sourcesText(sources []string) string {
	if n := len(sources) - maxSourcesText; n > 0 {
		return strings.Join(sources[:maxSourcesText], ", ") + fmt.Sprintf(" and %d more", n)
	}
	return strings.Join(sources, ", ")
}

const (
	// countEvery is, in units, the period the same change, asked again, is counted in.
	countEvery = 3600
	// changesRetry is, in units, the wait before entries the journal refused are written again.
	changesRetry = 60
	// changesStop bounds the daemon's stop on the entries left to write.
	changesStop = 10 * time.Second
)

// tally is what the requests for one action on a target add up to since its last entry; event holds
// what the last of them said, at its place among the target's requests.
type tally struct {
	event Event
	last  int
}

// tallied is a target's period: its actions asked for again since their entry, and its timer.
type tallied struct {
	of    map[string]*tally
	asked int
	timer stopper
}

// queued is an entry the journal does not hold yet; written runs once it does.
type queued struct {
	event   Event
	written func()
}

// changes are the entries on their way to the journal, in order. A change is made under locks a
// revert waits for (netMu), and the journal's own lock is shared with other processes: so a change
// only queues its entry, and a writer that holds none of the daemon's locks appends the queue,
// keeping what the journal refuses.
//
// The changes a service may ask for often (a set's elements, a service's start, the uplinks' mode,
// a network change without a window) are counted: an action on a target is queued the first time at
// once, then one entry a period with its count, so they never push the other entries out of the
// journal. What was counted is queued in the order of each action's last request, and before any
// other entry of the target, so a target's last entry is always its last change.
type changes struct {
	mu    sync.Mutex
	of    map[string]*tallied
	queue []queued
	// serving: the writer runs on its own (Serve); else the one who queues writes.
	serving, closed bool
	// writing is closed when the writer under way ends; nil without one.
	writing chan struct{}
	retry   stopper
}

// change journals e, a change a request, a window's end or a boot made; counted, the same action
// from the same service or socket, ended alike, is counted together whatever it set (Reason, the last's).
// written, if any, runs once the journal holds e.
func (h *Hostd) change(e Event, counted bool, written func()) {
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	c := &h.changes
	c.mu.Lock()
	target := e.Kind + "\x00" + e.Target
	p := c.of[target]
	key := strings.Join([]string{e.Action, e.State, e.Via, e.Service}, "\x00")
	if counted {
		if p == nil && !c.closed {
			p = &tallied{of: map[string]*tally{}}
			if c.of == nil {
				c.of = map[string]*tallied{}
			}
			c.of[target] = p
			h.armTallied(target, p)
		}
		if p != nil && p.of[key] != nil {
			t := p.of[key]
			p.asked++
			e.Changes, e.Added, e.Deleted = t.event.Changes+1, t.event.Added+e.Added, t.event.Deleted+e.Deleted
			t.event, t.last = e, p.asked
			c.mu.Unlock()
			return
		}
		e.Changes = 1
	}
	if p != nil {
		c.flush(p)
		if counted {
			p.of[key] = &tally{}
		}
	}
	c.queue = append(c.queue, queued{e, written})
	c.mu.Unlock()
	h.writeQueued()
}

// armTallied ends p's period: what it counted is queued and another starts; one that counted
// nothing ends it, the target's next change then queued at once. changes.mu is held.
func (h *Hostd) armTallied(target string, p *tallied) {
	c := &h.changes
	p.timer = h.changeTimer(countEvery, func() {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return
		}
		if c.flush(p) {
			h.armTallied(target, p)
		} else {
			delete(c.of, target)
		}
		c.mu.Unlock()
		h.writeQueued()
	})
}

// changeTimer runs f after n units; never for a daemon that does not serve, which no Serve stops.
// changes.mu is held.
func (h *Hostd) changeTimer(n time.Duration, f func()) stopper {
	if !h.changes.serving && h.afterFunc == nil {
		return stoppedTimer{}
	}
	return h.armTimer(n*h.unit(), f)
}

// flush queues what p counted, in the order of the last requests, and says whether there was any.
// mu is held.
func (c *changes) flush(p *tallied) bool {
	var due []*tally
	for _, key := range sortedKeys(p.of) {
		if t := p.of[key]; t.event.Changes > 0 {
			due = append(due, t)
		}
	}
	slices.SortFunc(due, func(a, b *tally) int { return a.last - b.last })
	for _, t := range due {
		c.queue = append(c.queue, queued{event: t.event})
		t.event = Event{}
	}
	return len(due) > 0
}

// writeQueued has the queue written: by a writer of its own while the daemon serves, unless one is
// under way, which takes what was queued meanwhile; else here.
func (h *Hostd) writeQueued() {
	c := &h.changes
	c.mu.Lock()
	if c.writing != nil || len(c.queue) == 0 {
		c.mu.Unlock()
		return
	}
	done := make(chan struct{})
	c.writing = done
	serving := c.serving
	c.mu.Unlock()
	write := func() {
		defer close(done)
		for more := true; more; {
			more, _ = h.writeBatch(0)
		}
	}
	if serving {
		go write()
		return
	}
	write()
}

// writeBatch appends the queue to the journal in one append, waiting at most wait for its lock (0:
// as long as it takes), and says whether to look again: not once the queue is empty, which ends the
// writer, nor when the journal refused it (the error), the entries then kept, first, for a later try.
func (h *Hostd) writeBatch(wait time.Duration) (bool, error) {
	c := &h.changes
	c.mu.Lock()
	batch := c.queue
	c.queue = nil
	if len(batch) == 0 {
		c.writing = nil
		c.mu.Unlock()
		return false, nil
	}
	c.mu.Unlock()
	evs := make([]Event, len(batch))
	for i, q := range batch {
		evs[i] = q.event
	}
	j := h.journal()
	j.wait = wait
	_, err := j.append(evs...)
	if err != nil {
		h.O.logf("the event journal: %v", err)
	}
	if err != nil && !errors.As(err, new(notRotated)) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.queue = append(batch, c.queue...)
		c.writing = nil
		if !c.closed {
			if c.retry != nil {
				c.retry.Stop()
			}
			c.retry = h.changeTimer(changesRetry, h.writeQueued)
		}
		return false, err
	}
	for _, q := range batch {
		if q.written != nil {
			q.written()
		}
	}
	return true, nil
}

// closeChanges writes, as the daemon stops, what is queued and what each period under way counted;
// a journal whose lock stays held past changesStop keeps the stop no longer.
func (h *Hostd) closeChanges() {
	c := &h.changes
	c.mu.Lock()
	c.closed, c.serving = true, false // a request still under way writes its own
	for _, target := range sortedKeys(c.of) {
		c.of[target].timer.Stop()
		c.flush(c.of[target])
	}
	c.of = nil
	if c.retry != nil {
		c.retry.Stop()
	}
	c.mu.Unlock()
	for {
		c.mu.Lock()
		writing, left := c.writing, len(c.queue)
		if writing == nil && left > 0 {
			done := make(chan struct{})
			defer close(done)
			c.writing = done
		}
		c.mu.Unlock()
		switch {
		case writing != nil:
			select {
			case <-writing:
			case <-time.After(changesStop):
				h.O.logf("the event journal: a write did not end within %s: the last changes are not in it", changesStop)
				return
			}
		case left == 0:
			return
		default:
			for more := true; more; {
				var err error
				if more, err = h.writeBatch(changesStop); err != nil {
					return
				}
			}
		}
	}
}
