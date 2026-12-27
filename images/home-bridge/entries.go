// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
)

// Calendars and contacts: each calendar of the outside service is one
// calendar of the bridge's own at the home, and the person's contacts one
// address book. The collections are the bridge's, named so that they are
// found again (the driver's prefix and a hash of the calendar's id), and
// what is in them follows the outside service: an entry changed there is
// written again, one gone there is removed while the home's copy is still
// the one the bridge wrote. The person's own calendars and address books are
// never touched.
//
// Where a kind goes both ways, what somebody made, changed or removed in
// one of these collections is written to the outside service as well
// (entries_outward.go). An entry both sides changed is kept twice: the
// outside service's version stays the paired entry, and the home's version
// becomes an entry of its own beside it.

// entry is an event or a contact, ready for the home.
type entry struct {
	id      string
	stamp   string
	deleted bool
	// oneWay marks an entry that is never written back: an event with
	// attendees, or one somebody else organizes.
	oneWay bool
	body   []byte
}

// collection is one calendar or address book of the bridge's at the home.
type collection struct {
	e      *Engine
	ctx    context.Context
	person string
	kind   Kind
	dav    *DAV
	acc    *access
	name   string // its name under the home set
	target string // its address, ending in a slash
	pairs  map[string]*Pair
	res    *result
	// held are the entries a round does not write into the home: ones whose
	// version at the home could not be kept beside them first.
	held map[string]bool
}

func (c *collection) contentType() string {
	if c.kind == Contacts {
		return "text/vcard; charset=utf-8"
	}
	return "text/calendar; charset=utf-8"
}

func (c *collection) ext() string {
	if c.kind == Contacts {
		return ".vcf"
	}
	return ".ics"
}

func (c *collection) fail(what, id string, err error) {
	c.res.failed++
	c.e.Log.Warn(what, "person", c.person, "kind", string(c.kind), "collection", c.name, "item", short(id, 12), "error", err.Error())
}

// sync writes what is new or changed and removes what is gone. full says
// the entries are all there is.
func (c *collection) sync(entries []entry, full bool) {
	seen := map[string]bool{}
	for _, en := range entries {
		p := c.pairs[en.id]
		if en.deleted {
			if p != nil {
				c.drop(p)
			}
			continue
		}
		seen[en.id] = true
		if (p != nil && en.stamp != "" && p.Stamp == en.stamp) || c.held[en.id] {
			continue
		}
		c.write(en, p)
	}
	if !full {
		return
	}
	for id, p := range c.pairs {
		if !seen[id] {
			c.drop(p)
		}
	}
}

// write puts an item of the outside service into the collection and pairs
// the two: over the entry of the pair it has (p), or as a new entry where it
// has none. It reports whether the entry is there and paired.
func (c *collection) write(en entry, p *Pair) bool {
	// The entry's name at the home is a hash of its id: ids of the outside
	// services are long and hold characters an address does not take well.
	href, ifMatch := short(en.id, 32)+c.ext(), ""
	if p != nil {
		href, ifMatch = p.Href, p.ETag
	}
	target := c.target + href
	etag, err := c.dav.putEntry(c.ctx, target, c.contentType(), en.body, ifMatch, ifMatch == "")
	if errors.Is(err, ErrChanged) {
		// The home's copy is another than the pair says: somebody changed
		// or removed it there, or the pair was lost. The collection is a
		// mirror, so it follows the outside service.
		st, serr := c.dav.stat(c.ctx, target)
		if serr != nil {
			err = serr
		} else {
			etag, err = c.dav.putEntry(c.ctx, target, c.contentType(), en.body, st.ETag, !st.Exists)
		}
	}
	if err != nil {
		c.fail("an entry was not written", en.id, err)
		return false
	}
	if etag == "" {
		if st, err := c.dav.stat(c.ctx, target); err == nil {
			etag = st.ETag
		}
	}
	np := &Pair{Person: c.person, Kind: c.kind, Collection: c.name, ID: en.id, Stamp: en.stamp, Href: href, ETag: etag, OneWay: en.oneWay}
	if p != nil {
		np.Name = p.Name
	}
	if err := c.e.Store.Save(c.ctx, *np); err != nil {
		c.fail("a pair was not kept", en.id, err)
		return false
	}
	c.pairs[en.id] = np
	return true
}

