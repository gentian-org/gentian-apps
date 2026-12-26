// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDriver is an outside service in memory.
type fakeDriver struct {
	mu          sync.Mutex
	scopes      map[Kind]bool // nil grants all
	listing     FileListing
	filesErr    error
	content     map[string]string
	unavailable map[string]bool
	broken      map[string]bool
	cursors     []string // the cursors Files was asked with
	downloads   []string
	calendars   []Calendar
	events      map[string]EventListing
	eventsErr   map[string]error
	contacts    ContactListing
	asked       map[string][]string // cursors Events/People were asked with
	write       map[Kind]bool       // the kinds the person granted writing for
	writes      []string            // what was written to the service, in order
	made        int                 // how many items the service made
}

func (d *fakeDriver) Name() string        { return "microsoft" }
func (d *fakeDriver) Label() string       { return "Microsoft 365" }
func (d *fakeDriver) Prefix() string      { return "m365" }
func (d *fakeDriver) FilesFolder() string { return "OneDrive" }
func (d *fakeDriver) Granted(kind Kind, _ []string) bool {
	return d.scopes == nil || d.scopes[kind]
}
func (d *fakeDriver) Files(_ context.Context, _, cursor string) (FileListing, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cursors = append(d.cursors, cursor)
	return d.listing, d.filesErr
}
func (d *fakeDriver) Download(_ context.Context, _ string, it FileItem) (io.ReadCloser, int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.downloads = append(d.downloads, it.ID)
	if d.unavailable[it.ID] {
		return nil, 0, errUnavailable
	}
	if d.broken[it.ID] {
		return nil, 0, errors.New("the service is out")
	}
	body := d.content[it.ID]
	length := int64(len(body))
	if it.Size < 0 {
		length = -1
	}
	return io.NopCloser(strings.NewReader(body)), length, nil
}
func (d *fakeDriver) Calendars(context.Context, string) ([]Calendar, error) { return d.calendars, nil }
func (d *fakeDriver) Events(_ context.Context, _ string, c Calendar, cursor string) (EventListing, error) {
	d.note("events:"+c.ID, cursor)
	return d.events[c.ID], d.eventsErr[c.ID]
}
func (d *fakeDriver) People(_ context.Context, _, cursor string) (ContactListing, error) {
	d.note("people", cursor)
	return d.contacts, nil
}
func (d *fakeDriver) note(what, cursor string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.asked == nil {
		d.asked = map[string][]string{}
	}
	d.asked[what] = append(d.asked[what], cursor)
}

// file is a file of the fake drive, with its content.
func (d *fakeDriver) file(id, name, parent, stamp, body string) FileItem {
	if d.content == nil {
		d.content = map[string]string{}
	}
	d.content[id] = body
	return FileItem{ID: id, Name: name, Parent: parent, Stamp: stamp, Size: int64(len(body))}
}

func folder(id, name, parent string) FileItem {
	return FileItem{ID: id, Name: name, Parent: parent, Folder: true, Size: -1}
}

func gone(id string) FileItem { return FileItem{ID: id, Deleted: true} }

type fakeLiaison struct {
	creds   map[string]Credential
	errs    map[string]error
	reports map[string][][]KindReport
	asked   map[string]int
}

func (l *fakeLiaison) Credential(_ context.Context, person string) (Credential, error) {
	if l.asked == nil {
		l.asked = map[string]int{}
	}
	l.asked[person]++
	if err := l.errs[person]; err != nil {
		return Credential{}, err
	}
	if c, ok := l.creds[person]; ok {
		return c, nil
	}
	return Credential{Token: "outside-" + person}, nil
}

func (l *fakeLiaison) Report(_ context.Context, person string, kinds []KindReport) error {
	if l.reports == nil {
		l.reports = map[string][][]KindReport{}
	}
	l.reports[person] = append(l.reports[person], kinds)
	return nil
}

// last is the newest report of a kind for a person.
func (l *fakeLiaison) last(t *testing.T, person string, kind Kind) KindReport {
	t.Helper()
	all := l.reports[person]
	if len(all) == 0 {
		t.Fatalf("no report for %s", person)
	}
	for _, r := range all[len(all)-1] {
		if r.Name == string(kind) {
			return r
		}
	}
	t.Fatalf("no report of %s for %s", kind, person)
	return KindReport{}
}

