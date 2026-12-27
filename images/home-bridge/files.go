// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
)

// Files: the person's drive at the outside service, mirrored into one folder
// of their home. The pairs say what the mirror holds and in which version,
// which is how the bridge tells its own copies from what somebody changed or
// put there:
//
//   - a file new or changed at the service is written to the home; a copy
//     somebody changed there meanwhile is first moved aside under a name
//     that says so;
//   - a file moved or renamed at the service is moved in the home;
//   - a file deleted at the service is deleted in the home only while the
//     copy is still the one the bridge wrote; otherwise the copy stays and
//     the bridge lets go of it.
//
// Where files go both ways, the folder is then read and what somebody did in
// it is written to the service (files_outward.go). The outside service's
// side is always brought first, so that where both sides changed a file the
// service's version is at its path and the home's version beside it, under
// the name that says so, before anything is sent.
//
// Nothing is ever written outside the folder: every path is the folder and
// then names made safe (safeName).

// mirror is one person's files in one round.
type mirror struct {
	e      *Engine
	ctx    context.Context
	person string
	acc    *access
	dav    *DAV
	root   string // the address of the person's files, ending in a slash
	folder string // the folder the mirror is in, under root

	pairs map[string]*Pair    // what the mirror holds, by the item's id
	batch map[string]FileItem // what this round's reading says, by id
	held  map[string]string   // the home paths the pairs are at, to the id
	want  map[string]string   // where the round's items belong, by id
	taken map[string]string   // the paths that are spoken for, to the id
	state map[string]int
	made  map[string]bool // folders known to be there
	res   *result

	before int        // how many pairs the mirror held when the round began
	answer HeldAnswer // the person's answer to deletions held back
}

const (
	pending = iota
	busy
	done
	failed
	skipped
)

var (
	errEarlier  = errors.New("an earlier step for it failed")
	errTooLarge = errors.New("larger than the limit")
)

func (m *mirror) url(rel string) string { return fileURL(m.root, rel) }

func (m *mirror) fail(what string, id string, err error) {
	m.res.failed++
	m.e.Log.Warn(what, "person", m.person, "item", id, "error", err.Error())
}

// syncFiles brings a person's files.
func (e *Engine) syncFiles(ctx context.Context, person string, acc *access, dav *DAV, both bool, answer HeldAnswer) (*result, error) {
	folder := safeFolder(e.FilesFolder)
	if folder == "" {
		folder = safeFolder(e.Driver.FilesFolder())
	}
	root, err := dav.filesRoot(ctx)
	if err != nil {
		return nil, err
	}
	m := &mirror{
		e: e, ctx: ctx, person: person, acc: acc, dav: dav, root: root, folder: folder,
		pairs: map[string]*Pair{}, batch: map[string]FileItem{}, held: map[string]string{},
		want: map[string]string{}, taken: map[string]string{}, state: map[string]int{},
		made: map[string]bool{}, res: &result{}, answer: answer,
	}
	// Both ways, a folder that is gone from the home is not a wish to have
	// everything in it removed at the service: the mirror starts over, and
	// the folder is filled anew.
	anew := false
	if both {
		st, err := dav.stat(ctx, m.url(folder))
		if err != nil {
			return nil, fmt.Errorf("the folder for the files: %w", err)
		}
		anew = !st.Exists
	}
	if err := m.mkdirs(folder); err != nil {
		return nil, fmt.Errorf("the folder for the files: %w", err)
	}
	if anew {
		if err := m.forget(); err != nil {
			return nil, err
		}
	}
	cursor, err := e.Store.Cursor(ctx, person, Files, "")
	if err != nil {
		return nil, err
	}
	token, err := acc.token(ctx)
	if err != nil {
		return nil, err
	}
	listing, err := e.Driver.Files(ctx, token, cursor)
	if err != nil {
		return nil, err
	}
	stored, err := e.Store.Pairs(ctx, person, Files)
	if err != nil {
		return nil, err
	}
	m.before = len(stored)
	for i := range stored {
		p := stored[i]
		m.pairs[p.ID] = &p
		m.held[p.Href] = p.ID
	}
	for _, it := range listing.Items {
		m.batch[it.ID] = it
	}
	if listing.Full {
		for id := range m.pairs {
			if _, ok := m.batch[id]; !ok {
				m.batch[id] = FileItem{ID: id, Deleted: true}
			}
		}
	}
	m.spread()

	// Items the mirror already holds choose their names first, so that a
	// newcomer of the same name is the one that gets a mark, round after
	// round.
	ids := make([]string, 0, len(m.batch))
	for id := range m.batch {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		_, a := m.pairs[ids[i]]
		_, b := m.pairs[ids[j]]
		if a != b {
			return a
		}
		return ids[i] < ids[j]
	})
	for id, p := range m.pairs {
		if _, ok := m.batch[id]; !ok {
			m.taken[p.Href] = id
		}
	}
	for _, id := range ids {
		m.where(id, 0)
	}

	// Moves first, so that nothing is deleted from under what moved away;
	// then what is gone; then content.
	for _, id := range ids {
		if m.batch[id].Deleted {
			continue
		}
		if err := m.place(id); err != nil {
			m.fail("an item was not put in its place", id, err)
		}
	}
	for _, id := range ids {
		if m.batch[id].Deleted {
			m.drop(id)
		}
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return m.res, ctx.Err()
		}
		m.fetch(id)
	}
	if both {
		m.outward()
	}

	// The reading is done with only when all of it was brought: otherwise
	// the next round reads from the same place again, and what was brought
	// already is found unchanged.
	if m.res.failed == 0 {
		if err := e.Store.SetCursor(ctx, person, Files, "", listing.Cursor); err != nil {
			return m.res, err
		}
	}
	for _, p := range m.pairs {
		if !p.Folder {
			m.res.items++
		}
	}
	return m.res, nil
}

