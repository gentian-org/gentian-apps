// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// brakeRig is a rig whose kinds go both ways for ada, with the brake on: it
// takes hold above two deletions that are more than a quarter of the pairs.
func brakeRig(t *testing.T, on ...Kind) *rig {
	t.Helper()
	r := bothRig(t, on...)
	r.engine.BrakePercent, r.engine.BrakeMinItems = 25, 2
	return r
}

// answer is ada saying what becomes of the deletions held back for a kind.
func (r *rig) answer(kind Kind, token, answer string) {
	c := r.liaison.creds["ada"]
	c.Held = map[Kind]HeldAnswer{kind: {Token: token, Answer: answer}}
	r.liaison.creds["ada"] = c
}

// held is what the newest report of a kind says is held back.
func (r *rig) held(t *testing.T, kind Kind) Held {
	t.Helper()
	rep := r.liaison.last(t, "ada", kind)
	if rep.Held == nil {
		t.Fatalf("nothing is held: %+v", rep)
	}
	return *rep.Held
}

// holding is whether the bridge keeps that the brake holds for ada.
func (r *rig) holding(t *testing.T, kind Kind) bool {
	t.Helper()
	on, err := r.store.Holding(context.Background(), "ada", kind)
	if err != nil {
		t.Fatal(err)
	}
	return on
}

func (r *rig) pairs(t *testing.T, kind Kind) int {
	t.Helper()
	pairs, err := r.store.Pairs(context.Background(), "ada", kind)
	if err != nil {
		t.Fatal(err)
	}
	return len(pairs)
}

// drive fills the fake drive with eight files at the top and a folder with
// two more, and mirrors it: eleven pairs.
func (r *rig) drive(t *testing.T) {
	t.Helper()
	d := r.driver
	items := []FileItem{folder("d1", "Work", ""), d.file("w1", "w1.txt", "d1", "s1", "work one"), d.file("w2", "w2.txt", "d1", "s1", "work two")}
	for i := 1; i <= 8; i++ {
		items = append(items, d.file(fmt.Sprintf("f%d", i), fmt.Sprintf("%d.txt", i), "", "s1", fmt.Sprintf("file %d", i)))
	}
	d.listing = FileListing{Full: true, Cursor: "c1", Items: items}
	r.round(t)
	r.idle(t)
}

func (r *rig) removeFiles(names ...string) {
	for _, name := range names {
		r.home.remove("/dav/files/ada/OneDrive/" + name)
	}
}

func TestManyDeletionsAreHeldAndReportedWithACountAndAToken(t *testing.T) {
	r := brakeRig(t, Files)
	r.drive(t)
	r.removeFiles("1.txt", "2.txt", "3.txt", "4.txt")
	r.round(t)
	if len(r.driver.writes) != 0 {
		t.Fatalf("held deletions were sent: %v", r.driver.writes)
	}
	rep := r.liaison.last(t, "ada", Files)
	if !rep.OK || rep.Items != 10 || rep.Detail != "4 deletions are held back: confirm them under Connections, or bring the items back." {
		t.Fatalf("report %+v", rep)
	}
	if h := r.held(t, Files); h.Count != 4 || h.Token != heldToken("ada", Files, []string{"f1", "f2", "f3", "f4"}) || len(h.Token) != 64 {
		t.Fatalf("held %+v", h)
	}
	// The deletions stay as they are on both sides, and the pairs are kept.
	if _, there := r.home.file("ada", "OneDrive/1.txt"); there || r.driver.find("f1") < 0 || r.pairs(t, Files) != 11 {
		t.Fatalf("a held deletion did not stay pending: %v", r.files(t))
	}
}