type fakeRegistrar struct {
	people   []string
	unlinked []string
}

func (r *fakeRegistrar) People(context.Context) ([]string, error) { return r.people, nil }
func (r *fakeRegistrar) Unlink(_ context.Context, person string) error {
	r.unlinked = append(r.unlinked, person)
	return nil
}

type fakeTokens struct{ refuse map[string]bool }

func (f *fakeTokens) For(_ context.Context, person, _ string) (string, error) {
	if f.refuse[person] {
		return "", ErrRefused
	}
	return "home-" + person, nil
}

type rig struct {
	engine    *Engine
	home      *fakeHome
	driver    *fakeDriver
	liaison   *fakeLiaison
	registrar *fakeRegistrar
	store     *Memory
}

// newRig is an engine for the given kinds with one person, ada, who has an
// account at the home.
func newRig(t *testing.T, on ...Kind) *rig {
	t.Helper()
	r := &rig{
		home:      newFakeHome(t, "ada"),
		driver:    &fakeDriver{},
		liaison:   &fakeLiaison{},
		registrar: &fakeRegistrar{people: []string{"ada"}},
		store:     &Memory{},
	}
	homes := map[Kind]Home{}
	for _, k := range on {
		homes[k] = Home{URL: r.home.root(), Scope: "home-nextcloud"}
	}
	r.engine = &Engine{
		Driver: r.driver, Homes: homes, MaxFileBytes: 1 << 20,
		Registrar: r.registrar, Liaison: r.liaison, Tokens: &fakeTokens{}, Store: r.store,
		Client: newHTTPClient(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: func() time.Time { return time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC) },
	}
	return r
}

func (r *rig) round(t *testing.T) {
	t.Helper()
	if err := r.engine.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) files(t *testing.T) []string {
	t.Helper()
	return r.home.tree("/dav/files/ada")
}

func want(t *testing.T, got, expected []string) {
	t.Helper()
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("got\n  %q\nwant\n  %q", got, expected)
	}
}

func TestFirstRoundMirrorsTheDrive(t *testing.T) {
	r := newRig(t, Files)
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{
		d.file("f2", "notes.txt", "d1", "s1", "deep"),
		folder("d1", "Work", ""),
		d.file("f1", "hello.txt", "", "s1", "hello"),
	}}
	r.round(t)
	want(t, r.files(t), []string{"OneDrive", "OneDrive/Work", "OneDrive/Work/notes.txt", "OneDrive/hello.txt"})
	if got, _ := r.home.file("ada", "OneDrive/Work/notes.txt"); got != "deep" {
		t.Fatalf("content %q", got)
	}
	rep := r.liaison.last(t, "ada", Files)
	if !rep.OK || rep.Items != 2 || rep.Detail != "" || rep.At == 0 {
		t.Fatalf("report %+v", rep)
	}
	if c, _ := r.store.Cursor(context.Background(), "ada", Files, ""); c != "c1" {
		t.Fatalf("cursor %q", c)
	}

	// A round with nothing new asks the home for nothing but its bearings.
	d.listing = FileListing{Cursor: "c2"}
	d.downloads = nil
	r.home.forget()
	r.round(t)
	if len(d.downloads) != 0 || r.home.count("PUT") != 0 || r.home.count("MOVE") != 0 || r.home.count("DELETE") != 0 {
		t.Fatalf("an idle round wrote: %v %v", d.downloads, r.home.requests)
	}
	if d.cursors[len(d.cursors)-1] != "c1" {
		t.Fatalf("the cursor was not handed back: %v", d.cursors)
	}
}

func TestChangedFileIsWrittenOverItsOwnCopy(t *testing.T) {
	r := newRig(t, Files)
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{d.file("f1", "a.txt", "", "s1", "one")}}
	r.round(t)
	d.listing = FileListing{Cursor: "c2", Items: []FileItem{d.file("f1", "a.txt", "", "s2", "two")}}
	r.round(t)
	want(t, r.files(t), []string{"OneDrive", "OneDrive/a.txt"})
	if got, _ := r.home.file("ada", "OneDrive/a.txt"); got != "two" {
		t.Fatalf("content %q", got)
	}
}