// forget drops what was kept about the person's files, so that the next
// reading of the drive is of all of it.
func (m *mirror) forget() error {
	stored, err := m.e.Store.Pairs(m.ctx, m.person, Files)
	if err != nil {
		return err
	}
	for _, p := range stored {
		if err := m.e.Store.Remove(m.ctx, p); err != nil {
			return err
		}
	}
	return m.e.Store.SetCursor(m.ctx, m.person, Files, "", "")
}

// spread marks what is inside a folder that is gone as gone too: a service
// that reports the folder does not always report what was in it. What the
// round's reading names itself is left as it says (it may have moved out).
func (m *mirror) spread() {
	for changed := true; changed; {
		changed = false
		for id, p := range m.pairs {
			if _, ok := m.batch[id]; ok || p.Parent == "" {
				continue
			}
			if parent, ok := m.batch[p.Parent]; ok && parent.Deleted {
				m.batch[id] = FileItem{ID: id, Deleted: true}
				changed = true
			}
		}
	}
}

// where is the path an item belongs at, and whether it has one: an item in
// a folder the bridge does not bring (or does not know) has none.
func (m *mirror) where(id string, depth int) (string, bool) {
	if w, ok := m.want[id]; ok {
		return w, w != ""
	}
	it, ok := m.batch[id]
	if !ok {
		if p := m.pairs[id]; p != nil && p.Folder {
			return p.Href, true
		}
		return "", false
	}
	if it.Deleted || depth > 200 {
		return "", false
	}
	parent := m.folder
	if it.Parent != "" {
		if parent, ok = m.where(it.Parent, depth+1); !ok {
			m.want[id] = ""
			return "", false
		}
		if parentItem, inBatch := m.batch[it.Parent]; inBatch && !parentItem.Folder {
			m.want[id] = ""
			return "", false
		}
	}
	name := safeName(it.Name)
	candidate := parent + "/" + name
	if owner := m.taken[candidate]; owner != "" && owner != id {
		candidate = parent + "/" + safeName(withSuffix(name, " ("+short(id, 6)+")"))
	}
	m.taken[candidate] = id
	m.want[id] = candidate
	return candidate, true
}

// place puts an item where it belongs: makes a new folder, and moves what
// the mirror holds elsewhere. A new file has no place yet; its content comes
// later.
func (m *mirror) place(id string) error {
	switch m.state[id] {
	case done, busy, skipped:
		return nil
	case failed:
		return errEarlier
	}
	m.state[id] = busy
	err := m.placeItem(m.batch[id])
	switch {
	case errors.Is(err, errSkip):
		m.state[id] = skipped
		return nil
	case err != nil:
		m.state[id] = failed
		return err
	}
	m.state[id] = done
	return nil
}

var errSkip = errors.New("not brought")

