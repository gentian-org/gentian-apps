// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"
	"time"
)

// The fake driver's writing side: what is written changes what the next
// reading lists, as it does at a service.

func (d *fakeDriver) GrantedWrite(kind Kind, _ []string) bool { return d.write[kind] }

func (d *fakeDriver) wrote(format string, args ...any) {
	d.writes = append(d.writes, fmt.Sprintf(format, args...))
}

func (d *fakeDriver) next(prefix string) (string, string) {
	d.made++
	return fmt.Sprintf("%s%d", prefix, d.made), fmt.Sprintf("w%d", d.made)
}

func (d *fakeDriver) find(id string) int {
	for i, it := range d.listing.Items {
		if it.ID == id {
			return i
		}
	}
	return -1
}

func (d *fakeDriver) CreateFolder(_ context.Context, _, parent, name string) (FileItem, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	id, _ := d.next("nd")
	it := FileItem{ID: id, Name: name, Parent: parent, Folder: true, Size: -1}
	d.listing.Items = append(d.listing.Items, it)
	d.wrote("mkdir %s/%s", parent, name)
	return it, nil
}

func (d *fakeDriver) CreateFile(_ context.Context, _, parent, name string, content io.Reader, size int64) (FileItem, error) {
	body, err := io.ReadAll(content)
	if err != nil {
		return FileItem{}, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if int64(len(body)) != size {
		return FileItem{}, fmt.Errorf("%d bytes came, %d were named", len(body), size)
	}
	id, stamp := d.next("nf")
	it := FileItem{ID: id, Name: name, Parent: parent, Stamp: stamp, Size: size}
	if d.content == nil {
		d.content = map[string]string{}
	}
	d.content[id] = string(body)
	d.listing.Items = append(d.listing.Items, it)
	d.wrote("create %s/%s", parent, name)
	return it, nil
}

func (d *fakeDriver) UpdateFile(_ context.Context, _ string, item FileItem, content io.Reader, _ int64) (FileItem, error) {
	body, err := io.ReadAll(content)
	if err != nil {
		return FileItem{}, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	i := d.find(item.ID)
	if i < 0 || d.listing.Items[i].Stamp != item.Stamp {
		return FileItem{}, errOutsideChanged
	}
	if d.listing.Items[i].Export != "" {
		return FileItem{}, errReadOnly
	}
	_, stamp := d.next("")
	d.listing.Items[i].Stamp, d.listing.Items[i].Size = stamp, int64(len(body))
	d.content[item.ID] = string(body)
	d.wrote("update %s", item.ID)
	return d.listing.Items[i], nil
}

func (d *fakeDriver) MoveFile(_ context.Context, _ string, item FileItem, parent, name string) (FileItem, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	i := d.find(item.ID)
	if i < 0 {
		return FileItem{}, errOutsideChanged
	}
	d.listing.Items[i].Parent, d.listing.Items[i].Name = parent, name
	d.wrote("move %s to %s/%s", item.ID, parent, name)
	return d.listing.Items[i], nil
}

func (d *fakeDriver) TrashFile(_ context.Context, _ string, item FileItem) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	i := d.find(item.ID)
	if i < 0 {
		return nil
	}
	if item.Folder {
		for _, it := range d.listing.Items {
			if it.Parent == item.ID {
				return errOutsideChanged
			}
		}
	} else if d.listing.Items[i].Stamp != item.Stamp {
		return errOutsideChanged
	}
	d.listing.Items = append(d.listing.Items[:i:i], d.listing.Items[i+1:]...)
	d.wrote("trash %s", item.ID)
	return nil
}

func (d *fakeDriver) CreateEvent(_ context.Context, _ string, cal Calendar, ev Event) (Event, error) {
	if ev.readOnly() {
		return Event{}, errReadOnly
	}
	ev.ID, ev.Stamp = d.next("ne")
	l := d.events[cal.ID]
	l.Events = append(l.Events[:len(l.Events):len(l.Events)], ev)
	d.events[cal.ID] = l
	d.wrote("event+ %s %s", cal.ID, ev.Summary)
	return ev, nil
}

func (d *fakeDriver) UpdateEvent(_ context.Context, _ string, cal Calendar, ev Event) (Event, error) {
	l := d.events[cal.ID]
	for i, now := range l.Events {
		if now.ID != ev.ID {
			continue
		}
		if now.Stamp != ev.Stamp {
			return Event{}, errOutsideChanged
		}
		if now.readOnly() || ev.readOnly() {
			return Event{}, errReadOnly
		}
		_, ev.Stamp = d.next("")
		events := append([]Event(nil), l.Events...)
		events[i] = ev
		l.Events = events
		d.events[cal.ID] = l
		d.wrote("event~ %s %s", ev.ID, ev.Summary)
		return ev, nil
	}
	return Event{}, errOutsideChanged
}

func (d *fakeDriver) DeleteEvent(_ context.Context, _ string, cal Calendar, ev Event) error {
	l := d.events[cal.ID]
	for i, now := range l.Events {
		if now.ID != ev.ID {
			continue
		}
		if now.Stamp != ev.Stamp {
			return errOutsideChanged
		}
		if now.readOnly() {
			return errReadOnly
		}
		l.Events = append(append([]Event(nil), l.Events[:i]...), l.Events[i+1:]...)
		d.events[cal.ID] = l
		d.wrote("event- %s", ev.ID)
	}
	return nil
}

func (d *fakeDriver) CreateContact(_ context.Context, _ string, c Contact) (Contact, error) {
	c.ID, c.Stamp = d.next("nc")
	d.contacts.Contacts = append(d.contacts.Contacts[:len(d.contacts.Contacts):len(d.contacts.Contacts)], c)
	d.wrote("contact+ %s", c.FullName)
	return c, nil
}

func (d *fakeDriver) UpdateContact(_ context.Context, _ string, c Contact) (Contact, error) {
	for i, now := range d.contacts.Contacts {
		if now.ID != c.ID {
			continue
		}
		if now.Stamp != c.Stamp {
			return Contact{}, errOutsideChanged
		}
		_, c.Stamp = d.next("")
		contacts := append([]Contact(nil), d.contacts.Contacts...)
		contacts[i] = c
		d.contacts.Contacts = contacts
		d.wrote("contact~ %s %s", c.ID, c.FullName)
		return c, nil
	}
	return Contact{}, errOutsideChanged
}

func (d *fakeDriver) DeleteContact(_ context.Context, _ string, c Contact) error {
	for i, now := range d.contacts.Contacts {
		if now.ID != c.ID {
			continue
		}
		if now.Stamp != c.Stamp {
			return errOutsideChanged
		}
		d.contacts.Contacts = append(append([]Contact(nil), d.contacts.Contacts[:i]...), d.contacts.Contacts[i+1:]...)
		d.wrote("contact- %s", c.ID)
	}
	return nil
}

// The home, as somebody using it.

func (h *fakeHome) mkdir(person, rel string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nodes["/dav/files/"+person+"/"+rel] = &homeNode{dir: true}
}

func (h *fakeHome) remove(path string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for q := range h.nodes {
		if q == path || strings.HasPrefix(q, path+"/") {
			delete(h.nodes, q)
		}
	}
}

func (h *fakeHome) rename(person, from, to string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nodes["/dav/files/"+person+"/"+to] = h.nodes["/dav/files/"+person+"/"+from]
	delete(h.nodes, "/dav/files/"+person+"/"+from)
}

// put is somebody writing an entry into a collection.
func (h *fakeHome) put(path, data string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nodes[path] = &homeNode{data: []byte(data), etag: h.next()}
}

func (h *fakeHome) body(path string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := h.nodes[path]; n != nil {
		return string(n.data)
	}
	return ""
}

// writesAtHome is how many requests that change something the home got.
func (h *fakeHome) writesAtHome() int {
	return h.count("PUT") + h.count("MOVE") + h.count("DELETE")
}

// bothRig is a rig whose kinds go both ways for ada.
func bothRig(t *testing.T, on ...Kind) *rig {
	t.Helper()
	r := newRig(t, on...)
	r.driver.write = map[Kind]bool{}
	for _, k := range on {
		r.driver.write[k] = true
	}
	r.liaison.creds = map[string]Credential{"ada": {Token: "outside-ada", Both: on}}
	return r
}

// idle runs a round and fails where it wrote anything, on either side.
func (r *rig) idle(t *testing.T) {
	t.Helper()
	before := len(r.driver.writes)
	downloads := len(r.driver.downloads)
	r.home.forget()
	r.round(t)
	if len(r.driver.writes) != before || len(r.driver.downloads) != downloads || r.home.writesAtHome() != 0 {
		t.Fatalf("a round with nothing to do wrote: %v, downloads %v, at the home %v", r.driver.writes[before:], r.driver.downloads[downloads:], r.home.requests)
	}
}

func sorted(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}

func TestFilesMadeChangedAndRemovedAtTheHomeGoOutward(t *testing.T) {
	r := bothRig(t, Files)
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{
		d.file("f1", "a.txt", "", "s1", "one"),
		folder("d1", "Work", ""),
		d.file("f2", "notes.txt", "d1", "s1", "deep"),
	}}
	r.round(t)
	if len(d.writes) != 0 {
		t.Fatalf("the first round wrote outward: %v", d.writes)
	}
	r.idle(t)

	r.home.write("ada", "OneDrive/new.txt", "made here")
	r.home.mkdir("ada", "OneDrive/Plans")
	r.home.write("ada", "OneDrive/Plans/p.txt", "a plan")
	r.home.write("ada", "OneDrive/a.txt", "one, edited here")
	r.home.write("ada", "OneDrive/.hidden", "not the mirror's")
	r.home.remove("/dav/files/ada/OneDrive/Work/notes.txt")
	r.round(t)
	want(t, sorted(d.writes), []string{"create /new.txt", "create nd1/p.txt", "mkdir /Plans", "trash f2", "update f1"})
	if d.content["f1"] != "one, edited here" || d.find("f2") >= 0 {
		t.Fatalf("the service after the round: %v %v", d.content, d.listing.Items)
	}
	// The home was not touched by sending.
	want(t, r.files(t), []string{"OneDrive", "OneDrive/.hidden", "OneDrive/Plans", "OneDrive/Plans/p.txt", "OneDrive/Work", "OneDrive/a.txt", "OneDrive/new.txt"})
	if rep := r.liaison.last(t, "ada", Files); !rep.OK || rep.Items != 3 || rep.Detail != "" {
		t.Fatalf("report %+v", rep)
	}
	// What the bridge wrote does not come back, and is not sent again.
	r.idle(t)
	r.idle(t)

	// An emptied folder goes to the trash once what was in it has.
	r.home.remove("/dav/files/ada/OneDrive/Plans")
	r.round(t)
	want(t, d.writes[len(d.writes)-2:], []string{"trash nf2", "trash nd1"})
	r.idle(t)
}

