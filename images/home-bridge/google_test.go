// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newFakeGoogle is one server standing in for Drive, Calendar and People.
// routes are by path; each gets the request.
func newFakeGoogle(t *testing.T, routes map[string]http.HandlerFunc) (*Google, *[]string) {
	t.Helper()
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.RequestURI())
		if r.Header.Get("Authorization") != "Bearer outside-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		route := routes[r.URL.Path]
		if route == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		route(w, r)
	}))
	t.Cleanup(srv.Close)
	g := newGoogle()
	g.drive, g.calendar, g.people = srv.URL+"/drive/v3", srv.URL+"/calendar/v3", srv.URL+"/v1"
	g.api.Sleep = func(context.Context, time.Duration) error { return nil }
	return g, &requests
}

func TestGoogleGranted(t *testing.T) {
	g := newGoogle()
	for _, c := range []struct {
		kind   Kind
		scopes []string
		ok     bool
	}{
		{Files, nil, true},
		{Files, []string{"https://www.googleapis.com/auth/drive.readonly"}, true},
		{Files, []string{"https://www.googleapis.com/auth/drive"}, true},
		{Files, []string{"https://www.googleapis.com/auth/drive.file", "openid"}, false},
		{Calendars, []string{"https://www.googleapis.com/auth/calendar.readonly"}, true},
		{Calendars, []string{"https://www.googleapis.com/auth/calendar.events.readonly"}, false},
		{Contacts, []string{"https://www.googleapis.com/auth/contacts.readonly"}, true},
		{Contacts, []string{"https://www.googleapis.com/auth/drive.readonly"}, false},
	} {
		if got := g.Granted(c.kind, c.scopes); got != c.ok {
			t.Errorf("Granted(%s, %v) = %v", c.kind, c.scopes, got)
		}
	}
}

func TestGoogleDriveListingThenChanges(t *testing.T) {
	const doc = "application/vnd.google-apps.document"
	g, requests := newFakeGoogle(t, map[string]http.HandlerFunc{
		"/drive/v3/files/root": func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"id":"ROOT"}`) },
		"/drive/v3/changes/startPageToken": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"startPageToken":"100"}`)
		},
		"/drive/v3/files": func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if q.Get("q") != "'me' in owners and trashed = false" || !strings.Contains(q.Get("fields"), "md5Checksum") {
				t.Errorf("files.list asked with %v", q)
			}
			if q.Get("pageToken") == "" {
				_, _ = io.WriteString(w, `{"nextPageToken":"p2","files":[
					{"id":"D1","name":"Work","mimeType":"application/vnd.google-apps.folder","parents":["ROOT"]},
					{"id":"F1","name":"a.txt","mimeType":"text/plain","parents":["D1"],"md5Checksum":"m1","size":"5","modifiedTime":"2026-12-01T08:00:00Z"}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"files":[
				{"id":"G1","name":"Plan","mimeType":"`+doc+`","parents":["ROOT"],"modifiedTime":"2026-12-02T08:00:00Z"},
				{"id":"G2","name":"Budget.xlsx","mimeType":"application/vnd.google-apps.spreadsheet","parents":["ROOT"],"modifiedTime":"t"},
				{"id":"G3","name":"Slides","mimeType":"application/vnd.google-apps.presentation","parents":["ROOT"],"modifiedTime":"t"},
				{"id":"G4","name":"Sketch","mimeType":"application/vnd.google-apps.drawing","parents":["ROOT"],"modifiedTime":"t"},
				{"id":"S1","name":"Survey","mimeType":"application/vnd.google-apps.form","parents":["ROOT"]},
				{"id":"S2","name":"Link","mimeType":"application/vnd.google-apps.shortcut","parents":["ROOT"]},
				{"id":"O1","name":"orphan.txt","mimeType":"text/plain","md5Checksum":"m"}]}`)
		},
		"/drive/v3/changes": func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			switch q.Get("pageToken") {
			case "100":
				_, _ = io.WriteString(w, `{"nextPageToken":"101","changes":[
					{"fileId":"F1","removed":false,"file":{"id":"F1","name":"a.txt","mimeType":"text/plain","parents":["D1"],"trashed":true,"ownedByMe":true}},
					{"fileId":"F9","removed":true}]}`)
			case "101":
				_, _ = io.WriteString(w, `{"newStartPageToken":"102","changes":[
					{"fileId":"F2","file":{"id":"F2","name":"b.txt","mimeType":"text/plain","parents":["ROOT"],"md5Checksum":"m2","size":"3","ownedByMe":true}},
					{"fileId":"F3","file":{"id":"F3","name":"theirs.txt","mimeType":"text/plain","parents":["X"],"ownedByMe":false}},
					{"fileId":"S1","file":{"id":"S1","name":"Survey","mimeType":"application/vnd.google-apps.form","parents":["ROOT"],"ownedByMe":true}}]}`)
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		},
	})
	listing, err := g.Files(context.Background(), "outside-token", "")
	if err != nil {
		t.Fatal(err)
	}
	wantItems := []FileItem{
		{ID: "D1", Name: "Work", Folder: true, Size: -1},
		{ID: "F1", Name: "a.txt", Parent: "D1", Stamp: "m1", Size: 5},
		{ID: "G1", Name: "Plan.docx", Stamp: "2026-12-02T08:00:00Z", Size: -1, Export: "application/vnd.openxmlformats-officedocument.wordprocessingml.document"},
		{ID: "G2", Name: "Budget.xlsx", Stamp: "t", Size: -1, Export: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
		{ID: "G3", Name: "Slides.pptx", Stamp: "t", Size: -1, Export: "application/vnd.openxmlformats-officedocument.presentationml.presentation"},
		{ID: "G4", Name: "Sketch.png", Stamp: "t", Size: -1, Export: "image/png"},
	}
	if !listing.Full || listing.Cursor != "100" || fmt.Sprint(listing.Items) != fmt.Sprint(wantItems) {
		t.Fatalf("listing %+v", listing)
	}
	// The place to come back to was asked for before the listing.
	if !strings.Contains((*requests)[1], "startPageToken") {
		t.Fatalf("order of requests: %v", *requests)
	}

	listing, err = g.Files(context.Background(), "outside-token", "100")
	if err != nil {
		t.Fatal(err)
	}
	wantItems = []FileItem{
		{ID: "F1", Deleted: true}, {ID: "F9", Deleted: true},
		{ID: "F2", Name: "b.txt", Stamp: "m2", Size: 3},
		{ID: "F3", Deleted: true}, {ID: "S1", Deleted: true},
	}
	if listing.Full || listing.Cursor != "102" || fmt.Sprint(listing.Items) != fmt.Sprint(wantItems) {
		t.Fatalf("changes %+v", listing)
	}

	// A token Drive no longer takes: listed anew.
	listing, err = g.Files(context.Background(), "outside-token", "bogus")
	if err != nil || !listing.Full || listing.Cursor != "100" {
		t.Fatalf("after a bad token: %+v %v", listing, err)
	}
}