func TestHeldTokenIsStableAcrossRoundsAndChangesWithTheSet(t *testing.T) {
	r := brakeRig(t, Files)
	r.drive(t)
	r.removeFiles("1.txt", "2.txt", "3.txt", "4.txt")
	r.round(t)
	first := r.held(t, Files)
	// A round that finds the same set says the same, and writes nothing.
	r.idle(t)
	r.idle(t)
	if again := r.held(t, Files); again != first {
		t.Fatalf("the same set is %+v, then %+v", first, again)
	}
	r.removeFiles("5.txt")
	r.round(t)
	if more := r.held(t, Files); more.Count != 5 || more.Token == first.Token {
		t.Fatalf("another set is %+v, after %+v", more, first)
	}
	// The order the ids come in is none of the token's.
	if heldToken("ada", Files, []string{"b", "a"}) != heldToken("ada", Files, []string{"a", "b"}) ||
		heldToken("ada", Files, []string{"a"}) == heldToken("alan", Files, []string{"a"}) ||
		heldToken("ada", Files, []string{"a"}) == heldToken("ada", Contacts, []string{"a"}) {
		t.Fatal("the token does not name the set, the person and the kind")
	}
}

func TestReleaseSendsHeldDeletionsToTheTrash(t *testing.T) {
	r := brakeRig(t, Files)
	r.drive(t)
	r.removeFiles("1.txt", "2.txt", "3.txt", "Work")
	r.round(t)
	h := r.held(t, Files)
	if h.Count != 6 {
		t.Fatalf("held %+v", h)
	}
	r.answer(Files, h.Token, "release")
	r.round(t)
	// What is in the folder goes before the folder.
	want(t, r.driver.writes, []string{"trash w1", "trash w2", "trash f1", "trash f2", "trash f3", "trash d1"})
	if r.holding(t, Files) {
		t.Fatal("the brake still holds after the release")
	}
	if rep := r.liaison.last(t, "ada", Files); !rep.OK || rep.Held != nil || rep.Detail != "" || rep.Items != 5 {
		t.Fatalf("report %+v", rep)
	}
	r.idle(t)
}

func TestRestoreBringsHeldDeletionsBackAndSendsNothing(t *testing.T) {
	r := brakeRig(t, Files)
	r.drive(t)
	before := r.files(t)
	r.removeFiles("1.txt", "2.txt", "3.txt", "Work")
	r.round(t)
	if !r.holding(t, Files) {
		t.Fatal("the brake holds and it is not kept")
	}
	r.answer(Files, r.held(t, Files).Token, "restore")
	r.round(t)
	if len(r.driver.writes) != 0 || r.holding(t, Files) {
		t.Fatalf("a restore wrote to the service, or the brake still holds: %v", r.driver.writes)
	}
	want(t, r.files(t), before)
	for rel, body := range map[string]string{"OneDrive/1.txt": "file 1", "OneDrive/Work/w2.txt": "work two"} {
		if got, _ := r.home.file("ada", rel); got != body {
			t.Fatalf("%s holds %q", rel, got)
		}
	}
	if rep := r.liaison.last(t, "ada", Files); !rep.OK || rep.Held != nil || rep.Detail != "" || rep.Items != 10 {
		t.Fatalf("report %+v", rep)
	}
	if r.pairs(t, Files) != 11 {
		t.Fatalf("%d pairs after the restore", r.pairs(t, Files))
	}
	// The two sides agree again: nothing is brought twice, nothing is sent.
	r.idle(t)
	// What comes back is the mirror's as before: removed again, it goes out.
	r.removeFiles("1.txt")
	r.round(t)
	want(t, r.driver.writes, []string{"trash f1"})
}

func TestFileThatDoesNotComeBackIsNeverTakenAwayAndComesWithTheNextRound(t *testing.T) {
	r := brakeRig(t, Files)
	r.drive(t)
	r.removeFiles("1.txt", "2.txt", "3.txt", "4.txt")
	r.round(t)
	r.answer(Files, r.held(t, Files).Token, "restore")
	r.driver.broken = map[string]bool{"f2": true}
	r.round(t)
	rep := r.liaison.last(t, "ada", Files)
	if rep.OK || rep.Held != nil || rep.Detail != "1 file was not brought over this round; the next one tries again." {
		t.Fatalf("report %+v", rep)
	}
	if _, there := r.home.file("ada", "OneDrive/2.txt"); there {
		t.Fatal("a file whose download broke is there")
	}
	if got, _ := r.home.file("ada", "OneDrive/1.txt"); got != "file 1" {
		t.Fatalf("the others did not come back: %v", r.files(t))
	}
	// One file is left removed here, far under the brake: it is not sent.
	// The next round reads the drive whole and brings it.
	r.driver.broken = nil
	r.round(t)
	if got, _ := r.home.file("ada", "OneDrive/2.txt"); got != "file 2" {
		t.Fatalf("the file did not come with the next round: %v", r.files(t))
	}
	if len(r.driver.writes) != 0 || r.driver.cursors[len(r.driver.cursors)-1] != "" {
		t.Fatalf("writes %v, cursors %v", r.driver.writes, r.driver.cursors)
	}
	if rep := r.liaison.last(t, "ada", Files); !rep.OK || rep.Detail != "" {
		t.Fatalf("report %+v", rep)
	}
	r.idle(t)
}