func TestFileRenamedAtTheHomeIsMovedAtTheService(t *testing.T) {
	r := bothRig(t, Files)
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{
		d.file("f1", "a.txt", "", "s1", "one"),
		folder("d1", "Work", ""),
	}}
	r.round(t)
	r.home.rename("ada", "OneDrive/a.txt", "OneDrive/Work/b.txt")
	r.round(t)
	want(t, d.writes, []string{"move f1 to d1/b.txt"})
	want(t, r.files(t), []string{"OneDrive", "OneDrive/Work", "OneDrive/Work/b.txt"})
	r.idle(t)
}

func TestFileChangedOnBothSidesIsKeptTwiceOnBothSides(t *testing.T) {
	r := bothRig(t, Files)
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{d.file("f1", "a.txt", "", "s1", "one")}}
	r.round(t)
	r.home.write("ada", "OneDrive/a.txt", "the home's")
	d.listing.Items[0] = d.file("f1", "a.txt", "", "s2", "the service's")
	r.round(t)
	aside := "a (changed here 2026-12-26).txt"
	want(t, r.files(t), []string{"OneDrive", "OneDrive/" + aside, "OneDrive/a.txt"})
	if got, _ := r.home.file("ada", "OneDrive/a.txt"); got != "the service's" {
		t.Fatalf("the path holds %q", got)
	}
	want(t, d.writes, []string{"create /" + aside})
	if d.content["f1"] != "the service's" || d.content["nf1"] != "the home's" {
		t.Fatalf("the service after the round: %v", d.content)
	}
	r.idle(t)
}

