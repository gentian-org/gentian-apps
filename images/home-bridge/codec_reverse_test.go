// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestEventsGoIntoTheHomeAndComeBackTheSame(t *testing.T) {
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	zurich, _ := time.LoadLocation("Europe/Zurich")
	for name, ev := range map[string]Event{
		"single": {
			Summary: "Planning; Q1, all hands", Description: "Line one\nLine two \\ done", Location: strings.Repeat("Großer Saal, ", 12),
			Start: time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC), End: time.Date(2027, 1, 5, 10, 30, 0, 0, time.UTC),
			Modified: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC),
		},
		"all day": {
			Summary: "Trip", AllDay: true,
			Start: time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2027, 2, 3, 0, 0, 0, 0, time.UTC),
		},
		"series": {
			Summary: "Weekly", Zone: "Europe/Zurich", Cancelled: true,
			Start: time.Date(2027, 1, 5, 10, 0, 0, 0, zurich), End: time.Date(2027, 1, 5, 11, 0, 0, 0, zurich),
			Recurrence: []string{"RRULE:FREQ=WEEKLY;BYDAY=TU;UNTIL=20270630T215959Z", "EXDATE;TZID=Europe/Zurich:20270112T100000"},
		},
		"with guests": {
			Summary: "Review", Start: time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC), End: time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC),
			Organizer: Attendee{Name: "Hopper, Grace", Email: "grace@example.org"},
			Attendees: []Attendee{{Name: "Alan", Email: "alan@example.org"}},
		},
	} {
		got, uid, err := decodeEvent(encodeEvent(ev, "e1@microsoft.bridge", now))
		if err != nil || uid != "e1@microsoft.bridge" {
			t.Errorf("%s: %q %v", name, uid, err)
			continue
		}
		if !got.Start.Equal(ev.Start) || !got.End.Equal(ev.End) {
			t.Errorf("%s: times %v to %v, want %v to %v", name, got.Start, got.End, ev.Start, ev.End)
		}
		// Times are compared as moments; the rest as it is.
		got.Start, got.End, ev.Start, ev.End = time.Time{}, time.Time{}, time.Time{}, time.Time{}
		if !reflect.DeepEqual(got, ev) {
			t.Errorf("%s came back as\n%+v\nwant\n%+v", name, got, ev)
		}
		if got.readOnly() != (len(ev.Attendees) > 0) {
			t.Errorf("%s: read-only is %v", name, got.readOnly())
		}
		if diff := eventDiff(ev, got); len(diff) != 0 {
			t.Errorf("%s differs from itself: %v", name, diff)
		}
	}
}

