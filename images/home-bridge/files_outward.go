// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
)

// Files, from the home to the outside service: what a round does last where
// files go both ways. The folder of the mirror is read whole and held
// against the pairs:
//
//   - a file without a pair is new in the home and is made at the service,
//     in the folder its own folder is paired with; a folder without a pair
//     is made there first. The copy a conflict set aside is such a file, so
//     both versions of a file that changed on both sides end up on both
//     sides;
//   - a file whose version is another than its pair says was changed in the
//     home and replaces the service's, while that is still the version the
//     pair says;
//   - a file whose pair is at a path where nothing is, and whose version is
//     found at another path, was moved or renamed and is moved at the
//     service;
//   - a file or folder whose pair is left with nothing in the home was
//     removed there and goes to the service's trash: a file while it is
//     still the version the pair says, a folder once it is empty there.
//     Otherwise the service's side stays, and comes back into the home.
//     Where a round would send many of these, the brake holds them back
//     until the person says what becomes of them (brake.go).
//
// A copy of a document the service converts on the way is never sent, a
// file over the limit neither. Names the bridge would not write itself
// (hidden files, uploads under way) are left alone. After every write the
// pair holds both sides' new versions, so the next round finds nothing to
// do on either side.

// outward writes what changed in the mirror to the outside service.
func (m *mirror) outward() {
	home, err := m.walk()
	if err != nil {
		// Without the whole picture nothing is sent: a folder that could
		// not be read must not be taken for one that was emptied.
		m.fail("the home's folder was not read", m.folder, err)
		return
	}
	// The pairs left with nothing in the home, and of those the files by
	// the version they were at: a new file of that version is one of them,
	// moved.
	var gone []*Pair
	moved := map[string]*Pair{}
	twice := map[string]bool{}
	for _, p := range m.pairs {
		if _, there := home[p.Href]; there {
			continue
		}
		gone = append(gone, p)
		if !p.Folder && p.ETag != "" {
			if moved[p.ETag] != nil {
				twice[p.ETag] = true
			}
			moved[p.ETag] = p
		}
	}
	for etag := range twice {
		delete(moved, etag)
	}
	paths := make([]string, 0, len(home))
	for rel := range home {
		paths = append(paths, rel)
	}
	// A folder comes before what is in it.
	sort.Strings(paths)
	arrived := map[string]bool{}
	for _, rel := range paths {
		if m.ctx.Err() != nil {
			return
		}
		en := home[rel]
		p := m.pairs[m.held[rel]]
		switch {
		case p != nil && (p.Folder || en.Folder):
			// A folder the mirror knows, or a folder where a file was and
			// the other way round: the service's side says what that is.
		case p != nil:
			if m.unsettled(p) || p.ETag == "" || en.ETag == p.ETag {
				continue
			}
			if p.OneWay {
				m.res.converted++
				continue
			}
			m.send(p, rel, en)
		case en.Folder:
			m.newFolder(rel)
		default:
			if q := moved[en.ETag]; q != nil && en.ETag != "" && !m.unsettled(q) {
				delete(moved, en.ETag)
				arrived[q.ID] = true
				m.rename(q, rel)
				continue
			}
			m.send(nil, rel, en)
		}
	}
	// What is in a folder goes before the folder.
	sort.Slice(gone, func(i, j int) bool {
		a, b := strings.Count(gone[i].Href, "/"), strings.Count(gone[j].Href, "/")
		if a != b {
			return a > b
		}
		return gone[i].Href < gone[j].Href
	})
	// Of what is gone, the deletions that would be sent are the brake's to
	// decide on, all at once. The rest is not sent whatever it says.
	var leaving []*Pair
	sending := map[string]bool{}
	for _, p := range gone {
		if m.ctx.Err() != nil {
			return
		}
		if arrived[p.ID] || m.pairs[p.ID] != p {
			continue
		}
		if m.leaves(p, sending) {
			sending[p.ID] = true
			leaving = append(leaving, p)
			continue
		}
		m.trash(p)
	}
	keys := make([]string, 0, len(leaving))
	for _, p := range leaving {
		keys = append(keys, p.ID)
	}
	switch what, token := m.e.brake(m.ctx, m.person, Files, keys, m.before, m.answer, true); what {
	case holdThem:
		m.res.braked = &Held{Count: len(leaving), Token: token}
	case restoreThem:
		m.restore(leaving)
	default:
		for _, p := range leaving {
			if m.ctx.Err() != nil {
				return
			}
			m.trash(p)
		}
	}
}