// drop removes an entry that is gone at the outside service, while the
// home's copy is still the one the bridge wrote; one changed there stays and
// is let go of.
func (c *collection) drop(p *Pair) {
	err := c.dav.remove(c.ctx, c.target+p.Href, p.ETag)
	if err != nil && !errors.Is(err, ErrChanged) {
		c.fail("an entry that is gone was not removed", p.ID, err)
		return
	}
	if err := c.e.Store.Remove(c.ctx, *p); err != nil {
		c.fail("a pair was not dropped", p.ID, err)
		return
	}
	delete(c.pairs, p.ID)
}

// open makes sure the collection is there. One the bridge has to make again
// (somebody removed it at the home) is filled anew: what was kept about it
// is dropped, and the reading starts over.
func (c *collection) open(displayName string) (cursor string, err error) {
	created, err := c.dav.ensureCollection(c.ctx, c.target, c.kind, displayName)
	if err != nil {
		return "", err
	}
	if cursor, err = c.e.Store.Cursor(c.ctx, c.person, c.kind, c.name); err != nil {
		return "", err
	}
	if !created {
		return cursor, nil
	}
	for id, p := range c.pairs {
		if err := c.e.Store.Remove(c.ctx, *p); err != nil {
			return "", err
		}
		delete(c.pairs, id)
	}
	return "", c.e.Store.SetCursor(c.ctx, c.person, c.kind, c.name, "")
}

// retire empties a collection whose calendar is gone at the outside
// service, and removes it once nothing is left in it.
func (c *collection) retire() {
	before := c.res.failed
	for _, p := range c.pairs {
		c.drop(p)
	}
	if c.res.failed > before {
		return
	}
	n, err := c.dav.children(c.ctx, c.target)
	if err == nil && n == 0 {
		err = c.dav.remove(c.ctx, c.target, "")
	}
	if err != nil && !errors.Is(err, errMissing) {
		c.fail("a calendar that is gone was not removed", c.name, err)
		return
	}
	if err := c.e.Store.SetCursor(c.ctx, c.person, c.kind, c.name, ""); err != nil {
		c.fail("a cursor was not dropped", c.name, err)
	}
}

// collections groups a person's pairs of a kind by collection.
func (e *Engine) collections(ctx context.Context, person string, kind Kind) (map[string]map[string]*Pair, error) {
	stored, err := e.Store.Pairs(ctx, person, kind)
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]*Pair{}
	for i := range stored {
		p := stored[i]
		if out[p.Collection] == nil {
			out[p.Collection] = map[string]*Pair{}
		}
		out[p.Collection][p.ID] = &p
	}
	return out, nil
}

// uid is an entry's UID at the home: the same for the same item, always.
func (e *Engine) uid(id string) string { return id + "@" + e.Driver.Name() + ".bridge" }

// uid is the UID an item is written into the collection with: the one the
// home gave the entry where the home made it, else the bridge's own.
func (c *collection) uid(id string) string {
	if p := c.pairs[id]; p != nil && p.Name != "" {
		return p.Name
	}
	return c.e.uid(id)
}