func TestStaleTokenKeepsHolding(t *testing.T) {
	r := brakeRig(t, Files)
	r.drive(t)
	r.removeFiles("1.txt", "2.txt", "3.txt", "4.txt")
	r.round(t)
	seen := r.held(t, Files)
	// The set changes after the person looked: their answer is for another.
	r.removeFiles("5.txt")
	for _, answer := range []string{"release", "restore"} {
		r.answer(Files, seen.Token, answer)
		r.round(t)
		if len(r.driver.writes) != 0 || r.home.has("/dav/files/ada/OneDrive/1.txt") {
			t.Fatalf("an answer for another set was followed (%s): %v", answer, r.driver.writes)
		}
		if h := r.held(t, Files); h.Count != 5 || h.Token == seen.Token {
			t.Fatalf("held %+v", h)
		}
	}
	// An answer that is neither of the two is none.
	r.answer(Files, r.held(t, Files).Token, "delete")
	r.round(t)
	if len(r.driver.writes) != 0 || r.held(t, Files).Count != 5 {
		t.Fatalf("an unknown answer was followed: %v", r.driver.writes)
	}
}

func TestFewDeletionsPassWithoutAnAnswer(t *testing.T) {
	r := brakeRig(t, Files)
	r.drive(t)
	// Not more than the least the brake looks at.
	r.removeFiles("1.txt", "2.txt")
	r.round(t)
	want(t, r.driver.writes, []string{"trash f1", "trash f2"})
	if rep := r.liaison.last(t, "ada", Files); !rep.OK || rep.Held != nil || rep.Detail != "" {
		t.Fatalf("report %+v", rep)
	}
	// More than that, and not more than the share: four of nine pairs, with
	// the brake at half.
	r.engine.BrakePercent = 50
	r.removeFiles("3.txt", "4.txt", "5.txt", "6.txt")
	r.round(t)
	want(t, r.driver.writes[2:], []string{"trash f3", "trash f4", "trash f5", "trash f6"})
	// One more than the share is held: three of five.
	r.removeFiles("7.txt", "8.txt", "Work/w1.txt")
	r.round(t)
	if len(r.driver.writes) != 6 || r.held(t, Files).Count != 3 {
		t.Fatalf("writes %v", r.driver.writes)
	}
}

func TestBrakeAtZeroPercentIsSwitchedOff(t *testing.T) {
	r := brakeRig(t, Files)
	r.engine.BrakePercent = 0
	r.drive(t)
	r.removeFiles("1.txt", "2.txt", "3.txt", "4.txt", "5.txt", "6.txt", "7.txt", "8.txt", "Work")
	r.round(t)
	if len(r.driver.writes) != 11 || len(r.driver.listing.Items) != 0 {
		t.Fatalf("writes %v", r.driver.writes)
	}
	if rep := r.liaison.last(t, "ada", Files); !rep.OK || rep.Held != nil || rep.Detail != "" {
		t.Fatalf("report %+v", rep)
	}
}