func TestFileRemovedAtTheHomeAndChangedAtTheServiceComesBack(t *testing.T) {
	r := bothRig(t, Files)
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{d.file("f1", "a.txt", "", "s1", "one")}}
	r.round(t)
	r.home.remove("/dav/files/ada/OneDrive/a.txt")
	d.listing.Items[0] = d.file("f1", "a.txt", "", "s2", "two")
	r.round(t)
	if got, _ := r.home.file("ada", "OneDrive/a.txt"); got != "two" {
		t.Fatalf("the service's version did not come back: %q", got)
	}
	if len(d.writes) != 0 || d.find("f1") < 0 {
		t.Fatalf("a file that changed at the service was taken away there: %v", d.writes)
	}
	r.idle(t)

	// The service's version moves on without the bridge having read it yet:
	// the driver finds the file at another version and takes nothing away.
	r.home.remove("/dav/files/ada/OneDrive/a.txt")
	d.listing.Items[0] = d.file("f1", "a.txt", "", "s3", "three")
	r.engine.Driver = &lateDriver{fakeDriver: d, reading: FileListing{Cursor: "c3"}}
	r.round(t)
	r.engine.Driver = d
	if len(d.writes) != 0 || d.find("f1") < 0 {
		t.Fatalf("a file at a version the bridge does not know was taken away: %v", d.writes)
	}
	r.round(t)
	if got, _ := r.home.file("ada", "OneDrive/a.txt"); got != "three" {
		t.Fatalf("the service's version did not come back: %q", got)
	}
}