// leaves reports whether a pair left with nothing in the home is one the
// round would move to the service's trash. sending are the pairs it said so
// of already: what is in a folder is asked before the folder, which leaves
// only once everything in it does.
func (m *mirror) leaves(p *Pair, sending map[string]bool) bool {
	if m.unsettled(p) || p.OneWay {
		return false
	}
	if p.Folder {
		for _, q := range m.pairs {
			if under(q.Href, p.Href) && !sending[q.ID] {
				return false
			}
		}
	}
	return true
}

// restore brings back into the home what was removed there: the person's
// answer to deletions the brake held. Nothing is taken away at the service.
//
// The mirror first lets go of every one of them and forgets how far the
// drive was read. Whatever happens from there on, none of them is taken for
// removed here again; and a file that does not come back now, or a round
// that is cut short, leaves a drive the next round reads whole, which brings
// what is missing as new.
func (m *mirror) restore(pairs []*Pair) {
	if err := m.e.Store.SetCursor(m.ctx, m.person, Files, "", ""); err != nil {
		// Nothing was let go of: the next round finds the same set, and the
		// same answer.
		m.fail("the files removed here were not brought back", m.folder, err)
		return
	}
	for _, p := range pairs {
		if err := m.unpair(p); err != nil {
			m.fail("a pair was not dropped", p.ID, err)
		}
	}
	// A folder comes before what is in it. No folder is taken for being
	// there: the ones removed are among those the round knew.
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].Href < pairs[j].Href })
	m.made = map[string]bool{}
	for _, p := range pairs {
		if err := m.ctx.Err(); err != nil {
			m.fail("the files removed here were not all brought back", p.ID, err)
			return
		}
		m.bringBack(p)
	}
}