func TestCopyChangedAtTheHomeIsSetAsideBeforeOverwriting(t *testing.T) {
	r := newRig(t, Files)
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{d.file("f1", "report.docx", "", "s1", "one")}}
	r.round(t)
	r.home.write("ada", "OneDrive/report.docx", "mine")
	d.listing = FileListing{Cursor: "c2", Items: []FileItem{d.file("f1", "report.docx", "", "s2", "two")}}
	r.round(t)
	want(t, r.files(t), []string{"OneDrive", "OneDrive/report (changed here 2026-12-26).docx", "OneDrive/report.docx"})
	if got, _ := r.home.file("ada", "OneDrive/report (changed here 2026-12-26).docx"); got != "mine" {
		t.Fatalf("the changed copy holds %q", got)
	}
	if got, _ := r.home.file("ada", "OneDrive/report.docx"); got != "two" {
		t.Fatalf("the mirror holds %q", got)
	}
	// And once more on the same day: the second copy gets a name of its own.
	r.home.write("ada", "OneDrive/report.docx", "mine again")
	d.listing = FileListing{Cursor: "c3", Items: []FileItem{d.file("f1", "report.docx", "", "s3", "three")}}
	r.round(t)
	if got, _ := r.home.file("ada", "OneDrive/report (changed here 2026-12-26, 2).docx"); got != "mine again" {
		t.Fatalf("the second changed copy: %v", r.files(t))
	}
}

func TestRenameAndMoveAreMovesInTheHome(t *testing.T) {
	r := newRig(t, Files)
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{
		folder("d1", "Old", ""), d.file("f1", "a.txt", "d1", "s1", "one"), d.file("f2", "b.txt", "", "s1", "two"),
	}}
	r.round(t)
	d.downloads = nil
	// The folder is renamed (only it is reported), and b moves into it
	// under a new name.
	d.listing = FileListing{Cursor: "c2", Items: []FileItem{
		folder("d1", "New", ""), {ID: "f2", Name: "c.txt", Parent: "d1", Stamp: "s1", Size: 3},
	}}
	r.round(t)
	want(t, r.files(t), []string{"OneDrive", "OneDrive/New", "OneDrive/New/a.txt", "OneDrive/New/c.txt"})
	if len(d.downloads) != 0 {
		t.Fatalf("a move downloaded: %v", d.downloads)
	}
	// The file inside the renamed folder is still the mirror's: a later
	// deletion finds it at its new place.
	d.listing = FileListing{Cursor: "c3", Items: []FileItem{gone("f1")}}
	r.round(t)
	want(t, r.files(t), []string{"OneDrive", "OneDrive/New", "OneDrive/New/c.txt"})
}

func TestTwoFilesTradingNames(t *testing.T) {
	r := newRig(t, Files)
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{
		d.file("f1", "x.txt", "", "s1", "was x"), d.file("f2", "y.txt", "", "s1", "was y"),
	}}
	r.round(t)
	d.listing = FileListing{Cursor: "c2", Items: []FileItem{
		{ID: "f1", Name: "y.txt", Stamp: "s1", Size: 5}, {ID: "f2", Name: "x.txt", Stamp: "s1", Size: 5},
	}}
	r.round(t)
	want(t, r.files(t), []string{"OneDrive", "OneDrive/x.txt", "OneDrive/y.txt"})
	if got, _ := r.home.file("ada", "OneDrive/y.txt"); got != "was x" {
		t.Fatalf("y holds %q", got)
	}
	if got, _ := r.home.file("ada", "OneDrive/x.txt"); got != "was y" {
		t.Fatalf("x holds %q", got)
	}
	if rep := r.liaison.last(t, "ada", Files); !rep.OK {
		t.Fatalf("report %+v", rep)
	}
}

func TestDeletionOnlyTakesTheMirrorsOwnCopy(t *testing.T) {
	r := newRig(t, Files)
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{
		d.file("f1", "keep.txt", "", "s1", "one"), d.file("f2", "go.txt", "", "s1", "two"),
	}}
	r.round(t)
	r.home.write("ada", "OneDrive/keep.txt", "edited here")
	d.listing = FileListing{Cursor: "c2", Items: []FileItem{gone("f1"), gone("f2")}}
	r.round(t)
	want(t, r.files(t), []string{"OneDrive", "OneDrive/keep.txt"})
	if got, _ := r.home.file("ada", "OneDrive/keep.txt"); got != "edited here" {
		t.Fatalf("the changed copy holds %q", got)
	}
	pairs, _ := r.store.Pairs(context.Background(), "ada", Files)
	if len(pairs) != 0 {
		t.Fatalf("pairs left: %+v", pairs)
	}
	if rep := r.liaison.last(t, "ada", Files); !rep.OK || rep.Items != 0 {
		t.Fatalf("report %+v", rep)
	}
}