func (m *mirror) placeItem(it FileItem) error {
	dest, ok := m.where(it.ID, 0)
	if !ok {
		return errSkip
	}
	if it.Parent != "" {
		if _, ok := m.batch[it.Parent]; ok {
			if err := m.place(it.Parent); err != nil {
				return fmt.Errorf("its folder: %w", err)
			}
			if m.state[it.Parent] == skipped {
				return errSkip
			}
		}
	}
	p := m.pairs[it.ID]
	if p != nil && p.Folder != it.Folder {
		// A file where a folder was, or the other way round: not the item
		// the mirror holds. The copy stays and is let go of.
		if err := m.unpair(p); err != nil {
			return err
		}
		p = nil
	}
	if it.Folder {
		if p == nil {
			if err := m.free(dest, it.ID); err != nil {
				return err
			}
			if err := m.mkdirs(dest); err != nil {
				return err
			}
			p = &Pair{Person: m.person, Kind: Files, ID: it.ID, Href: dest, Folder: true, Name: it.Name, Parent: it.Parent}
			m.pairs[it.ID] = p
			m.held[dest] = it.ID
			return m.e.Store.Save(m.ctx, *p)
		}
		if p.Href != dest {
			err := m.relocate(p, dest)
			if errors.Is(err, errMissing) {
				// Somebody removed the folder at the home; it is made
				// again where it belongs now.
				if err = m.mkdirs(dest); err == nil {
					err = m.rehome(p, dest)
				}
			}
			if err != nil {
				return err
			}
		}
	} else {
		if p == nil {
			return nil
		}
		if p.Href != dest {
			err := m.relocate(p, dest)
			if errors.Is(err, errMissing) {
				// The copy is gone from the home: the file comes anew.
				return m.unpair(p)
			}
			if err != nil {
				return err
			}
		}
	}
	if p.Name != it.Name || p.Parent != it.Parent {
		p.Name, p.Parent = it.Name, it.Parent
		return m.e.Store.Save(m.ctx, *p)
	}
	return nil
}

// relocate moves what a pair holds to another path of the home.
func (m *mirror) relocate(p *Pair, dest string) error {
	if err := m.free(dest, p.ID); err != nil {
		return err
	}
	move := func() error { return m.dav.move(m.ctx, m.url(p.Href), m.url(dest)) }
	err := move()
	if errors.Is(err, errNoParent) {
		if err = m.mkdirs(path.Dir(dest)); err == nil {
			err = move()
		}
	}
	if errors.Is(err, errExists) {
		// Something the bridge did not put there has the name.
		if err = m.aside(dest); err == nil {
			err = move()
		}
	}
	if err != nil {
		return err
	}
	return m.rehome(p, dest)
}

// rehome records that what a pair holds is at another path now, and with a
// folder everything in it.
func (m *mirror) rehome(p *Pair, dest string) error {
	old := p.Href
	set := func(q *Pair, to string) error {
		if m.held[q.Href] == q.ID {
			delete(m.held, q.Href)
		}
		if m.taken[q.Href] == q.ID {
			if _, inBatch := m.batch[q.ID]; !inBatch {
				delete(m.taken, q.Href)
				m.taken[to] = q.ID
			}
		}
		q.Href = to
		m.held[to] = q.ID
		return m.e.Store.Save(m.ctx, *q)
	}
	if err := set(p, dest); err != nil {
		return err
	}
	if !p.Folder {
		return nil
	}
	for _, q := range m.pairs {
		if under(q.Href, old) {
			if err := set(q, dest+q.Href[len(old):]); err != nil {
				return err
			}
		}
	}
	return nil
}

// free makes sure no other item of the mirror is at a path: one that is
// about to leave anyway leaves now, and one that stays in the way (two items
// trading names) waits under a name of its own until its turn.
func (m *mirror) free(dest, id string) error {
	holder := m.held[dest]
	if holder == "" || holder == id {
		return nil
	}
	if it, ok := m.batch[holder]; ok && m.state[holder] == pending {
		if it.Deleted {
			m.drop(holder)
		} else {
			_ = m.place(holder)
		}
	}
	holder = m.held[dest]
	if holder == "" || holder == id {
		return nil
	}
	q := m.pairs[holder]
	waiting := path.Dir(dest) + "/" + safeName(withSuffix(path.Base(dest), " (moving "+short(holder, 6)+")"))
	err := m.dav.move(m.ctx, m.url(dest), m.url(waiting))
	if errors.Is(err, errMissing) {
		return m.unpair(q)
	}
	if err != nil {
		return err
	}
	return m.rehome(q, waiting)
}