// lateDriver reads the drive as it was a moment ago.
type lateDriver struct {
	*fakeDriver
	reading FileListing
}

func (l *lateDriver) Files(context.Context, string, string) (FileListing, error) {
	return l.reading, nil
}

func TestConvertedDocumentChangedAtTheHomeIsNotUploaded(t *testing.T) {
	r := bothRig(t, Files)
	d := r.driver
	doc := d.file("g1", "Report.docx", "", "m1", "converted")
	doc.Export, doc.Size = "application/docx", -1
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{doc}}
	r.round(t)
	r.home.write("ada", "OneDrive/Report.docx", "edited here")
	r.round(t)
	if len(d.writes) != 0 || d.content["g1"] != "converted" {
		t.Fatalf("a converted document was written back: %v", d.writes)
	}
	rep := r.liaison.last(t, "ada", Files)
	if !rep.OK || rep.Detail != "1 file was changed here and not written back: a document Microsoft 365 converts on the way stays one way." {
		t.Fatalf("report %+v", rep)
	}
	// The document changes at the service too: its new conversion takes the
	// path, and the copy changed here is set aside and goes out as a file of
	// its own. The document itself is never written.
	doc.Stamp = "m2"
	d.listing.Items[0] = doc
	d.content["g1"] = "converted again"
	r.round(t)
	want(t, d.writes, []string{"create /Report (changed here 2026-12-26).docx"})
	if d.content["g1"] != "converted again" || d.content["nf1"] != "edited here" {
		t.Fatalf("the service after the round: %v", d.content)
	}
	r.idle(t)
	// Renamed or removed in the home, the document stays as it is at the
	// service.
	r.home.rename("ada", "OneDrive/Report.docx", "OneDrive/Mine.docx")
	r.round(t)
	// The next reading that names the document puts its copy back where the
	// service has it.
	r.round(t)
	if _, ok := r.home.file("ada", "OneDrive/Report.docx"); !ok {
		t.Fatalf("the copy is not back at its place: %v", r.files(t))
	}
	r.idle(t)
	r.home.remove("/dav/files/ada/OneDrive/Report.docx")
	r.round(t)
	if len(d.writes) != 1 || d.find("g1") < 0 {
		t.Fatalf("a converted document was written back: %v", d.writes)
	}
	// It changes at the service: the mirror has it again, at its place.
	doc.Stamp = "m3"
	d.listing.Items[0] = doc
	r.round(t)
	want(t, r.files(t), []string{"OneDrive", "OneDrive/Report (changed here 2026-12-26).docx", "OneDrive/Report.docx"})
}