func TestFullListingDeletesByDifference(t *testing.T) {
	r := newRig(t, Files)
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{
		d.file("f1", "a.txt", "", "s1", "one"), d.file("f2", "b.txt", "", "s1", "two"),
	}}
	r.round(t)
	d.listing = FileListing{Full: true, Cursor: "c2", Items: []FileItem{d.file("f1", "a.txt", "", "s1", "one")}}
	r.round(t)
	want(t, r.files(t), []string{"OneDrive", "OneDrive/a.txt"})
}

func TestDeletedFolderKeepsWhatSomebodyPutInIt(t *testing.T) {
	r := newRig(t, Files)
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{
		folder("d1", "Trip", ""), folder("d2", "Empty", ""),
		d.file("f1", "plan.txt", "d1", "s1", "one"), d.file("f2", "out.txt", "d1", "s1", "two"),
	}}
	r.round(t)
	r.home.write("ada", "OneDrive/Trip/mine.txt", "my own")
	// Both folders go; only the folders are reported, and out.txt moved to
	// the top in the same breath.
	d.listing = FileListing{Cursor: "c2", Items: []FileItem{
		gone("d1"), gone("d2"), {ID: "f2", Name: "out.txt", Stamp: "s1", Size: 3},
	}}
	r.round(t)
	want(t, r.files(t), []string{"OneDrive", "OneDrive/Trip", "OneDrive/Trip/mine.txt", "OneDrive/out.txt"})
	if rep := r.liaison.last(t, "ada", Files); !rep.OK || rep.Items != 1 {
		t.Fatalf("report %+v", rep)
	}
}

func TestNamesAreMadeSafeAndStayInsideTheFolder(t *testing.T) {
	r := newRig(t, Files)
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{
		d.file("f1", "../../escape.txt", "", "s1", "a"),
		d.file("f2", "..", "", "s1", "b"),
		folder("d1", "..", ""),
		d.file("f3", "in/side.txt", "d1", "s1", "c"),
		d.file("f4", "same.txt", "", "s1", "d"),
		d.file("f5", "same.txt", "", "s1", "e"),
	}}
	r.round(t)
	got := r.files(t)
	for _, p := range got {
		if !strings.HasPrefix(p, "OneDrive") {
			t.Fatalf("written outside the folder: %q in %v", p, got)
		}
		for _, seg := range strings.Split(p, "/") {
			if seg == ".." || seg == "." || seg == "" {
				t.Fatalf("an unsafe segment in %q", p)
			}
		}
	}
	if len(got) != 7 {
		t.Fatalf("not everything was brought under a name of its own: %v", got)
	}
	if _, ok := r.home.file("ada", "OneDrive/same.txt"); !ok {
		t.Fatalf("same.txt is missing: %v", got)
	}
	if _, ok := r.home.file("ada", "OneDrive/same ("+short("f5", 6)+").txt"); !ok {
		t.Fatalf("the second same.txt has no name of its own: %v", got)
	}
	// The names hold: a second full reading moves nothing.
	r.home.forget()
	r.round(t)
	if r.home.count("MOVE") != 0 || r.home.count("PUT") != 0 {
		t.Fatalf("the names did not hold: %v", r.home.requests)
	}
}