// unpair lets go of a copy: the home keeps it, the mirror forgets it.
func (m *mirror) unpair(p *Pair) error {
	if m.held[p.Href] == p.ID {
		delete(m.held, p.Href)
	}
	delete(m.pairs, p.ID)
	return m.e.Store.Remove(m.ctx, *p)
}

// aside moves what is at a path out of the way, under a name that says it
// was changed here and when.
func (m *mirror) aside(dest string) error {
	day := m.e.now().UTC().Format("2006-01-02")
	dir, name := path.Dir(dest), path.Base(dest)
	for n := 1; n <= 20; n++ {
		mark := " (changed here " + day + ")"
		if n > 1 {
			mark = fmt.Sprintf(" (changed here %s, %d)", day, n)
		}
		kept := dir + "/" + safeName(withSuffix(name, mark))
		err := m.dav.move(m.ctx, m.url(dest), m.url(kept))
		switch {
		case err == nil:
			m.e.Log.Info("a copy changed at the home was set aside", "person", m.person, "as", kept)
			return nil
		case errors.Is(err, errMissing):
			return nil
		case errors.Is(err, errExists):
			continue
		}
		return err
	}
	return fmt.Errorf("no free name to set %s aside under", dest)
}

// mkdirs makes a folder and the folders it is in, under the mirror's own.
func (m *mirror) mkdirs(rel string) error {
	if rel == "" || rel == "." || m.made[rel] {
		return nil
	}
	err := m.dav.mkcol(m.ctx, m.url(rel)+"/")
	if errors.Is(err, errNoParent) {
		if err = m.mkdirs(path.Dir(rel)); err == nil {
			err = m.dav.mkcol(m.ctx, m.url(rel)+"/")
		}
	}
	if err == nil {
		m.made[rel] = true
	}
	return err
}

// drop takes away what is gone at the service: a file only while the home's
// copy is still the one the bridge wrote, a folder only once it is empty.
// Whatever stays, the mirror lets go of.
func (m *mirror) drop(id string) {
	if m.state[id] != pending {
		return
	}
	m.state[id] = done
	p := m.pairs[id]
	if p == nil {
		return
	}
	target := m.url(p.Href)
	if p.Folder {
		var inside []string
		for qid, q := range m.pairs {
			if under(q.Href, p.Href) && m.batch[qid].Deleted {
				inside = append(inside, qid)
			}
		}
		sort.Strings(inside)
		for _, qid := range inside {
			m.drop(qid)
		}
		n, err := m.dav.children(m.ctx, target+"/")
		switch {
		case errors.Is(err, errMissing):
		case err != nil:
			m.fail("a folder that is gone was not looked into", id, err)
			return
		case n == 0:
			if err := m.dav.remove(m.ctx, target+"/", ""); err != nil {
				m.fail("a folder that is gone was not removed", id, err)
				return
			}
		}
		delete(m.made, p.Href)
	} else {
		st, err := m.dav.stat(m.ctx, target)
		if err != nil {
			m.fail("a file that is gone was not looked at", id, err)
			return
		}
		if st.Exists && !st.Folder && p.ETag != "" && st.ETag == p.ETag {
			if err := m.dav.remove(m.ctx, target, p.ETag); err != nil && !errors.Is(err, ErrChanged) {
				m.fail("a file that is gone was not removed", id, err)
				return
			}
		}
	}
	if err := m.unpair(p); err != nil {
		m.fail("a pair was not dropped", id, err)
	}
}