// bringBack puts one item the mirror let go of back at its place in the
// home, from the service, and pairs it again. A file the service does not
// give out, or one over the limit, is counted as such and stays let go of.
func (m *mirror) bringBack(p *Pair) {
	if p.Folder {
		if err := m.mkdirs(p.Href); err != nil {
			m.fail("a folder removed here was not made again", p.ID, err)
			return
		}
		m.pairs[p.ID] = p
		m.held[p.Href] = p.ID
		if err := m.e.Store.Save(m.ctx, *p); err != nil {
			m.fail("a pair was not kept", p.ID, err)
		}
		return
	}
	it := FileItem{ID: p.ID, Name: p.Name, Parent: p.Parent, Stamp: p.Stamp, Size: -1}
	target := m.url(p.Href)
	etag, err := m.transfer(it, target, "", true)
	if errors.Is(err, errNoParent) {
		if err = m.mkdirs(path.Dir(p.Href)); err == nil {
			etag, err = m.transfer(it, target, "", true)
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
		m.fail("a file removed here was not brought back", p.ID, err)
		return
	}
	if etag == "" {
		if st, err := m.dav.stat(m.ctx, target); err == nil {
			etag = st.ETag
		}
	}
	m.keep(it, p.Href, etag)
}

// walk reads the mirror's folder at the home, all of it, by path.
func (m *mirror) walk() (map[string]listed, error) {
	out := map[string]listed{}
	var read func(dir string, depth int) error
	read = func(dir string, depth int) error {
		if depth > 200 {
			return fmt.Errorf("folders nested too deep at %s", dir)
		}
		entries, err := m.dav.list(m.ctx, m.url(dir)+"/")
		if err != nil {
			return err
		}
		for _, en := range entries {
			// A name the bridge would not write: a hidden file, an upload
			// under way. It is none of the mirror's.
			if safeName(en.Name) != en.Name {
				continue
			}
			rel := dir + "/" + en.Name
			out[rel] = en
			if en.Folder {
				if err := read(rel, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return out, read(m.folder, 0)
}

// unsettled reports whether the round's reading of the service has news of
// an item that did not reach the home: a download that failed, a file left
// out. Nothing is sent for it until the two agree again.
func (m *mirror) unsettled(p *Pair) bool {
	it, ok := m.batch[p.ID]
	if !ok {
		return false
	}
	return m.state[p.ID] == failed || it.Deleted || (!it.Folder && it.Stamp != p.Stamp)
}

// folderID is the folder of the service a path of the home belongs in: ""
// for the top of the drive; ok is false where that folder is not paired.
func (m *mirror) folderID(rel string) (string, bool) {
	dir := path.Dir(rel)
	if dir == m.folder {
		return "", true
	}
	p := m.pairs[m.held[dir]]
	if p == nil || !p.Folder {
		return "", false
	}
	return p.ID, true
}

// newFolder makes a folder of the home at the service.
func (m *mirror) newFolder(rel string) {
	parent, ok := m.folderID(rel)
	if !ok {
		return // its own folder was not made; that was counted
	}
	token, err := m.acc.token(m.ctx)
	if err != nil {
		m.fail("a folder was not made at the service", rel, err)
		return
	}
	it, err := m.e.Driver.CreateFolder(m.ctx, token, parent, path.Base(rel))
	if err == nil && it.ID == "" {
		err = errors.New("the service made a folder and named none")
	}
	if err != nil {
		m.fail("a folder was not made at the service", rel, err)
		return
	}
	p := &Pair{Person: m.person, Kind: Files, ID: it.ID, Href: rel, Folder: true, Name: it.Name, Parent: parent}
	m.pairs[it.ID] = p
	m.held[rel] = it.ID
	m.made[rel] = true
	if err := m.e.Store.Save(m.ctx, *p); err != nil {
		m.fail("a pair was not kept", it.ID, err)
	}
}

// send writes a file of the home to the service: as a new file (p is nil),
// or over the one it is paired with.
func (m *mirror) send(p *Pair, rel string, en listed) {
	if en.Size > m.e.MaxFileBytes {
		m.res.tooLarge++
		return
	}
	parent := ""
	if p == nil {
		var ok bool
		if parent, ok = m.folderID(rel); !ok {
			return
		}
	}
	it, etag, err := m.carry(p, parent, rel)
	switch {
	case errors.Is(err, errMissing):
		return // gone from the home in this moment; the next round sees it
	case errors.Is(err, errTooLarge):
		m.res.tooLarge++
		return
	case errors.Is(err, errOutsideChanged):
		// The service's version is newer than the pair says. The next
		// reading brings it, and sets this copy aside.
		m.e.Log.Info("a file changed on both sides; the service's version comes first", "person", m.person, "path", rel)
		return
	case errors.Is(err, errReadOnly):
		m.res.converted++
		return
	case err == nil && it.ID == "":
		err = errors.New("the service took a file and named none")
	}
	if err != nil {
		m.fail("a file was not written to the service", rel, err)
		return
	}
	if etag == "" {
		etag = en.ETag
	}
	if p == nil {
		p = &Pair{Person: m.person, Kind: Files, ID: it.ID, Href: rel, Name: it.Name, Parent: parent}
		if p.Name == "" {
			p.Name = path.Base(rel)
		}
		m.pairs[it.ID] = p
		m.held[rel] = it.ID
	}
	p.Stamp, p.ETag = it.Stamp, etag
	if err := m.e.Store.Save(m.ctx, *p); err != nil {
		m.fail("a pair was not kept", p.ID, err)
	}
}

// carry streams a file from the home to the service, and answers what the
// service made of it and the version of the home's copy that was sent. No
// more of the file is in memory at a time than a buffer; one whose length
// the home does not name is held on disk first.
func (m *mirror) carry(p *Pair, parent, rel string) (FileItem, string, error) {
	ctx, cancel := context.WithTimeout(m.ctx, transferTimeout)
	defer cancel()
	body, length, etag, err := m.dav.get(ctx, m.url(rel))
	if err != nil {
		return FileItem{}, "", err
	}
	defer func() { _ = body.Close() }()
	if length > m.e.MaxFileBytes {
		return FileItem{}, "", errTooLarge
	}
	var from io.Reader = body
	if length < 0 {
		held, n, err := hold(body, min(m.e.MaxFileBytes, maxHeldBytes))
		if err != nil {
			return FileItem{}, "", err
		}
		defer func() { _ = held.Close() }()
		from, length = held, n
	}
	token, err := m.acc.token(ctx)
	if err != nil {
		return FileItem{}, "", err
	}
	var it FileItem
	if p == nil {
		it, err = m.e.Driver.CreateFile(ctx, token, parent, path.Base(rel), from, length)
	} else {
		it, err = m.e.Driver.UpdateFile(ctx, token, FileItem{ID: p.ID, Name: p.Name, Parent: p.Parent, Stamp: p.Stamp, Size: -1}, from, length)
	}
	return it, etag, err
}

// rename tells the service that a file has another name or folder in the
// home now. The pair keeps the stamp it has: a move changes no content, and
// content that changed at the service meanwhile is still found changed.
func (m *mirror) rename(p *Pair, rel string) {
	if p.OneWay {
		// The copy of a converted document stays one way: the mirror
		// remembers where the copy is now, and the service is told nothing.
		m.res.converted++
		if err := m.rehome(p, rel); err != nil {
			m.fail("a pair was not kept", p.ID, err)
		}
		return
	}
	parent, ok := m.folderID(rel)
	if !ok {
		return
	}
	token, err := m.acc.token(m.ctx)
	if err == nil {
		var it FileItem
		it, err = m.e.Driver.MoveFile(m.ctx, token, FileItem{ID: p.ID, Name: p.Name, Parent: p.Parent, Stamp: p.Stamp, Size: -1}, parent, path.Base(rel))
		if err == nil {
			p.Name, p.Parent = it.Name, parent
			if p.Name == "" {
				p.Name = path.Base(rel)
			}
		}
	}
	if errors.Is(err, errOutsideChanged) {
		// Gone at the service: the next reading says so, and the file in
		// the home is then a new one.
		return
	}
	if err != nil {
		m.fail("a file was not moved at the service", rel, err)
		return
	}
	if err := m.rehome(p, rel); err != nil {
		m.fail("a pair was not kept", p.ID, err)
	}
}

// trash moves what was removed in the home to the service's trash. It is
// never deleted for good there.
func (m *mirror) trash(p *Pair) {
	if m.unsettled(p) {
		return
	}
	if p.OneWay {
		m.res.converted++
		return
	}
	back := func() {
		// The folder stays at the service, so it stays in the home.
		delete(m.made, p.Href)
		if err := m.mkdirs(p.Href); err != nil {
			m.fail("a folder was not made again", p.ID, err)
		}
	}
	if p.Folder {
		for _, q := range m.pairs {
			if under(q.Href, p.Href) {
				back()
				return
			}
		}
	}
	token, err := m.acc.token(m.ctx)
	if err == nil {
		err = m.e.Driver.TrashFile(m.ctx, token, FileItem{ID: p.ID, Name: p.Name, Parent: p.Parent, Stamp: p.Stamp, Folder: p.Folder, Size: -1})
	}
	switch {
	case errors.Is(err, errOutsideChanged):
		// Changed at the service meanwhile, or a folder with something in
		// it there: the service's side wins and comes back into the home.
		if p.Folder {
			back()
		}
		return
	case errors.Is(err, errReadOnly):
		m.res.converted++
		return
	case err != nil:
		m.fail("a file removed here was not moved to the service's trash", p.ID, err)
		return
	}
	if err := m.unpair(p); err != nil {
		m.fail("a pair was not dropped", p.ID, err)
	}
}