func TestLargeAndUnavailableFilesAreLeftOutAndCounted(t *testing.T) {
	r := newRig(t, Files)
	r.engine.MaxFileBytes = 10
	d := r.driver
	big := d.file("f3", "unknown-size.bin", "", "s1", strings.Repeat("x", 50))
	big.Size = -1
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{
		d.file("f1", "small.txt", "", "s1", "tiny"),
		d.file("f2", "big.bin", "", "s1", strings.Repeat("x", 11)),
		big,
		d.file("f4", "virus.exe", "", "s1", "bad"),
	}}
	d.unavailable = map[string]bool{"f4": true}
	r.round(t)
	want(t, r.files(t), []string{"OneDrive", "OneDrive/small.txt"})
	rep := r.liaison.last(t, "ada", Files)
	if !rep.OK || rep.Items != 1 {
		t.Fatalf("report %+v", rep)
	}
	if rep.Detail != "2 files are larger than the limit and left out. 1 file is not given out by Microsoft 365." {
		t.Fatalf("detail %q", rep.Detail)
	}
	// Left out is not failed: the reading is done with.
	if c, _ := r.store.Cursor(context.Background(), "ada", Files, ""); c != "c1" {
		t.Fatalf("cursor %q", c)
	}
}

func TestFailedFileHoldsTheCursorAndIsTriedAgain(t *testing.T) {
	r := newRig(t, Files)
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{
		d.file("f1", "a.txt", "", "s1", "one"), d.file("f2", "b.txt", "", "s1", "two"),
	}}
	d.broken = map[string]bool{"f2": true}
	r.round(t)
	want(t, r.files(t), []string{"OneDrive", "OneDrive/a.txt"})
	rep := r.liaison.last(t, "ada", Files)
	if rep.OK || rep.Detail != "1 file was not brought over this round; the next one tries again." {
		t.Fatalf("report %+v", rep)
	}
	if c, _ := r.store.Cursor(context.Background(), "ada", Files, ""); c != "" {
		t.Fatalf("the cursor moved past a failure: %q", c)
	}
	d.broken = nil
	d.downloads = nil
	r.round(t)
	want(t, r.files(t), []string{"OneDrive", "OneDrive/a.txt", "OneDrive/b.txt"})
	want(t, d.downloads, []string{"f2"})
}

func TestNotConnectedUnlinksAndForgetsAndLeavesTheHome(t *testing.T) {
	r := newRig(t, Files)
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{d.file("f1", "a.txt", "", "s1", "one")}}
	r.round(t)
	r.liaison.errs = map[string]error{"ada": ErrNotConnected}
	r.round(t)
	want(t, r.registrar.unlinked, []string{"ada"})
	want(t, r.files(t), []string{"OneDrive", "OneDrive/a.txt"})
	pairs, _ := r.store.Pairs(context.Background(), "ada", Files)
	cursor, _ := r.store.Cursor(context.Background(), "ada", Files, "")
	if len(pairs) != 0 || cursor != "" {
		t.Fatalf("kept: %v %q", pairs, cursor)
	}
	if len(r.liaison.reports["ada"]) != 1 {
		t.Fatalf("a person who is not connected was reported")
	}

	// Connected again: the copy that is still there is taken for the
	// mirror's, not brought a second time.
	r.liaison.errs = nil
	d.downloads = nil
	r.round(t)
	want(t, r.files(t), []string{"OneDrive", "OneDrive/a.txt"})
	if len(d.downloads) != 0 {
		t.Fatalf("downloaded again: %v", d.downloads)
	}
}

func TestPersonWithoutAnAccountAtTheHomeIsToldAndOthersGoOn(t *testing.T) {
	r := newRig(t, Files, Calendars, Contacts)
	r.registrar.people = []string{"bob", "ada"}
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{d.file("f1", "a.txt", "", "s1", "one")}}
	r.round(t)
	for _, kind := range kinds {
		rep := r.liaison.last(t, "bob", kind)
		if rep.OK || rep.Detail != noHomeDetail {
			t.Fatalf("bob's %s: %+v", kind, rep)
		}
	}
	if rep := r.liaison.last(t, "ada", Files); !rep.OK || rep.Items != 1 {
		t.Fatalf("ada's files: %+v", rep)
	}
	// Bob signs in at the home: the next round brings his data.
	r.home.addAccount("bob")
	r.round(t)
	if rep := r.liaison.last(t, "bob", Files); !rep.OK || rep.Items != 1 {
		t.Fatalf("bob's files after signing in: %+v", rep)
	}
}