func TestFileOverTheLimitIsNotSentAndIsCounted(t *testing.T) {
	r := bothRig(t, Files)
	r.engine.MaxFileBytes = 8
	r.driver.listing = FileListing{Full: true, Cursor: "c1"}
	r.home.mkdir("ada", "OneDrive")
	r.home.write("ada", "OneDrive/big.bin", "nine byte")
	r.home.write("ada", "OneDrive/ok.bin", "eight by")
	r.round(t)
	want(t, r.driver.writes, []string{"create /ok.bin"})
	if rep := r.liaison.last(t, "ada", Files); !rep.OK || !strings.Contains(rep.Detail, "1 file is larger than the limit") {
		t.Fatalf("report %+v", rep)
	}
}

func TestBothWaysWithoutTheWriteScopeRunsOneWayAndSaysSo(t *testing.T) {
	r := bothRig(t, Files)
	d := r.driver
	d.write = nil
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{d.file("f1", "a.txt", "", "s1", "one")}}
	r.round(t)
	r.home.write("ada", "OneDrive/new.txt", "made here")
	r.home.remove("/dav/files/ada/OneDrive/a.txt")
	r.round(t)
	if len(d.writes) != 0 {
		t.Fatalf("written without the grant: %v", d.writes)
	}
	rep := r.liaison.last(t, "ada", Files)
	if !rep.OK || rep.Detail != "Sign in to Microsoft 365 again and allow changes to your files; until then, what you change here is not written back." {
		t.Fatalf("report %+v", rep)
	}
	// A kind the workspace did not set to go both ways says nothing.
	r.liaison.creds["ada"] = Credential{Token: "outside-ada"}
	d.write = map[Kind]bool{Files: true}
	r.round(t)
	if rep := r.liaison.last(t, "ada", Files); len(d.writes) != 0 || rep.Detail != "" {
		t.Fatalf("one way: %v %+v", d.writes, rep)
	}
}

func TestMirrorFolderRemovedAtTheHomeRemovesNothingAtTheService(t *testing.T) {
	r := bothRig(t, Files)
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{
		d.file("f1", "a.txt", "", "s1", "one"), folder("d1", "Work", ""), d.file("f2", "n.txt", "d1", "s1", "two"),
	}}
	r.round(t)
	r.home.remove("/dav/files/ada/OneDrive")
	r.round(t)
	if len(d.writes) != 0 {
		t.Fatalf("the service lost files with the folder: %v", d.writes)
	}
	want(t, r.files(t), []string{"OneDrive", "OneDrive/Work", "OneDrive/Work/n.txt", "OneDrive/a.txt"})
	if d.cursors[len(d.cursors)-1] != "" {
		t.Fatalf("the drive was not read anew: %v", d.cursors)
	}
	r.idle(t)
}

const homeEvent = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//A client//EN\r\nBEGIN:VEVENT\r\nUID:made-at-home\r\n" +
	"DTSTAMP:20261226T080000Z\r\nSUMMARY:%s\r\nDTSTART;TZID=Europe/Zurich:20270108T140000\r\nDTEND;TZID=Europe/Zurich:20270108T150000\r\n%s" +
	"END:VEVENT\r\nEND:VCALENDAR\r\n"

