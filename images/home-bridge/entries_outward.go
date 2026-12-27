// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"sort"
)

// Calendars and contacts, from the home to the outside service: what a
// round adds where a kind goes both ways. A collection is read (the names
// and versions of what is in it) and held against the pairs:
//
//   - an entry without a pair is new in the home and is made at the service;
//   - an entry whose version is another than its pair says was changed in
//     the home and is written to the service, while that is still at the
//     version the pair says;
//   - a pair whose entry is gone was removed in the home and is taken away
//     at the service, while that is still at the version the pair says.
//     Otherwise the service's version stays and comes back into the home.
//     Where a round would take many away, across all collections of the
//     kind, the brake holds them back until the person says what becomes of
//     them (brake.go).
//
// An entry both sides changed is first kept beside itself as a new entry
// that says so; the service's version then takes the paired entry, and the
// kept one goes out as a new item. An event with attendees, or one somebody
// else organizes, is never written to the service, and neither is an entry
// the bridge cannot read or the service does not take; they are counted and
// the person is told. After every write the pair holds both sides' new
// versions, so the next round finds nothing to do on either side.

// conflictMark is what the summary or name of an entry kept beside its
// newer version ends in.
const conflictMark = " (conflicting copy)"

// outbound is how one collection's entries are written to the outside
// service. body is the entry as the home has it.
type outbound struct {
	// create makes a new item and answers its id and stamp, and the UID the
	// entry has at the home.
	create func(token string, body []byte) (id, stamp, uid string, err error)
	// update writes a changed entry over the item it is paired with and
	// answers the item's new stamp.
	update func(token string, p *Pair, body []byte) (stamp string, err error)
	// remove takes the item of a pair away.
	remove func(token string, p *Pair) error
}

// eventsOut writes the events of one calendar.
func (e *Engine) eventsOut(ctx context.Context, cal Calendar) outbound {
	read := func(body []byte) (Event, string, error) {
		ev, uid, err := decodeEvent(body)
		if err == nil && ev.readOnly() {
			err = errReadOnly
		}
		return ev, uid, err
	}
	return outbound{
		create: func(token string, body []byte) (string, string, string, error) {
			ev, uid, err := read(body)
			if err != nil {
				return "", "", "", err
			}
			made, err := e.Driver.CreateEvent(ctx, token, cal, ev)
			return made.ID, made.Stamp, uid, err
		},
		update: func(token string, p *Pair, body []byte) (string, error) {
			ev, _, err := read(body)
			if err != nil {
				return "", err
			}
			ev.ID, ev.Stamp = p.ID, p.Stamp
			now, err := e.Driver.UpdateEvent(ctx, token, cal, ev)
			return now.Stamp, err
		},
		remove: func(token string, p *Pair) error {
			return e.Driver.DeleteEvent(ctx, token, cal, Event{ID: p.ID, Stamp: p.Stamp})
		},
	}
}

// contactsOut writes the person's contacts.
func (e *Engine) contactsOut(ctx context.Context) outbound {
	return outbound{
		create: func(token string, body []byte) (string, string, string, error) {
			ct, uid, err := decodeContact(body)
			if err != nil {
				return "", "", "", err
			}
			made, err := e.Driver.CreateContact(ctx, token, ct)
			return made.ID, made.Stamp, uid, err
		},
		update: func(token string, p *Pair, body []byte) (string, error) {
			ct, _, err := decodeContact(body)
			if err != nil {
				return "", err
			}
			ct.ID, ct.Stamp = p.ID, p.Stamp
			now, err := e.Driver.UpdateContact(ctx, token, ct)
			return now.Stamp, err
		},
		remove: func(token string, p *Pair) error {
			return e.Driver.DeleteContact(ctx, token, Contact{ID: p.ID, Stamp: p.Stamp})
		},
	}
}

// token is the person's credential at the outside service for now.
func (c *collection) token() (string, error) { return c.acc.token(c.ctx) }

// round brings a reading of the outside service into the collection and,
// where the kind goes both ways, writes what was made or changed in the
// collection to the service. It answers the pairs whose entry was removed in
// the home: taking those away at the service is the brake's to decide on,
// for all collections of the kind at once (settle). seen is false where the
// home's side could not be read, so that what was removed there is not
// known.
func (c *collection) round(entries []entry, full, both bool, out outbound) (gone []*Pair, seen bool) {
	if !both {
		c.sync(entries, full)
		return nil, true
	}
	home, err := c.listHome()
	if err != nil {
		// Without the home's side nothing is sent; the mirror goes on.
		c.fail("a collection was not read at the home", c.name, err)
		c.sync(entries, full)
		return nil, false
	}
	// What the reading has news of is the service's to say this round.
	news, listed := map[string]bool{}, map[string]bool{}
	for _, en := range entries {
		listed[en.id] = true
		if p := c.pairs[en.id]; p == nil || en.deleted || en.stamp == "" || p.Stamp != en.stamp {
			news[en.id] = true
		}
	}
	if full {
		for id := range c.pairs {
			if !listed[id] {
				news[id] = true
			}
		}
	}
	c.conflicts(entries, home)
	c.sync(entries, full)
	return c.outward(home, news, out), true
}