// syncCalendars brings a person's calendars.
func (e *Engine) syncCalendars(ctx context.Context, person string, acc *access, dav *DAV, both bool, answer HeldAnswer) (*result, error) {
	homeSet, err := dav.homeSet(ctx, Calendars)
	if err != nil {
		return nil, err
	}
	token, err := acc.token(ctx)
	if err != nil {
		return nil, err
	}
	calendars, err := e.Driver.Calendars(ctx, token)
	if err != nil {
		return nil, err
	}
	byCollection, err := e.collections(ctx, person, Calendars)
	if err != nil {
		return nil, err
	}
	res := &result{}
	before := 0
	for _, pairs := range byCollection {
		before += len(pairs)
	}
	var waiting []removals
	var read []*collection
	whole := true
	current := map[string]bool{}
	for _, cal := range calendars {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		name := e.Driver.Prefix() + "-" + short(cal.ID, 12)
		current[name] = true
		c := &collection{e: e, ctx: ctx, person: person, kind: Calendars, dav: dav, acc: acc, name: name, target: homeSet + name + "/", pairs: byCollection[name], res: res}
		if c.pairs == nil {
			c.pairs = map[string]*Pair{}
		}
		title := cal.Name
		if title == "" {
			title = "Calendar"
		}
		cursor, err := c.open(title + " (" + e.Driver.Label() + ")")
		if err != nil {
			c.fail("a calendar was not made ready", cal.ID, err)
			res.items += len(c.pairs)
			whole = false
			continue
		}
		if token, err = acc.token(ctx); err != nil {
			return res, err
		}
		listing, err := e.Driver.Events(ctx, token, cal, cursor)
		if err != nil {
			c.fail("a calendar was not read", cal.ID, err)
			res.items += len(c.pairs)
			whole = false
			continue
		}
		ready := func(events []Event) []entry {
			entries := make([]entry, 0, len(events))
			for _, ev := range events {
				en := entry{id: ev.ID, stamp: ev.Stamp, deleted: ev.Deleted}
				if !ev.Deleted {
					en.oneWay = ev.readOnly()
					en.body = encodeEvent(ev, c.uid(ev.ID), e.now())
				}
				entries = append(entries, en)
			}
			return entries
		}
		entries := ready(listing.Events)
		failed := res.failed
		out := e.eventsOut(ctx, cal)
		gone, seen := c.round(entries, listing.Full, both, out)
		whole = whole && seen
		if res.failed == failed {
			cursor = listing.Cursor
			if err := e.Store.SetCursor(ctx, person, Calendars, name, cursor); err != nil {
				c.fail("a cursor was not kept", cal.ID, err)
			}
		}
		read = append(read, c)
		if len(gone) > 0 {
			waiting = append(waiting, removals{c: c, out: out, gone: gone, cursor: cursor, all: func() ([]entry, error) {
				if listing.Full {
					return entries, nil
				}
				token, err := acc.token(ctx)
				if err != nil {
					return nil, err
				}
				everything, err := e.Driver.Events(ctx, token, cal, "")
				if err != nil {
					return nil, err
				}
				return ready(everything.Events), nil
			}})
		}
	}
	if both {
		e.settle(ctx, person, Calendars, before, answer, waiting, whole, res)
	}
	for _, c := range read {
		res.items += len(c.pairs)
	}
	for name, pairs := range byCollection {
		if current[name] {
			continue
		}
		c := &collection{e: e, ctx: ctx, person: person, kind: Calendars, dav: dav, acc: acc, name: name, target: homeSet + name + "/", pairs: pairs, res: res}
		c.retire()
	}
	return res, nil
}

// syncContacts brings a person's contacts.
func (e *Engine) syncContacts(ctx context.Context, person string, acc *access, dav *DAV, both bool, answer HeldAnswer) (*result, error) {
	homeSet, err := dav.homeSet(ctx, Contacts)
	if err != nil {
		return nil, err
	}
	byCollection, err := e.collections(ctx, person, Contacts)
	if err != nil {
		return nil, err
	}
	res := &result{}
	before := 0
	for _, pairs := range byCollection {
		before += len(pairs)
	}
	name := e.Driver.Prefix() + "-contacts"
	c := &collection{e: e, ctx: ctx, person: person, kind: Contacts, dav: dav, acc: acc, name: name, target: homeSet + name + "/", pairs: byCollection[name], res: res}
	if c.pairs == nil {
		c.pairs = map[string]*Pair{}
	}
	cursor, err := c.open(e.Driver.Label())
	if err != nil {
		return nil, err
	}
	token, err := acc.token(ctx)
	if err != nil {
		return nil, err
	}
	listing, err := e.Driver.People(ctx, token, cursor)
	if err != nil {
		return nil, err
	}
	ready := func(contacts []Contact) []entry {
		entries := make([]entry, 0, len(contacts))
		for _, ct := range contacts {
			en := entry{id: ct.ID, stamp: ct.Stamp, deleted: ct.Deleted}
			if !ct.Deleted {
				en.body = encodeContact(ct, c.uid(ct.ID))
			}
			entries = append(entries, en)
		}
		return entries
	}
	entries := ready(listing.Contacts)
	out := e.contactsOut(ctx)
	gone, seen := c.round(entries, listing.Full, both, out)
	if res.failed == 0 {
		cursor = listing.Cursor
		if err := e.Store.SetCursor(ctx, person, Contacts, name, cursor); err != nil {
			return res, err
		}
	}
	if both {
		e.settle(ctx, person, Contacts, before, answer, []removals{{c: c, out: out, gone: gone, cursor: cursor, all: func() ([]entry, error) {
			if listing.Full {
				return entries, nil
			}
			token, err := acc.token(ctx)
			if err != nil {
				return nil, err
			}
			everything, err := e.Driver.People(ctx, token, "")
			if err != nil {
				return nil, err
			}
			return ready(everything.Contacts), nil
		}}}, seen, res)
	}
	res.items = len(c.pairs)
	return res, nil
}