func TestEventsMadeChangedAndRemovedAtTheHomeGoOutward(t *testing.T) {
	r := bothRig(t, Calendars)
	d := r.driver
	start := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)
	d.calendars = []Calendar{{ID: "cal-1", Name: "Work"}}
	d.events = map[string]EventListing{"cal-1": {Full: true, Events: []Event{
		{ID: "e1", Stamp: "1", Summary: "Standup", Start: start, End: start.Add(time.Hour)},
		{ID: "e2", Stamp: "1", Summary: "Review", Start: start, End: start.Add(time.Hour)},
	}}}
	r.round(t)
	r.idle(t)
	coll := "/dav/calendars/ada/m365-" + short("cal-1", 12)
	e1, e2 := coll+"/"+short("e1", 32)+".ics", coll+"/"+short("e2", 32)+".ics"

	r.home.put(coll+"/mine.ics", fmt.Sprintf(homeEvent, "Dentist", ""))
	r.home.put(e1, strings.Replace(r.home.body(e1), "SUMMARY:Standup", "SUMMARY:Standup\\, later", 1))
	r.home.remove(e2)
	r.round(t)
	want(t, d.writes, []string{"event~ e1 Standup, later", "event+ cal-1 Dentist", "event- e2"})
	made := d.events["cal-1"].Events[1]
	if made.Summary != "Dentist" || !made.Start.Equal(time.Date(2027, 1, 8, 13, 0, 0, 0, time.UTC)) || made.Zone != "Europe/Zurich" {
		t.Fatalf("the event made at the service: %+v", made)
	}
	if rep := r.liaison.last(t, "ada", Calendars); !rep.OK || rep.Items != 2 || rep.Detail != "" {
		t.Fatalf("report %+v", rep)
	}
	r.idle(t)

	// The service changes the event the home made: it is written over the
	// home's entry, which keeps its name and its UID.
	l := d.events["cal-1"]
	l.Events[1].Summary, l.Events[1].Stamp = "Dentist, moved", "9"
	r.round(t)
	if body := r.home.body(coll + "/mine.ics"); !strings.Contains(body, "SUMMARY:Dentist\\, moved") || !strings.Contains(body, "UID:made-at-home\r\n") {
		t.Fatalf("the home's entry:\n%s", body)
	}
	want(t, r.home.tree(coll), sorted([]string{short("e1", 32) + ".ics", "mine.ics"}))
	r.idle(t)
}

func TestEventChangedOnBothSidesIsKeptTwice(t *testing.T) {
	r := bothRig(t, Calendars)
	d := r.driver
	start := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)
	d.calendars = []Calendar{{ID: "cal-1", Name: "Work"}}
	d.events = map[string]EventListing{"cal-1": {Full: true, Events: []Event{
		{ID: "e1", Stamp: "1", Summary: "Standup", Start: start, End: start.Add(time.Hour)},
	}}}
	r.round(t)
	coll := "/dav/calendars/ada/m365-" + short("cal-1", 12)
	e1 := coll + "/" + short("e1", 32) + ".ics"
	r.home.put(e1, strings.Replace(r.home.body(e1), "SUMMARY:Standup", "SUMMARY:The home's", 1))
	d.events["cal-1"] = EventListing{Full: true, Events: []Event{
		{ID: "e1", Stamp: "2", Summary: "The service's", Start: start, End: start.Add(time.Hour)},
	}}
	r.round(t)
	entries := r.home.tree(coll)
	if len(entries) != 2 {
		t.Fatalf("entries %v", entries)
	}
	if body := r.home.body(e1); !strings.Contains(body, "SUMMARY:The service's") {
		t.Fatalf("the paired entry:\n%s", body)
	}
	var copyName string
	for _, name := range entries {
		if strings.HasPrefix(name, "conflict-") {
			copyName = name
		}
	}
	kept := r.home.body(coll + "/" + copyName)
	if !strings.Contains(kept, "SUMMARY:The home's (conflicting copy)\r\n") || strings.Contains(kept, "UID:e1@microsoft.bridge") {
		t.Fatalf("the kept entry:\n%s", kept)
	}
	want(t, d.writes, []string{"event+ cal-1 The home's (conflicting copy)"})
	if len(d.events["cal-1"].Events) != 2 {
		t.Fatalf("the service's events: %+v", d.events["cal-1"].Events)
	}
	r.idle(t)
}