// listHome reads what is in the collection at the home: the version of
// every entry by its name.
func (c *collection) listHome() (map[string]string, error) {
	listing, err := c.dav.list(c.ctx, c.target)
	if err != nil {
		return nil, err
	}
	home := map[string]string{}
	for _, en := range listing {
		if !en.Folder {
			home[en.Name] = en.ETag
		}
	}
	return home, nil
}

// conflicts keeps the home's version of every entry both sides changed:
// as a new entry beside the paired one, which the service's version is then
// written over. The home's version of an event that stays read-only is not
// kept: there the service's version is the only one.
func (c *collection) conflicts(entries []entry, home map[string]string) {
	for _, en := range entries {
		p := c.pairs[en.id]
		if p == nil || en.deleted || (en.stamp != "" && en.stamp == p.Stamp) || p.ETag == "" {
			continue
		}
		etag, there := home[p.Href]
		if !there || etag == p.ETag {
			continue
		}
		if p.OneWay || en.oneWay {
			c.res.readOnly++
			continue
		}
		body, tag, err := c.dav.getEntry(c.ctx, c.target+p.Href)
		if errors.Is(err, errMissing) {
			continue
		}
		if err == nil {
			if tag == "" {
				tag = etag
			}
			stem := "conflict-" + short(p.Href+"\n"+tag, 24)
			href := stem + c.ext()
			var kept string
			kept, err = c.dav.putEntry(c.ctx, c.target+href, c.contentType(), conflictCopy(body, stem+"@"+c.e.Driver.Name()+".bridge", conflictMark), "", true)
			if errors.Is(err, ErrChanged) {
				err = nil // kept in an earlier round already
			} else if err == nil {
				if kept == "" {
					if st, serr := c.dav.stat(c.ctx, c.target+href); serr == nil {
						kept = st.ETag
					}
				}
				home[href] = kept
				c.e.Log.Info("an entry changed on both sides; the home's version was kept beside it", "person", c.person, "kind", string(c.kind), "collection", c.name, "as", href)
			}
		}
		if err != nil {
			// Not kept: the entry is left as it is this round, rather than
			// written over.
			c.fail("an entry changed on both sides was not kept", en.id, err)
			if c.held == nil {
				c.held = map[string]bool{}
			}
			c.held[en.id] = true
		}
	}
}

// refused counts an entry that is not written back, by why, and reports
// whether err is such a reason.
func (c *collection) refused(err error) bool {
	switch {
	case errors.Is(err, errReadOnly):
		c.res.readOnly++
	case errors.Is(err, errUnsendable):
		c.res.unsent++
		c.e.Log.Info("an entry of the home was not written back", "person", c.person, "kind", string(c.kind), "collection", c.name, "why", err.Error())
	case errors.Is(err, errOutsideChanged):
		// The next reading of the service brings its version.
	default:
		return false
	}
	return true
}

// outward writes what was made or changed in the collection to the outside
// service, and answers the pairs whose entry was removed there, which would
// be taken away at the service. home is the collection as it was read before
// the round wrote into it; news are the items the service's reading spoke
// of, which are left alone.
func (c *collection) outward(home map[string]string, news map[string]bool, out outbound) []*Pair {
	byHref := map[string]*Pair{}
	for _, p := range c.pairs {
		byHref[p.Href] = p
	}
	hrefs := make([]string, 0, len(home))
	for href := range home {
		hrefs = append(hrefs, href)
	}
	sort.Strings(hrefs)
	for _, href := range hrefs {
		if c.ctx.Err() != nil {
			return nil
		}
		p := byHref[href]
		switch {
		case p != nil && (news[p.ID] || p.ETag == "" || home[href] == p.ETag):
			continue
		case p != nil && p.OneWay:
			c.res.readOnly++
			continue
		}
		body, etag, err := c.dav.getEntry(c.ctx, c.target+href)
		if errors.Is(err, errMissing) {
			continue
		}
		if err != nil {
			c.fail("an entry was not read at the home", href, err)
			continue
		}
		if etag == "" {
			etag = home[href]
		}
		token, err := c.token()
		if err != nil {
			c.fail("an entry was not written to the service", href, err)
			continue
		}
		if p == nil {
			id, stamp, uid, err := out.create(token, body)
			if err == nil && id == "" {
				err = errors.New("the service made an item and named none")
			}
			if c.refused(err) {
				continue
			}
			if err != nil {
				c.fail("an entry was not made at the service", href, err)
				continue
			}
			p = &Pair{Person: c.person, Kind: c.kind, Collection: c.name, ID: id, Stamp: stamp, Href: href, ETag: etag, Name: uid}
			c.pairs[id] = p
		} else {
			stamp, err := out.update(token, p, body)
			if c.refused(err) {
				continue
			}
			if err != nil {
				c.fail("an entry was not written to the service", p.ID, err)
				continue
			}
			p.Stamp, p.ETag = stamp, etag
		}
		if err := c.e.Store.Save(c.ctx, *p); err != nil {
			c.fail("a pair was not kept", p.ID, err)
		}
	}
	var gone []*Pair
	for id, p := range c.pairs {
		if _, there := home[p.Href]; there || news[id] {
			continue
		}
		if p.OneWay {
			c.res.readOnly++
			continue
		}
		gone = append(gone, p)
	}
	sort.Slice(gone, func(i, j int) bool { return gone[i].ID < gone[j].ID })
	return gone
}