func TestKindWithoutItsScopeNeedsANewSignIn(t *testing.T) {
	r := newRig(t, Files, Contacts)
	r.driver.scopes = map[Kind]bool{Contacts: true}
	r.driver.listing = FileListing{Full: true, Cursor: "c1"}
	r.round(t)
	rep := r.liaison.last(t, "ada", Files)
	if rep.OK || rep.Detail != "Sign in to Microsoft 365 again and allow access to your files." {
		t.Fatalf("report %+v", rep)
	}
	if len(r.driver.cursors) != 0 {
		t.Fatalf("files were read without the scope")
	}
	if rep := r.liaison.last(t, "ada", Contacts); !rep.OK {
		t.Fatalf("contacts %+v", rep)
	}
	if len(r.liaison.reports["ada"][0]) != 2 {
		t.Fatalf("a kind that is off was reported: %+v", r.liaison.reports["ada"])
	}
}

func TestNoKindOnAsksNobody(t *testing.T) {
	r := newRig(t)
	r.registrar.people = nil
	r.round(t)
	if len(r.liaison.asked) != 0 {
		t.Fatalf("asked the liaison with nothing to do")
	}
}

func TestRealmRefusalIsReported(t *testing.T) {
	r := newRig(t, Files)
	r.engine.Tokens = &fakeTokens{refuse: map[string]bool{"ada": true}}
	r.round(t)
	rep := r.liaison.last(t, "ada", Files)
	if rep.OK || rep.Detail != "The workspace gave no access to your files." {
		t.Fatalf("report %+v", rep)
	}
}

func TestCredentialIsAskedAgainBeforeItRunsOut(t *testing.T) {
	r := newRig(t, Files)
	now := r.engine.now()
	r.liaison.creds = map[string]Credential{"ada": {Token: "t", Expires: now.Add(time.Minute)}}
	d := r.driver
	d.listing = FileListing{Full: true, Cursor: "c1", Items: []FileItem{d.file("f1", "a.txt", "", "s1", "one")}}
	r.round(t)
	if r.liaison.asked["ada"] < 3 {
		t.Fatalf("the credential was asked for %d times", r.liaison.asked["ada"])
	}
}

func TestCalendarsAreMirroredIntoCollectionsOfTheirOwn(t *testing.T) {
	r := newRig(t, Calendars)
	d := r.driver
	start := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)
	d.calendars = []Calendar{{ID: "cal-1", Name: "Work"}}
	d.events = map[string]EventListing{"cal-1": {Full: true, Cursor: "s1", Events: []Event{
		{ID: "e1", Stamp: "1", Summary: "Standup", Start: start, End: start.Add(time.Hour)},
		{ID: "e2", Stamp: "1", Summary: "Review", Start: start, End: start.Add(time.Hour)},
	}}}
	r.round(t)
	coll := "/dav/calendars/ada/m365-" + short("cal-1", 12)
	r.home.mu.Lock()
	node := r.home.nodes[coll]
	r.home.mu.Unlock()
	if node == nil || node.kind != "calendar" || node.title != "Work (Microsoft 365)" {
		t.Fatalf("the calendar: %+v", node)
	}
	if got := r.home.tree(coll); len(got) != 2 {
		t.Fatalf("events: %v", got)
	}
	r.home.mu.Lock()
	body := string(r.home.nodes[coll+"/"+short("e1", 32)+".ics"].data)
	r.home.mu.Unlock()
	if !strings.Contains(body, "UID:e1@microsoft.bridge\r\n") || !strings.Contains(body, "SUMMARY:Standup\r\n") {
		t.Fatalf("event body:\n%s", body)
	}
	if rep := r.liaison.last(t, "ada", Calendars); !rep.OK || rep.Items != 2 {
		t.Fatalf("report %+v", rep)
	}

	// e1 changes, e2 is gone (an incremental reading says so).
	d.events["cal-1"] = EventListing{Cursor: "s2", Events: []Event{
		{ID: "e1", Stamp: "2", Summary: "Standup, moved", Start: start, End: start.Add(time.Hour)},
		{ID: "e2", Deleted: true},
	}}
	r.round(t)
	want(t, r.home.tree(coll), []string{short("e1", 32) + ".ics"})
	r.home.mu.Lock()
	body = string(r.home.nodes[coll+"/"+short("e1", 32)+".ics"].data)
	r.home.mu.Unlock()
	if !strings.Contains(body, "SUMMARY:Standup\\, moved") {
		t.Fatalf("event body:\n%s", body)
	}
	want(t, d.asked["events:cal-1"], []string{"", "s1"})

	// An event somebody changed in the mirror is written over when it
	// changes at the service: the collection follows the service.
	r.home.mu.Lock()
	r.home.nodes[coll+"/"+short("e1", 32)+".ics"] = &homeNode{data: []byte("edited"), etag: "edited"}
	r.home.mu.Unlock()
	d.events["cal-1"] = EventListing{Cursor: "s3", Events: []Event{
		{ID: "e1", Stamp: "3", Summary: "Third", Start: start, End: start.Add(time.Hour)},
	}}
	r.round(t)
	r.home.mu.Lock()
	body = string(r.home.nodes[coll+"/"+short("e1", 32)+".ics"].data)
	r.home.mu.Unlock()
	if !strings.Contains(body, "SUMMARY:Third") {
		t.Fatalf("event body:\n%s", body)
	}

	// The calendar is gone at the service: its collection goes too.
	d.calendars = nil
	r.round(t)
	if r.home.has(coll) {
		t.Fatalf("the collection of a calendar that is gone is still there")
	}
	if c, _ := r.store.Cursor(context.Background(), "ada", Calendars, "m365-"+short("cal-1", 12)); c != "" {
		t.Fatalf("cursor %q", c)
	}
	// The person's own calendars were never touched.
	if !r.home.has("/dav/calendars/ada") {
		t.Fatal("the calendar home is gone")
	}
}