func TestEventsWithAttendeesAreNeverWrittenBack(t *testing.T) {
	r := bothRig(t, Calendars)
	d := r.driver
	start := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)
	d.calendars = []Calendar{{ID: "cal-1", Name: "Work"}}
	d.events = map[string]EventListing{"cal-1": {Full: true, Events: []Event{
		{ID: "e1", Stamp: "1", Summary: "With guests", Start: start, End: start.Add(time.Hour),
			Organizer: Attendee{Email: "ada@example.org"}, Attendees: []Attendee{{Email: "alan@example.org"}}},
		{ID: "e2", Stamp: "1", Summary: "Somebody else's", Start: start, End: start.Add(time.Hour), Shared: true},
		{ID: "e3", Stamp: "1", Summary: "Also with guests", Start: start, End: start.Add(time.Hour),
			Organizer: Attendee{Email: "ada@example.org"}, Attendees: []Attendee{{Email: "alan@example.org"}}},
	}}}
	r.round(t)
	coll := "/dav/calendars/ada/m365-" + short("cal-1", 12)
	e1, e2, e3 := coll+"/"+short("e1", 32)+".ics", coll+"/"+short("e2", 32)+".ics", coll+"/"+short("e3", 32)+".ics"
	r.home.put(e1, strings.Replace(r.home.body(e1), "SUMMARY:With guests", "SUMMARY:Edited", 1))
	r.home.put(e2, strings.Replace(r.home.body(e2), "SUMMARY:Somebody else's", "SUMMARY:Edited too", 1))
	r.home.remove(e3)
	r.home.put(coll+"/invite.ics", fmt.Sprintf(homeEvent, "Party", "ATTENDEE;CN=Alan:mailto:alan@example.org\r\n"))
	r.round(t)
	if len(d.writes) != 0 {
		t.Fatalf("events with attendees were written back: %v", d.writes)
	}
	rep := r.liaison.last(t, "ada", Calendars)
	if !rep.OK || rep.Detail != "4 events were changed here and not written back: an event with attendees stays read-only." {
		t.Fatalf("report %+v", rep)
	}
	// An event that got attendees in the home is not sent either.
	d.events["cal-1"] = EventListing{Full: true, Events: append(d.events["cal-1"].Events,
		Event{ID: "e4", Stamp: "1", Summary: "Alone", Start: start, End: start.Add(time.Hour)})}
	r.round(t)
	e4 := coll + "/" + short("e4", 32) + ".ics"
	r.home.put(e4, strings.Replace(r.home.body(e4), "END:VEVENT", "ATTENDEE:mailto:alan@example.org\r\nEND:VEVENT", 1))
	r.round(t)
	if len(d.writes) != 0 {
		t.Fatalf("an event that got attendees was written back: %v", d.writes)
	}
	if rep := r.liaison.last(t, "ada", Calendars); !strings.HasPrefix(rep.Detail, "5 events were changed here") {
		t.Fatalf("report %+v", rep)
	}
}