// remove takes away at the service the item of a pair whose entry was
// removed in the home, and lets go of the pair.
func (c *collection) remove(p *Pair, out outbound) {
	token, err := c.token()
	if err == nil {
		err = out.remove(token, p)
	}
	if c.refused(err) {
		return
	}
	if err != nil {
		c.fail("an entry removed here was not taken away at the service", p.ID, err)
		return
	}
	if err := c.e.Store.Remove(c.ctx, *p); err != nil {
		c.fail("a pair was not dropped", p.ID, err)
		return
	}
	delete(c.pairs, p.ID)
}

// removals are the deletions one collection would send in a round.
type removals struct {
	c    *collection
	out  outbound
	gone []*Pair // the pairs whose entry was removed in the home
	// all reads everything the service has for the collection, ready for
	// the home: the round's own reading where that was of everything.
	all func() ([]entry, error)
	// cursor is where the next reading of the service starts, as the round
	// left it.
	cursor string
}

// settle is the end of a round for calendars or contacts: what was removed
// in the home is taken away at the service, held back, or brought back, as
// the brake says for all of the kind's collections together. before is how
// many pairs of the kind the mirror held when the round began; whole says
// every collection of the kind was read on both sides.
func (e *Engine) settle(ctx context.Context, person string, kind Kind, before int, answer HeldAnswer, waiting []removals, whole bool, res *result) {
	var keys []string
	for _, w := range waiting {
		for _, p := range w.gone {
			keys = append(keys, w.c.name+"\x00"+p.ID)
		}
	}
	if ctx.Err() != nil {
		return
	}
	switch what, token := e.brake(ctx, person, kind, keys, before, answer, whole); what {
	case holdThem:
		res.braked = &Held{Count: len(keys), Token: token}
	case restoreThem:
		for _, w := range waiting {
			w.c.restore(w)
		}
	default:
		for _, w := range waiting {
			for _, p := range w.gone {
				if ctx.Err() != nil {
					return
				}
				w.c.remove(p, w.out)
			}
		}
	}
}

// restore brings back into the collection the entries that were removed in
// the home: the person's answer to deletions the brake held. Nothing is
// taken away at the service.
//
// The mirror first lets go of every one of them and forgets how far the
// service was read. Whatever happens from there on, none of them is taken
// for removed here again; and an entry that does not come back now, or a
// round that is cut short, leaves a collection the next round reads whole,
// which brings what is missing as new. An item that is gone at the service
// as well has nothing to come back from, and stays let go of.
func (c *collection) restore(w removals) {
	if err := c.e.Store.SetCursor(c.ctx, c.person, c.kind, c.name, ""); err != nil {
		// Nothing was let go of: the next round finds the same set, and the
		// same answer.
		c.fail("the entries removed here were not brought back", c.name, err)
		return
	}
	for _, p := range w.gone {
		if err := c.e.Store.Remove(c.ctx, *p); err != nil {
			c.fail("a pair was not dropped", p.ID, err)
		}
	}
	// Read while the pairs are still at hand: an entry the home made keeps
	// the UID it had.
	entries, err := w.all()
	byID := map[string]entry{}
	for _, en := range entries {
		byID[en.id] = en
	}
	failed := c.res.failed
	if err != nil {
		c.fail("the entries removed here were not brought back", c.name, err)
	}
	for _, p := range w.gone {
		delete(c.pairs, p.ID)
		en, there := byID[p.ID]
		if err != nil || !there || en.deleted {
			continue
		}
		if cerr := c.ctx.Err(); cerr != nil {
			c.fail("an entry removed here was not brought back", p.ID, cerr)
			continue
		}
		// At the place and under the name it had, as a new entry: nothing
		// is there to write over.
		was := *p
		was.ETag = ""
		c.write(en, &was)
	}
	if c.res.failed > failed {
		return
	}
	// All of them are back: the next reading starts where the round left
	// it.
	if err := c.e.Store.SetCursor(c.ctx, c.person, c.kind, c.name, w.cursor); err != nil {
		c.fail("a cursor was not kept", c.name, err)
	}
}