func TestOtherChangesOfAHeldRoundStillGoThrough(t *testing.T) {
	r := brakeRig(t, Files)
	r.drive(t)
	d := r.driver
	r.removeFiles("1.txt", "2.txt", "3.txt", "4.txt", "8.txt")
	r.home.write("ada", "OneDrive/new.txt", "made here")
	r.home.write("ada", "OneDrive/5.txt", "file 5, edited here")
	r.home.rename("ada", "OneDrive/6.txt", "OneDrive/Work/six.txt")
	// And at the service: a new file, a changed one, and one of the removed
	// files changed, which so comes back and is not among the deletions.
	d.listing.Items = append(d.listing.Items, d.file("f9", "9.txt", "", "s1", "file 9"))
	for i, it := range d.listing.Items {
		switch it.ID {
		case "f7":
			d.listing.Items[i] = d.file("f7", "7.txt", "", "s2", "file 7, edited there")
		case "f4":
			d.listing.Items[i] = d.file("f4", "4.txt", "", "s2", "file 4, edited there")
		}
	}
	r.round(t)
	want(t, sorted(d.writes), []string{"create /new.txt", "move f6 to d1/six.txt", "update f5"})
	if d.content["f5"] != "file 5, edited here" {
		t.Fatalf("the service's f5: %q", d.content["f5"])
	}
	for rel, body := range map[string]string{"OneDrive/9.txt": "file 9", "OneDrive/7.txt": "file 7, edited there", "OneDrive/4.txt": "file 4, edited there"} {
		if got, _ := r.home.file("ada", rel); got != body {
			t.Fatalf("%s holds %q", rel, got)
		}
	}
	rep := r.liaison.last(t, "ada", Files)
	if !rep.OK || rep.Held == nil || rep.Held.Count != 4 || rep.Held.Token != heldToken("ada", Files, []string{"f1", "f2", "f3", "f8"}) {
		t.Fatalf("report %+v", rep)
	}
	r.idle(t)
}

func TestOneWayHoldsNothingAndReportsNothingHeld(t *testing.T) {
	r := brakeRig(t, Files)
	r.liaison.creds["ada"] = Credential{Token: "outside-ada"}
	r.drive(t)
	r.removeFiles("1.txt", "2.txt", "3.txt", "4.txt")
	r.round(t)
	if rep := r.liaison.last(t, "ada", Files); len(r.driver.writes) != 0 || !rep.OK || rep.Held != nil || rep.Detail != "" {
		t.Fatalf("one way: %v %+v", r.driver.writes, rep)
	}
}

// twoCalendars mirrors two calendars of three events each, and answers the
// addresses of their collections.
func (r *rig) twoCalendars(t *testing.T) (string, string) {
	t.Helper()
	d := r.driver
	start := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)
	d.calendars = []Calendar{{ID: "cal-1", Name: "Work"}, {ID: "cal-2", Name: "Private"}}
	d.events = map[string]EventListing{}
	for _, cal := range []string{"a", "b"} {
		var events []Event
		for i := 1; i <= 3; i++ {
			events = append(events, Event{ID: fmt.Sprintf("%s%d", cal, i), Stamp: "1", Summary: fmt.Sprintf("Event %s%d", cal, i), Start: start, End: start.Add(time.Hour)})
		}
		d.events[map[string]string{"a": "cal-1", "b": "cal-2"}[cal]] = EventListing{Full: true, Events: events}
	}
	r.round(t)
	r.idle(t)
	return "/dav/calendars/ada/m365-" + short("cal-1", 12), "/dav/calendars/ada/m365-" + short("cal-2", 12)
}

func ics(id string) string { return "/" + short(id, 32) + ".ics" }

func TestManyEventsRemovedAcrossCalendarsAreHeldThenReleased(t *testing.T) {
	r := brakeRig(t, Calendars)
	one, two := r.twoCalendars(t)
	d := r.driver
	// Two in each calendar: few in either, many of the person's events.
	for _, p := range []string{one + ics("a1"), one + ics("a2"), two + ics("b1"), two + ics("b2")} {
		r.home.remove(p)
	}
	r.home.put(one+"/mine.ics", fmt.Sprintf(homeEvent, "Dentist", ""))
	r.round(t)
	// What was made in the home goes out; what was removed waits.
	want(t, d.writes, []string{"event+ cal-1 Dentist"})
	rep := r.liaison.last(t, "ada", Calendars)
	if !rep.OK || rep.Items != 7 || rep.Detail != "4 deletions are held back: confirm them under Connections, or bring the items back." {
		t.Fatalf("report %+v", rep)
	}
	h := r.held(t, Calendars)
	if h.Count != 4 {
		t.Fatalf("held %+v", h)
	}
	r.idle(t)
	if again := r.held(t, Calendars); again != h {
		t.Fatalf("the same set is %+v, then %+v", h, again)
	}
	r.answer(Calendars, h.Token, "release")
	r.round(t)
	want(t, d.writes[1:], []string{"event- a1", "event- a2", "event- b1", "event- b2"})
	if rep := r.liaison.last(t, "ada", Calendars); !rep.OK || rep.Held != nil || rep.Detail != "" || rep.Items != 3 {
		t.Fatalf("report %+v", rep)
	}
	r.idle(t)
}