// fetch brings a file's content where it is new or changed.
func (m *mirror) fetch(id string) {
	it := m.batch[id]
	if it.Deleted || it.Folder || m.state[id] != done {
		return
	}
	dest, ok := m.where(id, 0)
	if !ok {
		return
	}
	p := m.pairs[id]
	if p != nil && it.Stamp != "" && p.Stamp == it.Stamp {
		return
	}
	if it.Size > m.e.MaxFileBytes {
		m.res.tooLarge++
		return
	}
	target := m.url(dest)
	st, err := m.dav.stat(m.ctx, target)
	if err != nil {
		m.fail("the home's copy was not looked at", id, err)
		return
	}
	ifMatch, fresh := "", false
	switch {
	case !st.Exists:
		fresh = true
	case p != nil && !st.Folder && p.ETag != "" && st.ETag == p.ETag:
		ifMatch = p.ETag
	case p == nil && !st.Folder && it.Size > 0 && st.Size == it.Size:
		// A file of this name and length is there and the mirror knows
		// nothing of it: what a person who connects again finds. It is
		// taken for the copy rather than set aside and brought twice.
		m.keep(it, dest, st.ETag)
		return
	default:
		// Somebody changed the copy at the home, or put something there.
		if err := m.aside(dest); err != nil {
			m.fail("a changed copy was not set aside", id, err)
			return
		}
		fresh = true
	}
	etag, err := m.transfer(it, target, ifMatch, fresh)
	if errors.Is(err, errNoParent) {
		delete(m.made, path.Dir(dest))
		if err = m.mkdirs(path.Dir(dest)); err == nil {
			etag, err = m.transfer(it, target, ifMatch, fresh)
		}
	}
	switch {
	case errors.Is(err, errTooLarge):
		m.res.tooLarge++
		return
	case errors.Is(err, errUnavailable):
		m.res.unavailable++
		return
	case err != nil:
		m.fail("a file was not brought", id, err)
		return
	}
	if etag == "" {
		if st, err := m.dav.stat(m.ctx, target); err == nil {
			etag = st.ETag
		}
	}
	m.keep(it, dest, etag)
}

// keep records that the home's copy and the item agree.
func (m *mirror) keep(it FileItem, dest, etag string) {
	p := &Pair{Person: m.person, Kind: Files, ID: it.ID, Stamp: it.Stamp, Href: dest, ETag: etag, Name: it.Name, Parent: it.Parent, OneWay: it.Export != ""}
	m.pairs[it.ID] = p
	m.held[dest] = it.ID
	if err := m.e.Store.Save(m.ctx, *p); err != nil {
		m.fail("a pair was not kept", it.ID, err)
	}
}

// transfer streams a file from the outside service into the home: what is
// read from the one is what is written to the other, and no more of it is
// in memory at a time than a buffer. A file whose length the service names
// goes straight through. One whose length it does not name is held on disk
// first, so the home is told the length and never keeps a part of a file
// that turns out too large or breaks off.
func (m *mirror) transfer(it FileItem, target, ifMatch string, fresh bool) (string, error) {
	ctx, cancel := context.WithTimeout(m.ctx, transferTimeout)
	defer cancel()
	token, err := m.acc.token(ctx)
	if err != nil {
		return "", err
	}
	body, length, err := m.e.Driver.Download(ctx, token, it)
	if err != nil {
		return "", err
	}
	defer func() { _ = body.Close() }()
	if length > m.e.MaxFileBytes {
		return "", errTooLarge
	}
	var from io.Reader = body
	if length < 0 {
		held, n, err := hold(body, min(m.e.MaxFileBytes, maxHeldBytes))
		if err != nil {
			return "", err
		}
		defer func() { _ = held.Close() }()
		from, length = held, n
	}
	limited := &capped{r: from, left: m.e.MaxFileBytes}
	etag, err := m.dav.put(ctx, target, "application/octet-stream", limited, length, ifMatch, fresh)
	if limited.over {
		return "", errTooLarge
	}
	if limited.err != nil {
		return "", fmt.Errorf("the download broke off: %w", limited.err)
	}
	return etag, err
}

// maxHeldBytes is the most of a file of unknown length that is held on disk.
// A larger one is left out like one over the limit.
const maxHeldBytes = int64(256) << 20

// hold reads a body of unknown length into a file in the temporary
// directory and answers the file, at its start, with its length. The file
// has no name by then: closing it frees the space.
func hold(body io.Reader, limit int64) (*os.File, int64, error) {
	f, err := os.CreateTemp("", "home-bridge-*")
	if err != nil {
		return nil, 0, fmt.Errorf("no place to hold a file of unknown length: %w", err)
	}
	_ = os.Remove(f.Name())
	n, err := io.Copy(f, io.LimitReader(body, limit+1))
	if err == nil && n > limit {
		err = errTooLarge
	} else if err != nil {
		err = fmt.Errorf("the download broke off: %w", err)
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	return f, n, nil
}

// capped reads up to a limit and fails past it, and keeps the error a read
// broke off with.
type capped struct {
	r    io.Reader
	left int64
	over bool
	err  error
}

func (c *capped) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.left -= int64(n)
	if c.left < 0 {
		c.over = true
		return 0, errTooLarge
	}
	if err != nil && err != io.EOF {
		c.err = err
	}
	return n, err
}