func TestCalendarRemovedAtTheHomeIsFilledAnew(t *testing.T) {
	r := newRig(t, Calendars)
	d := r.driver
	start := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)
	d.calendars = []Calendar{{ID: "cal-1", Name: "Work"}, {ID: "cal-2", Name: "Broken"}}
	d.events = map[string]EventListing{"cal-1": {Full: true, Cursor: "s1", Events: []Event{
		{ID: "e1", Stamp: "1", Summary: "Standup", Start: start, End: start.Add(time.Hour)},
	}}}
	d.eventsErr = map[string]error{"cal-2": errors.New("out")}
	r.round(t)
	rep := r.liaison.last(t, "ada", Calendars)
	if rep.OK || rep.Items != 1 {
		t.Fatalf("one calendar failing: %+v", rep)
	}
	coll := "/dav/calendars/ada/m365-" + short("cal-1", 12)
	r.home.mu.Lock()
	for p := range r.home.nodes {
		if p == coll || strings.HasPrefix(p, coll+"/") {
			delete(r.home.nodes, p)
		}
	}
	r.home.mu.Unlock()
	r.round(t)
	if got := r.home.tree(coll); len(got) != 1 {
		t.Fatalf("not filled anew: %v", got)
	}
	want(t, d.asked["events:cal-1"], []string{"", ""})
}

func TestContactsAreMirroredIntoOneAddressBook(t *testing.T) {
	r := newRig(t, Contacts)
	d := r.driver
	d.contacts = ContactListing{Full: true, Cursor: "t1", Contacts: []Contact{
		{ID: "c1", Stamp: "1", FullName: "Grace Hopper", Given: "Grace", Family: "Hopper"},
		{ID: "c2", Stamp: "1", FullName: "Alan Turing"},
	}}
	r.round(t)
	coll := "/dav/addressbooks/users/ada/m365-contacts"
	r.home.mu.Lock()
	node := r.home.nodes[coll]
	r.home.mu.Unlock()
	if node == nil || node.kind != "addressbook" || node.title != "Microsoft 365" {
		t.Fatalf("the address book: %+v", node)
	}
	if got := r.home.tree(coll); len(got) != 2 {
		t.Fatalf("cards: %v", got)
	}
	// A full reading without c2: it is gone.
	d.contacts = ContactListing{Full: true, Cursor: "t2", Contacts: []Contact{
		{ID: "c1", Stamp: "1", FullName: "Grace Hopper"},
	}}
	r.home.forget()
	r.round(t)
	want(t, r.home.tree(coll), []string{short("c1", 32) + ".vcf"})
	if r.home.count("PUT") != 0 {
		t.Fatalf("an unchanged contact was written again")
	}
	if rep := r.liaison.last(t, "ada", Contacts); !rep.OK || rep.Items != 1 {
		t.Fatalf("report %+v", rep)
	}
	want(t, d.asked["people"], []string{"", "t1"})
}