func TestRestoreBringsEventsBackAndSendsNothing(t *testing.T) {
	r := brakeRig(t, Calendars)
	one, two := r.twoCalendars(t)
	d := r.driver
	// An event the home made, which the service has since: it comes back
	// under the name and the UID it had.
	r.home.put(one+"/mine.ics", fmt.Sprintf(homeEvent, "Dentist", ""))
	r.round(t)
	r.idle(t)
	before := len(d.writes)
	removed := []string{one + ics("a1"), one + "/mine.ics", two + ics("b1"), two + ics("b2")}
	for _, p := range removed {
		r.home.remove(p)
	}
	r.round(t)
	r.answer(Calendars, r.held(t, Calendars).Token, "restore")
	r.round(t)
	if len(d.writes) != before {
		t.Fatalf("a restore wrote to the service: %v", d.writes[before:])
	}
	for _, p := range removed {
		if !r.home.has(p) {
			t.Fatalf("%s did not come back: %v %v", p, r.home.tree(one), r.home.tree(two))
		}
	}
	if body := r.home.body(one + "/mine.ics"); !strings.Contains(body, "SUMMARY:Dentist") || !strings.Contains(body, "UID:made-at-home\r\n") {
		t.Fatalf("the home's entry:\n%s", body)
	}
	if rep := r.liaison.last(t, "ada", Calendars); !rep.OK || rep.Held != nil || rep.Detail != "" || rep.Items != 7 {
		t.Fatalf("report %+v", rep)
	}
	r.idle(t)
	// What came back is the mirror's as before: removed again, it goes out.
	r.home.remove(two + ics("b1"))
	r.round(t)
	want(t, d.writes[before:], []string{"event- b1"})
}

// deltaDriver answers a reading from a cursor with no news, as a service
// does where nothing changed; a reading from the start gets everything.
type deltaDriver struct{ *fakeDriver }

func (d *deltaDriver) People(ctx context.Context, token, cursor string) (ContactListing, error) {
	all, err := d.fakeDriver.People(ctx, token, cursor)
	if cursor != "" {
		return ContactListing{Cursor: all.Cursor}, err
	}
	return all, err
}