func TestDecodeEventAsClientsWriteThem(t *testing.T) {
	body := "BEGIN:VCALENDAR\nVERSION:2.0\nBEGIN:VTIMEZONE\nTZID:Europe/Zurich\nBEGIN:STANDARD\nDTSTART:19701025T030000\nEND:STANDARD\nEND:VTIMEZONE\n" +
		"BEGIN:VEVENT\nUID:abc\nRECURRENCE-ID;TZID=Europe/Zurich:20270112T100000\nSUMMARY:An occurrence, changed\nDTSTART;TZID=Europe/Zurich:20270112T110000\nEND:VEVENT\n" +
		"BEGIN:VEVENT\nUID:abc\nSUMMARY:A long\n  title\\, folded\nDESCRIPTION:One\\nTwo\\; three\nX-SOMETHING:the bridge does not map\n" +
		"DTSTART;TZID=\"Europe/Zurich\":20270105T100000\nDURATION:PT1H30M\nRRULE:FREQ=DAILY;COUNT=3\n" +
		"BEGIN:VALARM\nACTION:DISPLAY\nDESCRIPTION:Reminder\nTRIGGER:-PT15M\nEND:VALARM\nEND:VEVENT\nEND:VCALENDAR\n"
	ev, uid, err := decodeEvent([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if uid != "abc" || ev.Summary != "A long title, folded" || ev.Description != "One\nTwo; three" || ev.Zone != "Europe/Zurich" ||
		!ev.Start.Equal(time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)) || ev.End.Sub(ev.Start) != 90*time.Minute ||
		!reflect.DeepEqual(ev.Recurrence, []string{"RRULE:FREQ=DAILY;COUNT=3"}) || ev.readOnly() {
		t.Fatalf("%+v", ev)
	}
	// A day without an end is that day; a time of the Windows sort is known.
	ev, _, err = decodeEvent([]byte("BEGIN:VEVENT\r\nDTSTART;VALUE=DATE:20270201\r\nEND:VEVENT\r\n"))
	if err != nil || !ev.AllDay || ev.End.Format("2006-01-02") != "2027-02-02" {
		t.Fatalf("%+v %v", ev, err)
	}
	ev, _, err = decodeEvent([]byte("BEGIN:VEVENT\r\nDTSTART;TZID=W. Europe Standard Time:20270705T100000\r\nDTEND;TZID=W. Europe Standard Time:20270705T110000\r\nATTENDEE:mailto:alan@example.org\r\nEND:VEVENT\r\n"))
	if err != nil || !ev.Start.Equal(time.Date(2027, 7, 5, 8, 0, 0, 0, time.UTC)) || ev.Zone != "Europe/Berlin" || !ev.readOnly() {
		t.Fatalf("%+v %v", ev, err)
	}
	for _, bad := range []string{
		"", "BEGIN:VCARD\r\nFN:x\r\nEND:VCARD\r\n", "BEGIN:VEVENT\r\nSUMMARY:no start\r\nEND:VEVENT\r\n",
		"BEGIN:VEVENT\r\nDTSTART;TZID=Mars/Olympus:20270105T100000\r\nEND:VEVENT\r\n",
		"BEGIN:VEVENT\r\nDTSTART:20270105T100000Z\r\nDTEND:20270105T090000Z\r\nEND:VEVENT\r\n",
		"BEGIN:VTODO\r\nSUMMARY:a task\r\nEND:VTODO\r\n",
	} {
		if _, _, err := decodeEvent([]byte(bad)); !errors.Is(err, errUnsendable) {
			t.Errorf("%q read as an event: %v", bad, err)
		}
	}
}

func TestContactsGoIntoTheHomeAndComeBackTheSame(t *testing.T) {
	c := Contact{
		FullName: "Hopper, Grace; Rear Admiral", Given: "Grace", Family: "Hopper", Middle: "Brewster",
		Emails:    []Typed{{Type: "work", Value: "grace@example.org"}, {Value: "g@example.org"}},
		Phones:    []Typed{{Type: "cell", Value: "+1 555 0100"}, {Type: "home", Value: "+1 555 0101"}, {Value: "+1 555 0102"}},
		Addresses: []Address{{Type: "work", Street: "1 Main St\nSuite 2", City: "Arlington", Region: "VA", Zip: "22201", Country: "USA"}, {City: "New York"}},
		Company:   "Navy; Reserve", Department: "Computing", Title: "Rear Admiral", Birthday: "1906-12-09", Note: "COBOL,\nFLOW-MATIC",
	}
	got, uid, err := decodeContact(encodeContact(c, "c1@google.bridge"))
	if err != nil || uid != "c1@google.bridge" || !reflect.DeepEqual(got, c) {
		t.Fatalf("came back as\n%+v\nwant\n%+v (%q, %v)", got, c, uid, err)
	}
	if diff := contactDiff(c, got); len(diff) != 0 {
		t.Fatalf("differs from itself: %v", diff)
	}
	// What the services name and the home does not keep is no difference;
	// what somebody changed is.
	outside := c
	outside.Emails = []Typed{{Type: "work", Value: "grace@example.org"}, {Type: "other", Value: "g@example.org"}}
	outside.Phones = []Typed{{Type: "mobile", Value: "+1 555 0100"}, {Type: "home", Value: "+1 555 0101"}, {Type: "other", Value: "+1 555 0102"}}
	got.Title, got.Birthday = "Commodore", "--12-09"
	if diff := contactDiff(outside, got); !reflect.DeepEqual(diff, map[string]bool{"organization": true, "birthday": true}) {
		t.Fatalf("diff %v", diff)
	}
	// As other clients write a card.
	got, _, err = decodeContact([]byte("BEGIN:VCARD\nVERSION:4.0\nFN:Alan Turing\nN:Turing;Alan;;;\nitem1.EMAIL;TYPE=home;PREF=1:alan@example.org\n" +
		"TEL;TYPE=\"cell,voice\";VALUE=uri:tel:+44-1\nTEL;WORK:+44 2\nBDAY:19120623\nX-ABLABEL:ignored\nPHOTO:data:image/png;base64,AAAA\nEND:VCARD\n"))
	want := Contact{FullName: "Alan Turing", Given: "Alan", Family: "Turing", Emails: []Typed{{Type: "home", Value: "alan@example.org"}},
		Phones: []Typed{{Type: "cell", Value: "+44-1"}, {Type: "work", Value: "+44 2"}}, Birthday: "1912-06-23"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v %v", got, err)
	}
	if _, _, err := decodeContact([]byte("BEGIN:VEVENT\r\nEND:VEVENT\r\n")); !errors.Is(err, errUnsendable) {
		t.Fatalf("an event read as a card: %v", err)
	}
}

func TestConflictCopyIsTheEntryUnderAnotherUIDWithAMark(t *testing.T) {
	ev := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:e1@microsoft.bridge\r\nSUMMARY:Stand\r\n up\\, daily\r\nX-KEPT:as it was\r\nDTSTART:20270105T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	got := string(conflictCopy([]byte(ev), "conflict-1@microsoft.bridge", conflictMark))
	if got != "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:conflict-1@microsoft.bridge\r\nSUMMARY:Standup\\, daily (conflicting copy)\r\nX-KEPT:as it was\r\nDTSTART:20270105T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n" {
		t.Fatalf("event:\n%s", got)
	}
	got = string(conflictCopy([]byte("BEGIN:VEVENT\r\nUID:x\r\nDTSTART:20270105T090000Z\r\nEND:VEVENT\r\n"), "y", conflictMark))
	if !strings.Contains(got, "UID:y\r\n") || !strings.Contains(got, "SUMMARY:(conflicting copy)\r\nEND:VEVENT") {
		t.Fatalf("an event without a title:\n%s", got)
	}
	got = string(conflictCopy([]byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:c1\r\nFN:Grace Hopper\r\nN:Hopper;Grace;;;\r\nEND:VCARD\r\n"), "c2", conflictMark))
	if got != "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:c2\r\nFN:Grace Hopper (conflicting copy)\r\nN:Hopper;Grace;;;\r\nEND:VCARD\r\n" {
		t.Fatalf("card:\n%s", got)
	}
}

func TestDAVListsAFolderAndReadsWhatIsInIt(t *testing.T) {
	h := newFakeHome(t, "ada")
	d := h.davFor("ada")
	ctx := context.Background()
	h.mkdir("ada", "OneDrive")
	h.mkdir("ada", "OneDrive/Sub folder")
	h.write("ada", "OneDrive/a b#1.txt", "hello")
	h.write("ada", "OneDrive/Sub folder/deep.txt", "not listed")
	got, err := d.list(ctx, h.root()+"files/ada/OneDrive/")
	if err != nil || len(got) != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	if got[0] != (listed{Name: "Sub folder", Folder: true, Size: -1}) || got[1].Name != "a b#1.txt" || got[1].Size != 5 || got[1].ETag == "" || got[1].Folder {
		t.Fatalf("%+v", got)
	}
	if _, err := d.list(ctx, h.root()+"files/ada/None/"); !errors.Is(err, errMissing) {
		t.Fatalf("a folder that is not there: %v", err)
	}
	body, etag, err := d.getEntry(ctx, fileURL(h.root()+"files/ada/", "OneDrive/a b#1.txt"))
	if err != nil || string(body) != "hello" || etag != got[1].ETag {
		t.Fatalf("%q %q %v", body, etag, err)
	}
	if _, _, err := d.getEntry(ctx, h.root()+"files/ada/OneDrive/none.txt"); !errors.Is(err, errMissing) {
		t.Fatalf("a file that is not there: %v", err)
	}
}

func TestLiaisonNamesTheKindsThatGoBothWays(t *testing.T) {
	answer := `{"credential":"t","scopes":["Files.ReadWrite"],"both":["files","Contacts","mail"]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, answer) }))
	defer srv.Close()
	l := &Liaison{URL: srv.URL, Key: "k", Connection: "c", Client: srv.Client()}
	cred, err := l.Credential(context.Background(), "ada")
	if err != nil || !reflect.DeepEqual(cred.Both, []Kind{Files, Contacts}) || !cred.both(Files) || cred.both(Calendars) {
		t.Fatalf("%+v %v", cred, err)
	}
	// An answer that says nothing of it: every kind goes one way.
	answer = `{"credential":"t"}`
	if cred, err = l.Credential(context.Background(), "ada"); err != nil || cred.Both != nil || cred.both(Files) {
		t.Fatalf("%+v %v", cred, err)
	}
}