func TestContactsMadeChangedAndRemovedAtTheHomeGoOutward(t *testing.T) {
	r := bothRig(t, Contacts)
	d := r.driver
	d.contacts = ContactListing{Full: true, Contacts: []Contact{
		{ID: "c1", Stamp: "1", FullName: "Grace Hopper", Given: "Grace", Family: "Hopper"},
		{ID: "c2", Stamp: "1", FullName: "Alan Turing", Given: "Alan", Family: "Turing"},
		{ID: "c3", Stamp: "1", FullName: "Kurt", Given: "Kurt"},
	}}
	r.round(t)
	r.idle(t)
	coll := "/dav/addressbooks/users/ada/m365-contacts"
	c1, c2, c3 := coll+"/"+short("c1", 32)+".vcf", coll+"/"+short("c2", 32)+".vcf", coll+"/"+short("c3", 32)+".vcf"
	r.home.put(coll+"/own.vcf", "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:own\r\nFN:Emmy Noether\r\nN:Noether;Emmy;;;\r\nitem1.EMAIL;TYPE=INTERNET,WORK:emmy@example.org\r\nEND:VCARD\r\n")
	r.home.put(c1, strings.Replace(r.home.body(c1), "END:VCARD", "TEL;TYPE=CELL:+41 79 000 00 00\r\nEND:VCARD", 1))
	r.home.remove(c2)
	// Changed on both sides: kept twice.
	r.home.put(c3, strings.Replace(r.home.body(c3), "FN:Kurt", "FN:Kurt G.", 1))
	d.contacts.Contacts[2] = Contact{ID: "c3", Stamp: "2", FullName: "Kurt Gödel", Given: "Kurt", Family: "Gödel"}
	r.round(t)
	want(t, sorted(d.writes), []string{"contact+ Emmy Noether", "contact+ Kurt G. (conflicting copy)", "contact- c2", "contact~ c1 Grace Hopper"})
	var grace, emmy Contact
	for _, c := range d.contacts.Contacts {
		switch c.FullName {
		case "Grace Hopper":
			grace = c
		case "Emmy Noether":
			emmy = c
		}
	}
	if len(grace.Phones) != 1 || grace.Phones[0] != (Typed{Type: "cell", Value: "+41 79 000 00 00"}) || emmy.Emails[0] != (Typed{Type: "work", Value: "emmy@example.org"}) {
		t.Fatalf("the service's contacts: %+v", d.contacts.Contacts)
	}
	if body := r.home.body(c3); !strings.Contains(body, "FN:Kurt Gödel") {
		t.Fatalf("the paired card:\n%s", body)
	}
	if rep := r.liaison.last(t, "ada", Contacts); !rep.OK || rep.Items != 4 || rep.Detail != "" {
		t.Fatalf("report %+v", rep)
	}
	r.idle(t)
}

func TestEntryTheBridgeCannotReadIsNotSentAndIsCounted(t *testing.T) {
	r := bothRig(t, Contacts)
	r.driver.contacts = ContactListing{Full: true}
	r.round(t)
	r.home.put("/dav/addressbooks/users/ada/m365-contacts/odd.vcf", "not a card")
	r.round(t)
	rep := r.liaison.last(t, "ada", Contacts)
	if len(r.driver.writes) != 0 || !rep.OK || rep.Detail != "1 contact was changed here and not written back: Microsoft 365 does not take it in this form." {
		t.Fatalf("%v %+v", r.driver.writes, rep)
	}
}

func TestStoreKeepsWhatStaysOneWayAndTheHomesUID(t *testing.T) {
	ctx := context.Background()
	for name, s := range stores(t) {
		t.Run(name, func(t *testing.T) {
			doc := Pair{Person: "ada", Kind: Files, ID: "g1", Stamp: "m1", Href: "Google Drive/Report.docx", ETag: "e1", Name: "Report.docx", OneWay: true}
			event := Pair{Person: "ada", Kind: Calendars, Collection: "google-abc", ID: "e1", Stamp: "1", Href: "mine.ics", ETag: "e", Name: "made-at-home"}
			for _, p := range []Pair{doc, event} {
				if err := s.Save(ctx, p); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := s.Pairs(ctx, "ada", Files); err != nil || len(got) != 1 || got[0] != doc {
				t.Fatalf("%+v %v", got, err)
			}
			doc.OneWay = false
			_ = s.Save(ctx, doc)
			if got, _ := s.Pairs(ctx, "ada", Files); len(got) != 1 || got[0].OneWay {
				t.Fatalf("%+v", got)
			}
			if got, _ := s.Pairs(ctx, "ada", Calendars); len(got) != 1 || got[0] != event {
				t.Fatalf("%+v", got)
			}
			_ = s.Forget(ctx, "ada")
		})
	}
}