func TestManyContactsRemovedAreHeldThenRestoredOrReleased(t *testing.T) {
	r := brakeRig(t, Contacts)
	d := r.driver
	d.contacts = ContactListing{Full: true, Cursor: "p1"}
	for i := 1; i <= 6; i++ {
		d.contacts.Contacts = append(d.contacts.Contacts, Contact{ID: fmt.Sprintf("c%d", i), Stamp: "1", FullName: fmt.Sprintf("Person %d", i), Given: "Person"})
	}
	r.round(t)
	// From here the service is read from where the last reading ended.
	r.engine.Driver = &deltaDriver{d}
	r.idle(t)
	coll := "/dav/addressbooks/users/ada/m365-contacts"
	vcf := func(id string) string { return coll + "/" + short(id, 32) + ".vcf" }
	for _, id := range []string{"c1", "c2", "c3"} {
		r.home.remove(vcf(id))
	}
	r.round(t)
	if len(d.writes) != 0 {
		t.Fatalf("held deletions were sent: %v", d.writes)
	}
	rep := r.liaison.last(t, "ada", Contacts)
	h := r.held(t, Contacts)
	if !rep.OK || rep.Items != 6 || h.Count != 3 || h.Token != heldToken("ada", Contacts, []string{"m365-contacts\x00c1", "m365-contacts\x00c2", "m365-contacts\x00c3"}) ||
		rep.Detail != "3 deletions are held back: confirm them under Connections, or bring the items back." {
		t.Fatalf("report %+v", rep)
	}
	r.idle(t)

	r.answer(Contacts, h.Token, "restore")
	r.round(t)
	if len(d.writes) != 0 {
		t.Fatalf("a restore wrote to the service: %v", d.writes)
	}
	for _, id := range []string{"c1", "c2", "c3"} {
		if !strings.Contains(r.home.body(vcf(id)), "FN:Person "+id[1:]) {
			t.Fatalf("%s did not come back: %v", id, r.home.tree(coll))
		}
	}
	if rep := r.liaison.last(t, "ada", Contacts); !rep.OK || rep.Held != nil || rep.Detail != "" || rep.Items != 6 {
		t.Fatalf("report %+v", rep)
	}
	// The next reading starts where the round's ended, not from the start.
	if c, _ := r.store.Cursor(context.Background(), "ada", Contacts, "m365-contacts"); c != "p1" {
		t.Fatalf("cursor %q", c)
	}
	r.idle(t)

	// Removed again once the answer is spent, the same set has the same
	// token, and is released.
	r.liaison.creds["ada"] = Credential{Token: "outside-ada", Both: []Kind{Contacts}}
	for _, id := range []string{"c1", "c2", "c3"} {
		r.home.remove(vcf(id))
	}
	r.round(t)
	if again := r.held(t, Contacts); again != h {
		t.Fatalf("the same set is %+v, then %+v", h, again)
	}
	r.answer(Contacts, h.Token, "release")
	r.round(t)
	want(t, d.writes, []string{"contact- c1", "contact- c2", "contact- c3"})
	if rep := r.liaison.last(t, "ada", Contacts); !rep.OK || rep.Held != nil || rep.Items != 3 {
		t.Fatalf("report %+v", rep)
	}
	r.idle(t)
}

func TestFewEventsAndContactsRemovedPassWithoutAnAnswer(t *testing.T) {
	r := brakeRig(t, Calendars)
	one, two := r.twoCalendars(t)
	r.home.remove(one + ics("a1"))
	r.home.remove(two + ics("b1"))
	r.round(t)
	want(t, r.driver.writes, []string{"event- a1", "event- b1"})
	if rep := r.liaison.last(t, "ada", Calendars); !rep.OK || rep.Held != nil || rep.Detail != "" {
		t.Fatalf("report %+v", rep)
	}
}