func TestGoogleDownloadAndExport(t *testing.T) {
	g, requests := newFakeGoogle(t, map[string]http.HandlerFunc{
		"/drive/v3/files/F1": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("alt") != "media" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, "plain content")
		},
		"/drive/v3/files/G1/export": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("mimeType") != "image/png" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.(http.Flusher).Flush() // no length named
			_, _ = io.WriteString(w, "png bytes")
		},
		"/drive/v3/files/BIG/export": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"errors":[{"reason":"exportSizeLimitExceeded"}]}}`)
		},
	})
	read := func(it FileItem) (string, int64, error) {
		body, length, err := g.Download(context.Background(), "outside-token", it)
		if err != nil {
			return "", 0, err
		}
		defer func() { _ = body.Close() }()
		b, _ := io.ReadAll(body)
		return string(b), length, nil
	}
	if got, length, err := read(FileItem{ID: "F1"}); err != nil || got != "plain content" || length != 13 {
		t.Fatalf("%q %d %v", got, length, err)
	}
	if got, length, err := read(FileItem{ID: "G1", Export: "image/png"}); err != nil || got != "png bytes" || length != -1 {
		t.Fatalf("%q %d %v", got, length, err)
	}
	if _, _, err := read(FileItem{ID: "BIG", Export: "image/png"}); !errors.Is(err, errUnavailable) {
		t.Fatalf("an export too large came as %v", err)
	}
	if !strings.Contains((*requests)[1], "mimeType=image%2Fpng") {
		t.Fatalf("requests %v", *requests)
	}
}

func TestGoogleCalendarsAndEvents(t *testing.T) {
	full := 0
	g, _ := newFakeGoogle(t, map[string]http.HandlerFunc{
		"/calendar/v3/users/me/calendarList": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("minAccessRole") != "writer" {
				t.Errorf("calendarList asked with %v", r.URL.Query())
			}
			_, _ = io.WriteString(w, `{"items":[
				{"id":"ada@example.org","summary":"ada@example.org","summaryOverride":"Mine","accessRole":"owner","primary":true},
				{"id":"team#group@example.org","summary":"Team","accessRole":"writer"},
				{"id":"holidays","summary":"Holidays","accessRole":"reader"},
				{"id":"old","summary":"Old","accessRole":"owner","deleted":true}]}`)
		},
		"/calendar/v3/calendars/ada@example.org/events": func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			switch {
			case q.Get("syncToken") == "expired":
				w.WriteHeader(http.StatusGone)
			case q.Get("syncToken") == "sync-1":
				if q.Get("showDeleted") != "true" {
					t.Errorf("an incremental listing without the deleted: %v", q)
				}
				_, _ = io.WriteString(w, `{"nextSyncToken":"sync-2","items":[{"id":"E2","status":"cancelled"},
					{"id":"E1_20270112T090000Z","status":"cancelled","recurringEventId":"E1"}]}`)
			case q.Get("pageToken") == "":
				full++
				_, _ = io.WriteString(w, `{"nextPageToken":"p2","items":[
					{"id":"E1","status":"confirmed","summary":"Weekly","description":"<b>Agenda</b><br>Items","location":"Room 1",
					 "start":{"dateTime":"2027-01-05T10:00:00+01:00","timeZone":"Europe/Zurich"},
					 "end":{"dateTime":"2027-01-05T11:00:00+01:00","timeZone":"Europe/Zurich"},
					 "recurrence":["RRULE:FREQ=WEEKLY;BYDAY=TU"],"updated":"2026-12-01T08:00:00.000Z",
					 "organizer":{"email":"ada@example.org","displayName":"Ada"},
					 "attendees":[{"email":"alan@example.org","displayName":"Alan"}]}]}`)
			default:
				_, _ = io.WriteString(w, `{"nextSyncToken":"sync-1","items":[
					{"id":"E2","status":"confirmed","summary":"Trip","start":{"date":"2027-02-01"},"end":{"date":"2027-02-03"},"updated":"2026-12-02T08:00:00.000Z"},
					{"id":"E1_20270119T090000Z","status":"confirmed","summary":"Weekly, moved","recurringEventId":"E1",
					 "start":{"dateTime":"2027-01-19T14:00:00+01:00"},"end":{"dateTime":"2027-01-19T15:00:00+01:00"}}]}`)
			}
		},
	})
	cals, err := g.Calendars(context.Background(), "outside-token")
	if err != nil || len(cals) != 2 || cals[0] != (Calendar{ID: "ada@example.org", Name: "Mine"}) || cals[1].ID != "team#group@example.org" {
		t.Fatalf("calendars %+v %v", cals, err)
	}
	listing, err := g.Events(context.Background(), "outside-token", cals[0], "")
	if err != nil || !listing.Full || listing.Cursor != "sync-1" || len(listing.Events) != 2 {
		t.Fatalf("listing %+v %v", listing, err)
	}
	e1 := listing.Events[0]
	if e1.Description != "Agenda\nItems" || e1.Zone != "Europe/Zurich" || e1.Stamp != "2026-12-01T08:00:00.000Z" ||
		!e1.Start.Equal(time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)) || e1.Attendees[0].Email != "alan@example.org" {
		t.Fatalf("e1 %+v", e1)
	}
	body := string(encodeEvent(e1, "E1@google.bridge", time.Now()))
	if lineOf(body, "DTSTART") != "DTSTART;TZID=Europe/Zurich:20270105T100000" || lineOf(body, "RRULE") != "RRULE:FREQ=WEEKLY;BYDAY=TU" {
		t.Fatalf("series:\n%s", body)
	}
	if e2 := listing.Events[1]; !e2.AllDay || e2.End.Format("2006-01-02") != "2027-02-03" {
		t.Fatalf("e2 %+v", e2)
	}
	listing, err = g.Events(context.Background(), "outside-token", cals[0], "sync-1")
	if err != nil || listing.Full || listing.Cursor != "sync-2" || len(listing.Events) != 1 || !listing.Events[0].Deleted || listing.Events[0].ID != "E2" {
		t.Fatalf("incremental %+v %v", listing, err)
	}
	// A token too old: listed anew.
	listing, err = g.Events(context.Background(), "outside-token", cals[0], "expired")
	if err != nil || !listing.Full || full != 2 {
		t.Fatalf("after 410: %+v %v", listing, err)
	}
}

func TestGooglePeople(t *testing.T) {
	g, requests := newFakeGoogle(t, map[string]http.HandlerFunc{
		"/v1/people/me/connections": func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if q.Get("requestSyncToken") != "true" || !strings.Contains(q.Get("personFields"), "biographies") {
				t.Errorf("connections asked with %v", q)
			}
			switch q.Get("syncToken") {
			case "expired":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"status":"FAILED_PRECONDITION","details":[{"reason":"EXPIRED_SYNC_TOKEN"}]}}`)
			case "t1":
				_, _ = io.WriteString(w, `{"nextSyncToken":"t2","connections":[{"resourceName":"people/c2","metadata":{"deleted":true}}]}`)
			default:
				_, _ = io.WriteString(w, `{"nextSyncToken":"t1","connections":[
				{"resourceName":"people/c1","etag":"%EgUBAj03LhoEAQIFByIM","metadata":{"sources":[]},
				 "names":[{"displayName":"Grace Hopper","givenName":"Grace","familyName":"Hopper"}],
				 "emailAddresses":[{"value":"grace@example.org","type":"work"}],
				 "phoneNumbers":[{"value":"+1 555 0100","type":"mobile"}],
				 "addresses":[{"type":"home","streetAddress":"1 Main St","city":"Arlington","region":"VA","postalCode":"22202","country":"USA"}],
				 "organizations":[{"name":"US Navy","title":"Rear Admiral"}],
				 "birthdays":[{"date":{"month":12,"day":9}}],
				 "biographies":[{"value":"COBOL"}]},
				{"resourceName":"people/c2","etag":"e2","names":[{"displayName":"Alan Turing"}],"birthdays":[{"date":{"year":1912,"month":6,"day":23}}]}]}`)
			}
		},
	})
	listing, err := g.People(context.Background(), "outside-token", "")
	if err != nil || !listing.Full || listing.Cursor != "t1" || len(listing.Contacts) != 2 {
		t.Fatalf("%+v %v", listing, err)
	}
	c := listing.Contacts[0]
	if c.ID != "people/c1" || c.Stamp != "%EgUBAj03LhoEAQIFByIM" || c.Birthday != "--12-09" || c.Company != "US Navy" || c.Title != "Rear Admiral" ||
		c.Note != "COBOL" || c.Phones[0].Type != "mobile" || c.Addresses[0].City != "Arlington" {
		t.Fatalf("contact %+v", c)
	}
	if listing.Contacts[1].Birthday != "1912-06-23" {
		t.Fatalf("birthday %q", listing.Contacts[1].Birthday)
	}
	listing, err = g.People(context.Background(), "outside-token", "t1")
	if err != nil || listing.Full || listing.Cursor != "t2" || len(listing.Contacts) != 1 || !listing.Contacts[0].Deleted {
		t.Fatalf("incremental %+v %v", listing, err)
	}
	*requests = nil
	listing, err = g.People(context.Background(), "outside-token", "expired")
	if err != nil || !listing.Full || len(*requests) != 2 {
		t.Fatalf("after an expired token: %+v %v %v", listing, err, *requests)
	}
}

// The whole way for Google: a document converted on the way, whose length
// Drive does not name, lands in the home under its new extension.
func TestGoogleFilesReachTheHome(t *testing.T) {
	g, _ := newFakeGoogle(t, map[string]http.HandlerFunc{
		"/drive/v3/files/root": func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"id":"ROOT"}`) },
		"/drive/v3/changes/startPageToken": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"startPageToken":"100"}`)
		},
		"/drive/v3/files": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"files":[{"id":"G1","name":"Plan","mimeType":"application/vnd.google-apps.document","parents":["ROOT"],"modifiedTime":"t1"}]}`)
		},
		"/drive/v3/files/G1/export": func(w http.ResponseWriter, _ *http.Request) {
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, "docx bytes")
		},
	})
	r := newRig(t, Files)
	r.engine.Driver = g
	r.liaison.creds = map[string]Credential{"ada": {Token: "outside-token", Scopes: []string{"https://www.googleapis.com/auth/drive.readonly"}}}
	r.round(t)
	want(t, r.files(t), []string{"Google Drive", "Google Drive/Plan.docx"})
	if got, _ := r.home.file("ada", "Google Drive/Plan.docx"); got != "docx bytes" {
		t.Fatalf("content %q", got)
	}
}