func TestLiaisonCarriesWhatIsHeldAndThePersonsAnswer(t *testing.T) {
	var reported string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/internal/credential":
			_, _ = io.WriteString(w, `{"credential":"outside-token","both":["files","contacts"],"held":{`+
				`"files":{"token":"abc","answer":"release"},"Contacts":{"token":"def","answer":"restore"},`+
				`"calendars":{"token":"ghi","answer":"delete"},"mail":{"token":"jkl","answer":"release"},"files ":{"token":"","answer":"restore"}}}`)
		case "/api/v1/internal/report":
			body, _ := io.ReadAll(r.Body)
			reported = string(body)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	l := &Liaison{URL: srv.URL, Key: "the-key", Connection: "home-bridge-m365-ce", Client: srv.Client()}
	cred, err := l.Credential(context.Background(), "ada")
	if err != nil {
		t.Fatal(err)
	}
	if len(cred.Held) != 2 || cred.Held[Files] != (HeldAnswer{Token: "abc", Answer: "release"}) || cred.Held[Contacts] != (HeldAnswer{Token: "def", Answer: "restore"}) {
		t.Fatalf("held %+v", cred.Held)
	}
	err = l.Report(context.Background(), "ada", []KindReport{
		{Name: "files", At: 5, OK: true, Items: 3, Detail: heldDetail(12), Held: &Held{Count: 12, Token: "abc"}},
		{Name: "contacts", At: 5, OK: true, Items: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Kinds []map[string]json.RawMessage `json:"kinds"`
	}
	if err := json.Unmarshal([]byte(reported), &body); err != nil || len(body.Kinds) != 2 {
		t.Fatalf("report %s: %v", reported, err)
	}
	if string(body.Kinds[0]["held"]) != `{"count":12,"token":"abc"}` {
		t.Fatalf("held as reported: %s", reported)
	}
	if _, there := body.Kinds[1]["held"]; there {
		t.Fatalf("a kind with nothing held names it: %s", reported)
	}
}

func TestBrakeConfig(t *testing.T) {
	env := map[string]string{
		"DRIVER": "google", "TENANT_ID": "acme", "PROFILE": "p", "CONNECTION": "c",
		"REGISTRAR_URL": "http://registrar", "RIGHTS_CHECK_KEY": "k", "DATABASE_URL": "postgresql://u:p@db:5432/n",
	}
	read := func() (Config, error) { return readConfig(func(k string) string { return env[k] }) }
	if cfg, err := read(); err != nil || cfg.BrakePercent != 25 || cfg.BrakeMinItems != 10 {
		t.Fatalf("defaults %+v %v", cfg, err)
	}
	env["BRAKE_PERCENT"], env["BRAKE_MIN_ITEMS"] = "0", "0"
	if cfg, err := read(); err != nil || cfg.BrakePercent != 0 || cfg.BrakeMinItems != 0 {
		t.Fatalf("zero %+v %v", cfg, err)
	}
	env["BRAKE_PERCENT"], env["BRAKE_MIN_ITEMS"] = "100", "250"
	if cfg, err := read(); err != nil || cfg.BrakePercent != 100 || cfg.BrakeMinItems != 250 {
		t.Fatalf("set %+v %v", cfg, err)
	}
	for _, bad := range [][2]string{{"BRAKE_PERCENT", "101"}, {"BRAKE_PERCENT", "-1"}, {"BRAKE_PERCENT", "a quarter"}, {"BRAKE_MIN_ITEMS", "-1"}, {"BRAKE_MIN_ITEMS", "1.5"}} {
		was := env[bad[0]]
		env[bad[0]] = bad[1]
		if _, err := read(); err == nil || !strings.Contains(err.Error(), bad[0]) {
			t.Fatalf("%s=%s was taken: %v", bad[0], bad[1], err)
		}
		env[bad[0]] = was
	}
	if heldDetail(1) != "1 deletion is held back: confirm it under Connections, or bring the item back." {
		t.Fatal(heldDetail(1))
	}
}

func TestHeldSetThatFallsUnderTheThresholdStaysHeld(t *testing.T) {
	r := brakeRig(t, Files)
	r.drive(t)
	d := r.driver
	r.removeFiles("1.txt", "2.txt", "3.txt", "4.txt")
	r.round(t)
	if r.held(t, Files).Count != 4 || !r.holding(t, Files) {
		t.Fatal("four of eleven are not held")
	}
	// The drive grows: four of twenty-one are under a quarter by now.
	for i := 10; i < 20; i++ {
		d.listing.Items = append(d.listing.Items, d.file(fmt.Sprintf("g%d", i), fmt.Sprintf("g%d.txt", i), "", "s1", "more"))
	}
	r.round(t)
	if len(d.writes) != 0 || r.held(t, Files).Count != 4 || r.pairs(t, Files) != 21 {
		t.Fatalf("a held set passed once the drive grew: %v", d.writes)
	}
	r.idle(t)
	// Fewer are pending: two of them change at the service and so come
	// back. Two deletions alone would pass; these two were held.
	for i, it := range d.listing.Items {
		if it.ID == "f3" || it.ID == "f4" {
			d.listing.Items[i] = d.file(it.ID, it.Name, "", "s2", "edited there")
		}
	}
	r.round(t)
	h := r.held(t, Files)
	if len(d.writes) != 0 || h.Count != 2 || h.Token != heldToken("ada", Files, []string{"f1", "f2"}) {
		t.Fatalf("a held set passed once it was small: %v %+v", d.writes, h)
	}
	if rep := r.liaison.last(t, "ada", Files); rep.Detail != "2 deletions are held back: confirm them under Connections, or bring the items back." {
		t.Fatalf("report %+v", rep)
	}
	// Another deletion meanwhile joins them, few as they are.
	r.removeFiles("5.txt")
	r.round(t)
	if len(d.writes) != 0 || r.held(t, Files).Count != 3 {
		t.Fatalf("a deletion passed while the brake holds: %v", d.writes)
	}
	// Only the person's word for exactly this set sends them.
	r.answer(Files, h.Token, "release")
	r.round(t)
	if len(d.writes) != 0 {
		t.Fatalf("an answer for another set was followed: %v", d.writes)
	}
	r.answer(Files, r.held(t, Files).Token, "release")
	r.round(t)
	want(t, d.writes, []string{"trash f1", "trash f2", "trash f5"})
	if r.holding(t, Files) {
		t.Fatal("the brake still holds after the release")
	}
	// From here few deletions pass again.
	r.removeFiles("6.txt")
	r.round(t)
	want(t, d.writes[3:], []string{"trash f6"})
}

func TestBrakeLetsGoWhenThePersonUndoesTheDeletions(t *testing.T) {
	r := brakeRig(t, Files)
	r.drive(t)
	d := r.driver
	r.removeFiles("1.txt", "2.txt", "3.txt", "4.txt")
	r.round(t)
	if !r.holding(t, Files) {
		t.Fatal("the brake holds and it is not kept")
	}
	// The person puts three back: one is left, and it stays held.
	for _, n := range []string{"1", "2", "3"} {
		r.home.write("ada", "OneDrive/"+n+".txt", "file "+n)
	}
	r.round(t)
	want(t, sorted(d.writes), []string{"update f1", "update f2", "update f3"})
	if r.held(t, Files).Count != 1 || !r.holding(t, Files) {
		t.Fatal("the one deletion left passed")
	}
	if rep := r.liaison.last(t, "ada", Files); rep.Detail != "1 deletion is held back: confirm it under Connections, or bring the item back." {
		t.Fatalf("report %+v", rep)
	}
	// And the last: nothing is pending, and the brake lets go.
	r.home.write("ada", "OneDrive/4.txt", "file 4")
	r.round(t)
	if rep := r.liaison.last(t, "ada", Files); !rep.OK || rep.Held != nil || rep.Detail != "" || r.holding(t, Files) {
		t.Fatalf("report %+v, holding %v", rep, r.holding(t, Files))
	}
	r.idle(t)
	r.removeFiles("7.txt", "8.txt")
	r.round(t)
	want(t, d.writes[4:], []string{"trash f7", "trash f8"})
}

func TestBrakeKeepsHoldingWhileACalendarCannotBeRead(t *testing.T) {
	r := brakeRig(t, Calendars)
	one, _ := r.twoCalendars(t)
	d := r.driver
	for _, id := range []string{"a1", "a2", "a3"} {
		r.home.remove(one + ics(id))
	}
	r.round(t)
	if r.held(t, Calendars).Count != 3 || !r.holding(t, Calendars) {
		t.Fatal("three of six are not held")
	}
	// The calendar with the deletions is not read: the round sees none, and
	// that is no reason to let go.
	d.eventsErr = map[string]error{"cal-1": fmt.Errorf("the service is out")}
	r.round(t)
	if rep := r.liaison.last(t, "ada", Calendars); rep.OK || rep.Held != nil || !r.holding(t, Calendars) {
		t.Fatalf("report %+v, holding %v", rep, r.holding(t, Calendars))
	}
	// It is read again, and one event changed there and comes back: the two
	// left are few, and held.
	d.eventsErr = nil
	l := d.events["cal-1"]
	l.Events = append([]Event(nil), l.Events...)
	l.Events[0].Stamp, l.Events[0].Summary = "2", "Event a1, moved"
	d.events["cal-1"] = l
	r.round(t)
	if len(d.writes) != 0 || r.held(t, Calendars).Count != 2 || !r.home.has(one+ics("a1")) {
		t.Fatalf("writes %v, %v", d.writes, r.home.tree(one))
	}
	r.answer(Calendars, r.held(t, Calendars).Token, "restore")
	r.round(t)
	if len(d.writes) != 0 || r.holding(t, Calendars) || !r.home.has(one+ics("a2")) || !r.home.has(one+ics("a3")) {
		t.Fatalf("writes %v, holding %v, %v", d.writes, r.holding(t, Calendars), r.home.tree(one))
	}
	r.idle(t)
}
