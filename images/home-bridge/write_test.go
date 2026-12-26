// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// recorder keeps what a stand-in was sent: every request with its body.
type recorder struct {
	mu   sync.Mutex
	seen []string
}

func (r *recorder) note(req *http.Request) string {
	body, _ := io.ReadAll(req.Body)
	line := req.Method + " " + req.URL.RequestURI()
	if len(body) > 0 && len(body) < 2000 {
		line += " " + string(body)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, line)
	return string(body)
}

// writes are the requests that were no reading.
func (r *recorder) writes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, line := range r.seen {
		if !strings.HasPrefix(line, "GET ") {
			out = append(out, line)
		}
	}
	return out
}

// standIn is a server for a service: answers by "METHOD path", each given
// the request and its body.
func standIn(t *testing.T, routes map[string]func(w http.ResponseWriter, r *http.Request, body string)) (*httptest.Server, *recorder) {
	t.Helper()
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := rec.note(r)
		if r.Header.Get("Authorization") != "Bearer outside-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		route := routes[r.Method+" "+r.URL.Path]
		if route == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		route(w, r, body)
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func answer(body string) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, _ *http.Request, _ string) { _, _ = io.WriteString(w, body) }
}

func graphStandIn(t *testing.T, routes map[string]func(http.ResponseWriter, *http.Request, string)) (*Microsoft, *recorder) {
	t.Helper()
	srv, rec := standIn(t, routes)
	m := newMicrosoft()
	m.base = srv.URL + "/v1.0"
	m.api.Sleep = func(context.Context, time.Duration) error { return nil }
	return m, rec
}

func googleStandIn(t *testing.T, routes map[string]func(http.ResponseWriter, *http.Request, string)) (*Google, *recorder) {
	t.Helper()
	srv, rec := standIn(t, routes)
	g := newGoogle()
	g.drive, g.calendar, g.people, g.upload = srv.URL+"/drive/v3", srv.URL+"/calendar/v3", srv.URL+"/v1", srv.URL+"/upload/drive/v3"
	g.api.Sleep = func(context.Context, time.Duration) error { return nil }
	return g, rec
}

func TestGrantedWrite(t *testing.T) {
	m, g := newMicrosoft(), newGoogle()
	for _, c := range []struct {
		driver Driver
		kind   Kind
		scopes []string
		ok     bool
	}{
		{m, Files, nil, false},
		{m, Files, []string{"Files.Read"}, false},
		{m, Files, []string{"Files.ReadWrite"}, true},
		{m, Files, []string{"https://graph.microsoft.com/Files.ReadWrite.All"}, true},
		{m, Calendars, []string{"Files.ReadWrite", "Calendars.Read"}, false},
		{m, Calendars, []string{"calendars.readwrite"}, true},
		{m, Contacts, []string{"Contacts.ReadWrite"}, true},
		{g, Files, nil, false},
		{g, Files, []string{"https://www.googleapis.com/auth/drive.readonly"}, false},
		{g, Files, []string{"https://www.googleapis.com/auth/drive"}, true},
		{g, Files, []string{"https://www.googleapis.com/auth/drive.file"}, false},
		{g, Calendars, []string{"https://www.googleapis.com/auth/calendar"}, true},
		{g, Calendars, []string{"https://www.googleapis.com/auth/calendar.events"}, false},
		{g, Contacts, []string{"https://www.googleapis.com/auth/contacts"}, true},
	} {
		if got := c.driver.GrantedWrite(c.kind, c.scopes); got != c.ok {
			t.Errorf("%s GrantedWrite(%s, %v) = %v", c.driver.Name(), c.kind, c.scopes, got)
		}
		// A scope that allows writing allows reading.
		if c.ok && !c.driver.Granted(c.kind, c.scopes) {
			t.Errorf("%s Granted(%s, %v) is false", c.driver.Name(), c.kind, c.scopes)
		}
	}
}

func TestMicrosoftTrashesAndNeverDeletesAVersionItDoesNotKnow(t *testing.T) {
	deleted := 0
	m, rec := graphStandIn(t, map[string]func(http.ResponseWriter, *http.Request, string){
		"GET /v1.0/me/drive/items/F1": answer(`{"id":"F1","name":"a.txt","file":{},"cTag":"c1","eTag":"e1","size":3}`),
		"DELETE /v1.0/me/drive/items/F1": func(w http.ResponseWriter, r *http.Request, _ string) {
			if r.Header.Get("If-Match") != "e1" {
				t.Errorf("deleted without naming the version: %q", r.Header.Get("If-Match"))
			}
			deleted++
			w.WriteHeader(http.StatusNoContent)
		},
		"GET /v1.0/me/drive/items/D1":    answer(`{"id":"D1","name":"Work","folder":{"childCount":2}}`),
		"GET /v1.0/me/drive/items/D2":    answer(`{"id":"D2","name":"Empty","folder":{"childCount":0},"eTag":"e9"}`),
		"DELETE /v1.0/me/drive/items/D2": func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(http.StatusNoContent) },
		"GET /v1.0/me/drive/items/F3":    answer(`{"id":"F3","name":"raced.txt","file":{},"cTag":"c1","eTag":"e1"}`),
		"DELETE /v1.0/me/drive/items/F3": func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(http.StatusPreconditionFailed) },
	})
	ctx := context.Background()
	// Another version than the bridge knows: nothing is deleted.
	if err := m.TrashFile(ctx, "outside-token", FileItem{ID: "F1", Stamp: "c0"}); !errors.Is(err, errOutsideChanged) || deleted != 0 {
		t.Fatalf("a changed file: %v, %d deleted", err, deleted)
	}
	if err := m.TrashFile(ctx, "outside-token", FileItem{ID: "F1", Stamp: "c1"}); err != nil || deleted != 1 {
		t.Fatalf("the file: %v, %d deleted", err, deleted)
	}
	// A folder with something in it stays; an empty one goes; what is gone
	// is gone; a change in the last moment is Graph's to refuse.
	if err := m.TrashFile(ctx, "outside-token", FileItem{ID: "D1", Folder: true}); !errors.Is(err, errOutsideChanged) {
		t.Fatalf("a folder with files in it: %v", err)
	}
	if err := m.TrashFile(ctx, "outside-token", FileItem{ID: "D2", Folder: true}); err != nil {
		t.Fatalf("an empty folder: %v", err)
	}
	if err := m.TrashFile(ctx, "outside-token", FileItem{ID: "GONE", Stamp: "c1"}); err != nil {
		t.Fatalf("a file that is gone: %v", err)
	}
	if err := m.TrashFile(ctx, "outside-token", FileItem{ID: "F3", Stamp: "c1"}); !errors.Is(err, errOutsideChanged) {
		t.Fatalf("a 412: %v", err)
	}
	// The recycle bin is where DELETE on a drive item puts it; no other
	// request that takes something away is made.
	want(t, rec.writes(), []string{"DELETE /v1.0/me/drive/items/F1", "DELETE /v1.0/me/drive/items/D2", "DELETE /v1.0/me/drive/items/F3"})
}

func TestMicrosoftUploads(t *testing.T) {
	var session *httptest.Server
	var ranges []string
	var got bytes.Buffer
	session = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("the person's credential went to the upload session")
		}
		ranges = append(ranges, r.Header.Get("Content-Range"))
		_, _ = io.Copy(&got, r.Body)
		if got.Len() < 6<<20 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"BIG","name":"big.bin","file":{},"cTag":"cb","size":6291456}`)
	}))
	defer session.Close()
	m, rec := graphStandIn(t, map[string]func(http.ResponseWriter, *http.Request, string){
		"PUT /v1.0/me/drive/root:/new file.txt:/content": func(w http.ResponseWriter, r *http.Request, body string) {
			if body != "hello" || r.URL.Query().Get("@microsoft.graph.conflictBehavior") != "rename" {
				t.Errorf("a new file sent as %q %q", body, r.URL.RawQuery)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":"N1","name":"new file 1.txt","file":{},"cTag":"cn","size":5}`)
		},
		"PUT /v1.0/me/drive/items/D1:/in.txt:/content": answer(`{"id":"N2","name":"in.txt","file":{},"eTag":"en"}`),
		"POST /v1.0/me/drive/items/D1:/big.bin:/createUploadSession": func(w http.ResponseWriter, _ *http.Request, body string) {
			if !strings.Contains(body, `"@microsoft.graph.conflictBehavior":"rename"`) {
				t.Errorf("session opened with %s", body)
			}
			fmt.Fprintf(w, `{"uploadUrl":%q}`, session.URL+"/up/1")
		},
		"GET /v1.0/me/drive/items/F1": answer(`{"id":"F1","name":"a.txt","file":{},"cTag":"c1","eTag":"e1","size":3}`),
		"PUT /v1.0/me/drive/items/F1/content": func(w http.ResponseWriter, r *http.Request, body string) {
			if r.Header.Get("If-Match") != "e1" || r.URL.RawQuery != "" || body != "changed" {
				t.Errorf("a file replaced with %q %q %q", r.Header.Get("If-Match"), r.URL.RawQuery, body)
			}
			_, _ = io.WriteString(w, `{"id":"F1","name":"a.txt","file":{},"cTag":"c2","eTag":"e2","size":7}`)
		},
		"POST /v1.0/me/drive/root/children": func(w http.ResponseWriter, _ *http.Request, body string) {
			var sent map[string]any
			_ = json.Unmarshal([]byte(body), &sent)
			if sent["name"] != "Plans" || sent["folder"] == nil || sent["@microsoft.graph.conflictBehavior"] != "rename" {
				t.Errorf("a folder made with %s", body)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":"D9","name":"Plans","folder":{"childCount":0}}`)
		},
		"GET /v1.0/me/drive/root": answer(`{"id":"ROOT"}`),
		"PATCH /v1.0/me/drive/items/F1": func(w http.ResponseWriter, _ *http.Request, body string) {
			if body != `{"name":"b.txt","parentReference":{"id":"ROOT"}}` {
				t.Errorf("a move sent as %s", body)
			}
			_, _ = io.WriteString(w, `{"id":"F1","name":"b.txt","file":{},"cTag":"c1","eTag":"e3"}`)
		},
	})
	ctx := context.Background()
	it, err := m.CreateFile(ctx, "outside-token", "", "new file.txt", strings.NewReader("hello"), 5)
	if err != nil || it != (FileItem{ID: "N1", Name: "new file 1.txt", Stamp: "cn", Size: 5}) {
		t.Fatalf("a new file: %+v %v", it, err)
	}
	if it, err = m.CreateFile(ctx, "outside-token", "D1", "in.txt", strings.NewReader("x"), 1); err != nil || it.Parent != "D1" || it.Stamp != "en" {
		t.Fatalf("a new file in a folder: %+v %v", it, err)
	}
	// Over 4 MiB: an upload session, in pieces, without the credential.
	big := bytes.Repeat([]byte("0123456789abcdef"), 6<<16)
	if it, err = m.CreateFile(ctx, "outside-token", "D1", "big.bin", bytes.NewReader(big), int64(len(big))); err != nil || it.ID != "BIG" || it.Stamp != "cb" {
		t.Fatalf("a large file: %+v %v", it, err)
	}
	want(t, ranges, []string{"bytes 0-5242879/6291456", "bytes 5242880-6291455/6291456"})
	if !bytes.Equal(got.Bytes(), big) {
		t.Fatal("the large file did not arrive whole")
	}
	// A change: only over the version the bridge knows.
	if _, err = m.UpdateFile(ctx, "outside-token", FileItem{ID: "F1", Stamp: "c0"}, strings.NewReader("changed"), 7); !errors.Is(err, errOutsideChanged) {
		t.Fatalf("a file at another version: %v", err)
	}
	if it, err = m.UpdateFile(ctx, "outside-token", FileItem{ID: "F1", Stamp: "c1"}, strings.NewReader("changed"), 7); err != nil || it.Stamp != "c2" {
		t.Fatalf("a changed file: %+v %v", it, err)
	}
	if it, err = m.CreateFolder(ctx, "outside-token", "", "Plans"); err != nil || it.ID != "D9" || !it.Folder {
		t.Fatalf("a folder: %+v %v", it, err)
	}
	if it, err = m.MoveFile(ctx, "outside-token", FileItem{ID: "F1", Parent: "D1"}, "", "b.txt"); err != nil || it.Name != "b.txt" || it.Parent != "" {
		t.Fatalf("a move: %+v %v", it, err)
	}
	for _, line := range rec.writes() {
		if strings.HasPrefix(line, "DELETE") {
			t.Errorf("a request that takes away: %s", line)
		}
	}
}

func TestMicrosoftEventsAreWrittenFieldByFieldAndNotWithAttendees(t *testing.T) {
	const own = `{"id":"E1","@odata.etag":"W/\"k1\"","subject":"Standup","type":"singleInstance","isOrganizer":true,
		"body":{"contentType":"text","content":"Agenda"},"location":{"displayName":"Room 1"},
		"start":{"dateTime":"2027-01-05T09:00:00.0000000","timeZone":"UTC"},"end":{"dateTime":"2027-01-05T10:00:00.0000000","timeZone":"UTC"},
		"lastModifiedDateTime":"2026-12-01T08:00:00Z","organizer":{"emailAddress":{"address":"ada@example.org"}},"attendees":[]}`
	guests := strings.Replace(strings.Replace(own, `"attendees":[]`, `"attendees":[{"emailAddress":{"address":"alan@example.org"}}]`, 1), `"E1"`, `"E2"`, 1)
	foreign := strings.Replace(strings.Replace(own, `"isOrganizer":true`, `"isOrganizer":false`, 1), `"E1"`, `"E3"`, 1)
	m, rec := graphStandIn(t, map[string]func(http.ResponseWriter, *http.Request, string){
		"GET /v1.0/me/events/E1": answer(own),
		"GET /v1.0/me/events/E2": answer(guests),
		"GET /v1.0/me/events/E3": answer(foreign),
		"PATCH /v1.0/me/events/E1": func(w http.ResponseWriter, r *http.Request, _ string) {
			if r.Header.Get("If-Match") != `W/"k1"` {
				t.Errorf("patched without the version: %q", r.Header.Get("If-Match"))
			}
			_, _ = io.WriteString(w, `{"id":"E1","lastModifiedDateTime":"2026-12-26T09:00:00Z"}`)
		},
		"DELETE /v1.0/me/events/E1": func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(http.StatusNoContent) },
		"POST /v1.0/me/calendars/CAL/events": func(w http.ResponseWriter, _ *http.Request, _ string) {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":"E9","lastModifiedDateTime":"2026-12-26T09:00:01Z"}`)
		},
	})
	ctx := context.Background()
	cal := Calendar{ID: "CAL"}
	start := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)
	ev := Event{ID: "E1", Stamp: "2026-12-01T08:00:00Z", Summary: "Standup, later", Description: "Agenda", Location: "Room 1", Start: start, End: start.Add(time.Hour)}

	// Only the title differs: only the title is sent.
	now, err := m.UpdateEvent(ctx, "outside-token", cal, ev)
	if err != nil || now.Stamp != "2026-12-26T09:00:00Z" {
		t.Fatalf("update: %+v %v", now, err)
	}
	want(t, rec.writes(), []string{`PATCH /v1.0/me/events/E1?$select=id,lastModifiedDateTime {"subject":"Standup, later"}`})
	// Nothing differs: nothing is sent.
	same := ev
	same.Summary = "Standup"
	if now, err = m.UpdateEvent(ctx, "outside-token", cal, same); err != nil || now.Stamp != ev.Stamp || len(rec.writes()) != 1 {
		t.Fatalf("an update without a change: %+v %v %v", now, err, rec.writes())
	}
	// Another version, attendees, somebody else's: never written.
	old := ev
	old.Stamp = "2026-11-01T08:00:00Z"
	if _, err = m.UpdateEvent(ctx, "outside-token", cal, old); !errors.Is(err, errOutsideChanged) {
		t.Fatalf("another version: %v", err)
	}
	for _, id := range []string{"E2", "E3"} {
		shared := ev
		shared.ID = id
		if _, err = m.UpdateEvent(ctx, "outside-token", cal, shared); !errors.Is(err, errReadOnly) {
			t.Fatalf("%s updated: %v", id, err)
		}
		if err = m.DeleteEvent(ctx, "outside-token", cal, Event{ID: id, Stamp: ev.Stamp}); !errors.Is(err, errReadOnly) {
			t.Fatalf("%s deleted: %v", id, err)
		}
	}
	if _, err = m.UpdateEvent(ctx, "outside-token", cal, Event{ID: "GONE", Stamp: "x"}); !errors.Is(err, errOutsideChanged) {
		t.Fatalf("an event that is gone: %v", err)
	}
	invite := ev
	invite.Attendees = []Attendee{{Email: "alan@example.org"}}
	if _, err = m.CreateEvent(ctx, "outside-token", cal, invite); !errors.Is(err, errReadOnly) {
		t.Fatalf("an invitation made: %v", err)
	}
	if len(rec.writes()) != 1 {
		t.Fatalf("written: %v", rec.writes())
	}

	// A new event with all the bridge maps; a series as Graph's pattern.
	series := Event{Summary: "Weekly", Start: time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC), End: time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC),
		Zone: "Europe/Zurich", Recurrence: []string{"RRULE:FREQ=WEEKLY;BYDAY=TU,TH;INTERVAL=2;UNTIL=20270630T215959Z"}}
	made, err := m.CreateEvent(ctx, "outside-token", cal, series)
	if err != nil || made.ID != "E9" || made.Stamp != "2026-12-26T09:00:01Z" {
		t.Fatalf("create: %+v %v", made, err)
	}
	var sent map[string]any
	_ = json.Unmarshal([]byte(strings.SplitN(rec.writes()[1], " ", 3)[2]), &sent)
	wantSent := map[string]any{
		"subject": "Weekly", "body": map[string]any{"contentType": "text", "content": ""}, "location": map[string]any{"displayName": ""},
		"isAllDay": false,
		"start":    map[string]any{"dateTime": "2027-01-05T10:00:00", "timeZone": "Europe/Zurich"},
		"end":      map[string]any{"dateTime": "2027-01-05T11:00:00", "timeZone": "Europe/Zurich"},
		"recurrence": map[string]any{
			"pattern": map[string]any{"type": "weekly", "interval": float64(2), "daysOfWeek": []any{"tuesday", "thursday"}, "firstDayOfWeek": "sunday"},
			"range":   map[string]any{"type": "endDate", "startDate": "2027-01-05", "endDate": "2027-06-30", "recurrenceTimeZone": "Europe/Zurich"},
		},
	}
	if !reflect.DeepEqual(sent, wantSent) {
		t.Fatalf("the event sent:\n%v\nwant\n%v", sent, wantSent)
	}
	// A series Graph has no master for is not sent as another one.
	series.Recurrence = append(series.Recurrence, "EXDATE:20270107T090000Z")
	if _, err = m.CreateEvent(ctx, "outside-token", cal, series); !errors.Is(err, errUnsendable) {
		t.Fatalf("a series with a day taken out: %v", err)
	}
	if err = m.DeleteEvent(ctx, "outside-token", cal, Event{ID: "E1", Stamp: ev.Stamp}); err != nil {
		t.Fatal(err)
	}
	if last := rec.writes()[len(rec.writes())-1]; last != "DELETE /v1.0/me/events/E1" {
		t.Fatalf("deleted with %s", last)
	}
}

// Every rule graphRule writes is read back as the pattern it came from.
func TestGraphRecurrenceGoesThereAndBack(t *testing.T) {
	start := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)
	for _, rule := range []string{
		"RRULE:FREQ=DAILY;INTERVAL=3;COUNT=5",
		"RRULE:FREQ=WEEKLY;BYDAY=MO,WE;WKST=MO",
		"RRULE:FREQ=MONTHLY;BYMONTHDAY=15",
		"RRULE:FREQ=MONTHLY;BYDAY=2TU",
		"RRULE:FREQ=MONTHLY;BYDAY=MO,TU,WE,TH,FR;BYSETPOS=-1",
		"RRULE:FREQ=YEARLY;BYMONTH=3;BYMONTHDAY=14",
		"RRULE:FREQ=YEARLY;BYMONTH=11;BYDAY=4TH",
	} {
		rec, err := graphRecurrenceOf(Event{Start: start, End: start.Add(time.Hour), Recurrence: []string{rule}})
		if err != nil {
			t.Errorf("%s: %v", rule, err)
			continue
		}
		encoded, _ := json.Marshal(rec)
		var back graphRecurrence
		if err := json.Unmarshal(encoded, &back); err != nil {
			t.Fatal(err)
		}
		if got := graphRule(&back, false, ""); !sameRules([]string{got}, []string{rule}) {
			t.Errorf("%s came back as %s (%s)", rule, got, encoded)
		}
	}
	for _, rule := range []string{"RRULE:FREQ=HOURLY", "RRULE:FREQ=MONTHLY;BYMONTHDAY=1,15", "RRULE:FREQ=YEARLY;BYWEEKNO=20", "RRULE:FREQ=MONTHLY;BYDAY=5MO"} {
		if _, err := graphRecurrenceOf(Event{Start: start, Recurrence: []string{rule}}); !errors.Is(err, errUnsendable) {
			t.Errorf("%s: %v", rule, err)
		}
	}
}

func TestMicrosoftContactsAreWrittenFieldByField(t *testing.T) {
	m, rec := graphStandIn(t, map[string]func(http.ResponseWriter, *http.Request, string){
		"GET /v1.0/me/contacts/C1": answer(`{"id":"C1","@odata.etag":"W/\"k1\"","displayName":"Grace Hopper","givenName":"Grace","surname":"Hopper",
			"emailAddresses":[{"address":"grace@example.org","name":"Grace"}],"mobilePhone":"+1 555 0100","companyName":"Navy",
			"lastModifiedDateTime":"2026-12-01T08:00:00Z"}`),
		"PATCH /v1.0/me/contacts/C1": answer(`{"id":"C1","lastModifiedDateTime":"2026-12-26T09:00:00Z"}`),
		"DELETE /v1.0/me/contacts/C1": func(w http.ResponseWriter, r *http.Request, _ string) {
			if r.Header.Get("If-Match") != `W/"k1"` {
				t.Errorf("deleted without the version")
			}
			w.WriteHeader(http.StatusNoContent)
		},
		"POST /v1.0/me/contacts": func(w http.ResponseWriter, _ *http.Request, _ string) {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":"C9","lastModifiedDateTime":"2026-12-26T09:00:01Z"}`)
		},
	})
	ctx := context.Background()
	c := Contact{ID: "C1", Stamp: "2026-12-01T08:00:00Z", FullName: "Grace Hopper", Given: "Grace", Family: "Hopper",
		Emails: []Typed{{Value: "grace@example.org"}}, Phones: []Typed{{Type: "cell", Value: "+1 555 0100"}, {Type: "work", Value: "+1 555 0101"}},
		Company: "Navy"}
	now, err := m.UpdateContact(ctx, "outside-token", c)
	if err != nil || now.Stamp != "2026-12-26T09:00:00Z" {
		t.Fatalf("update: %+v %v", now, err)
	}
	// The phones differ, so the phones are sent: not the name, not the
	// addresses, not the emails with the names Graph keeps beside them.
	want(t, rec.writes(), []string{`PATCH /v1.0/me/contacts/C1?$select=id,lastModifiedDateTime {"businessPhones":["+1 555 0101"],"homePhones":[],"mobilePhone":"+1 555 0100"}`})
	c.Stamp = "2026-11-01T08:00:00Z"
	if _, err = m.UpdateContact(ctx, "outside-token", c); !errors.Is(err, errOutsideChanged) {
		t.Fatalf("another version: %v", err)
	}
	if err = m.DeleteContact(ctx, "outside-token", c); !errors.Is(err, errOutsideChanged) {
		t.Fatalf("another version deleted: %v", err)
	}
	c.Stamp = "2026-12-01T08:00:00Z"
	if err = m.DeleteContact(ctx, "outside-token", c); err != nil {
		t.Fatal(err)
	}
	made, err := m.CreateContact(ctx, "outside-token", Contact{FullName: "Emmy Noether", Given: "Emmy", Family: "Noether", Birthday: "1882-03-23",
		Addresses: []Address{{Type: "home", City: "Erlangen"}}})
	if err != nil || made.ID != "C9" || made.Stamp == "" {
		t.Fatalf("create: %+v %v", made, err)
	}
	last := rec.writes()[len(rec.writes())-1]
	for _, part := range []string{`"displayName":"Emmy Noether"`, `"surname":"Noether"`, `"birthday":"1882-03-23T11:59:00Z"`, `"homeAddress":{"city":"Erlangen"`} {
		if !strings.Contains(last, part) {
			t.Errorf("the contact sent lacks %s: %s", part, last)
		}
	}
	if strings.Contains(last, "businessAddress") {
		t.Errorf("an address nobody gave was sent: %s", last)
	}
}

func TestGoogleTrashesWithAPatchAndNeverDeletes(t *testing.T) {
	g, rec := googleStandIn(t, map[string]func(http.ResponseWriter, *http.Request, string){
		"GET /drive/v3/files/F1":   answer(`{"id":"F1","name":"a.txt","mimeType":"text/plain","parents":["ROOT"],"md5Checksum":"m1","size":"3"}`),
		"PATCH /drive/v3/files/F1": answer(`{"id":"F1","trashed":true}`),
		"GET /drive/v3/files/D1":   answer(`{"id":"D1","name":"Work","mimeType":"application/vnd.google-apps.folder","parents":["ROOT"]}`),
		"GET /drive/v3/files/D2":   answer(`{"id":"D2","name":"Empty","mimeType":"application/vnd.google-apps.folder","parents":["ROOT"]}`),
		"PATCH /drive/v3/files/D2": answer(`{"id":"D2","trashed":true}`),
		"GET /drive/v3/files/T1":   answer(`{"id":"T1","name":"old.txt","mimeType":"text/plain","trashed":true,"md5Checksum":"m1"}`),
		"GET /drive/v3/files": func(w http.ResponseWriter, r *http.Request, _ string) {
			if r.URL.Query().Get("q") == "'D1' in parents and trashed = false" {
				_, _ = io.WriteString(w, `{"files":[{"id":"F1"}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"files":[]}`)
		},
	})
	ctx := context.Background()
	if err := g.TrashFile(ctx, "outside-token", FileItem{ID: "F1", Stamp: "m0"}); !errors.Is(err, errOutsideChanged) {
		t.Fatalf("a changed file: %v", err)
	}
	if len(rec.writes()) != 0 {
		t.Fatalf("a changed file was written: %v", rec.writes())
	}
	if err := g.TrashFile(ctx, "outside-token", FileItem{ID: "F1", Stamp: "m1"}); err != nil {
		t.Fatal(err)
	}
	if err := g.TrashFile(ctx, "outside-token", FileItem{ID: "D1", Folder: true}); !errors.Is(err, errOutsideChanged) {
		t.Fatalf("a folder with files in it: %v", err)
	}
	if err := g.TrashFile(ctx, "outside-token", FileItem{ID: "D2", Folder: true}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"T1", "GONE"} {
		if err := g.TrashFile(ctx, "outside-token", FileItem{ID: id, Stamp: "m1"}); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	// Into the trash: a PATCH that says so. DELETE files/{id} would skip
	// the trash, and is never sent.
	want(t, rec.writes(), []string{
		`PATCH /drive/v3/files/F1?fields=id,trashed {"trashed":true}`,
		`PATCH /drive/v3/files/D2?fields=id,trashed {"trashed":true}`,
	})
}

func TestGoogleUploads(t *testing.T) {
	var base string
	var sessions []string
	g, rec := googleStandIn(t, map[string]func(http.ResponseWriter, *http.Request, string){
		"POST /upload/drive/v3/files": func(w http.ResponseWriter, r *http.Request, body string) {
			if r.URL.Query().Get("uploadType") != "resumable" || r.Header.Get("X-Upload-Content-Length") != "5" || body != `{"name":"new.txt","parents":["D1"]}` {
				t.Errorf("an upload opened with %q %q %s", r.URL.RawQuery, r.Header.Get("X-Upload-Content-Length"), body)
			}
			w.Header().Set("Location", base+"/upload/drive/v3/session/1")
		},
		"PUT /upload/drive/v3/session/1": func(w http.ResponseWriter, _ *http.Request, body string) {
			sessions = append(sessions, body)
			_, _ = io.WriteString(w, `{"id":"N1","name":"new.txt","mimeType":"text/plain","parents":["D1"],"md5Checksum":"mn","size":"5"}`)
		},
		"POST /drive/v3/files": func(w http.ResponseWriter, _ *http.Request, body string) {
			if strings.Contains(body, "folder") {
				_, _ = io.WriteString(w, `{"id":"D9","name":"Plans","mimeType":"application/vnd.google-apps.folder","parents":["ROOT"]}`)
				return
			}
			_, _ = io.WriteString(w, `{"id":"N0","name":"empty.txt","mimeType":"application/octet-stream","parents":["ROOT"],"md5Checksum":"d41d","size":"0"}`)
		},
		"GET /drive/v3/files/F1": answer(`{"id":"F1","name":"a.txt","mimeType":"text/plain","parents":["D1"],"md5Checksum":"m1","size":"3"}`),
		"GET /drive/v3/files/G1": answer(`{"id":"G1","name":"Report","mimeType":"application/vnd.google-apps.document","parents":["ROOT"],"modifiedTime":"2026-12-01T08:00:00Z"}`),
		"PATCH /upload/drive/v3/files/F1": func(w http.ResponseWriter, _ *http.Request, _ string) {
			w.Header().Set("Location", base+"/upload/drive/v3/session/2")
		},
		"PUT /upload/drive/v3/session/2": func(w http.ResponseWriter, _ *http.Request, body string) {
			sessions = append(sessions, body)
			_, _ = io.WriteString(w, `{"id":"F1","name":"a.txt","mimeType":"text/plain","parents":["D1"],"md5Checksum":"m2","size":"7"}`)
		},
		"PATCH /drive/v3/files/F1": func(w http.ResponseWriter, r *http.Request, body string) {
			q := r.URL.Query()
			if q.Get("addParents") != "root" || q.Get("removeParents") != "D1" || body != `{"name":"b.txt"}` {
				t.Errorf("a move sent as %q %s", r.URL.RawQuery, body)
			}
			_, _ = io.WriteString(w, `{"id":"F1","name":"b.txt","mimeType":"text/plain","parents":["ROOT"],"md5Checksum":"m2"}`)
		},
	})
	base = strings.TrimSuffix(g.drive, "/drive/v3")
	ctx := context.Background()
	it, err := g.CreateFile(ctx, "outside-token", "D1", "new.txt", strings.NewReader("hello"), 5)
	if err != nil || it != (FileItem{ID: "N1", Name: "new.txt", Parent: "D1", Stamp: "mn", Size: 5}) {
		t.Fatalf("a new file: %+v %v", it, err)
	}
	if it, err = g.CreateFile(ctx, "outside-token", "", "empty.txt", strings.NewReader(""), 0); err != nil || it.ID != "N0" {
		t.Fatalf("an empty file: %+v %v", it, err)
	}
	if _, err = g.UpdateFile(ctx, "outside-token", FileItem{ID: "F1", Stamp: "m0"}, strings.NewReader("changed"), 7); !errors.Is(err, errOutsideChanged) {
		t.Fatalf("a file at another version: %v", err)
	}
	// One of Google's own documents is never written over.
	if _, err = g.UpdateFile(ctx, "outside-token", FileItem{ID: "G1", Stamp: "2026-12-01T08:00:00Z"}, strings.NewReader("docx"), 4); !errors.Is(err, errReadOnly) {
		t.Fatalf("a document of Google's own: %v", err)
	}
	if it, err = g.UpdateFile(ctx, "outside-token", FileItem{ID: "F1", Stamp: "m1", Parent: "D1"}, strings.NewReader("changed"), 7); err != nil || it.Stamp != "m2" {
		t.Fatalf("a changed file: %+v %v", it, err)
	}
	want(t, sessions, []string{"hello", "changed"})
	if it, err = g.CreateFolder(ctx, "outside-token", "", "Plans"); err != nil || it.ID != "D9" || !it.Folder {
		t.Fatalf("a folder: %+v %v", it, err)
	}
	if it, err = g.MoveFile(ctx, "outside-token", FileItem{ID: "F1", Parent: "D1"}, "", "b.txt"); err != nil || it.Name != "b.txt" {
		t.Fatalf("a move: %+v %v", it, err)
	}
	for _, line := range rec.writes() {
		if strings.HasPrefix(line, "DELETE") {
			t.Errorf("a request that deletes: %s", line)
		}
	}
}

func TestGoogleEventsAreWrittenFieldByFieldAndNotWithAttendees(t *testing.T) {
	const own = `{"id":"E1","etag":"\"g1\"","status":"confirmed","summary":"Standup","description":"<b>Agenda</b>","location":"Room 1",
		"start":{"dateTime":"2027-01-05T10:00:00+01:00","timeZone":"Europe/Zurich"},"end":{"dateTime":"2027-01-05T11:00:00+01:00","timeZone":"Europe/Zurich"},
		"updated":"2026-12-01T08:00:00.000Z","organizer":{"email":"ada@example.org","self":true}}`
	guests := strings.Replace(strings.Replace(own, `"status"`, `"attendees":[{"email":"alan@example.org"}],"status"`, 1), `"E1"`, `"E2"`, 1)
	foreign := strings.Replace(strings.Replace(own, `,"self":true`, ``, 1), `"E1"`, `"E3"`, 1)
	g, rec := googleStandIn(t, map[string]func(http.ResponseWriter, *http.Request, string){
		"GET /calendar/v3/calendars/ada@example.org/events/E1": answer(own),
		"GET /calendar/v3/calendars/ada@example.org/events/E2": answer(guests),
		"GET /calendar/v3/calendars/ada@example.org/events/E3": answer(foreign),
		"PATCH /calendar/v3/calendars/ada@example.org/events/E1": func(w http.ResponseWriter, r *http.Request, _ string) {
			if r.Header.Get("If-Match") != `"g1"` {
				t.Errorf("patched without the version: %q", r.Header.Get("If-Match"))
			}
			_, _ = io.WriteString(w, `{"id":"E1","updated":"2026-12-26T09:00:00.000Z"}`)
		},
		"DELETE /calendar/v3/calendars/ada@example.org/events/E1": func(w http.ResponseWriter, _ *http.Request, _ string) {
			w.WriteHeader(http.StatusNoContent)
		},
		"POST /calendar/v3/calendars/ada@example.org/events": answer(`{"id":"E9","updated":"2026-12-26T09:00:01.000Z"}`),
	})
	ctx := context.Background()
	cal := Calendar{ID: "ada@example.org"}
	start := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)
	ev := Event{ID: "E1", Stamp: "2026-12-01T08:00:00.000Z", Summary: "Standup", Description: "Agenda", Location: "Room 2", Start: start, End: start.Add(time.Hour)}
	// The place differs: the place is sent, and not the description, whose
	// markup Calendar keeps.
	now, err := g.UpdateEvent(ctx, "outside-token", cal, ev)
	if err != nil || now.Stamp != "2026-12-26T09:00:00.000Z" {
		t.Fatalf("update: %+v %v", now, err)
	}
	want(t, rec.writes(), []string{`PATCH /calendar/v3/calendars/ada@example.org/events/E1?sendUpdates=none {"location":"Room 2"}`})
	for _, id := range []string{"E2", "E3"} {
		shared := ev
		shared.ID = id
		if _, err = g.UpdateEvent(ctx, "outside-token", cal, shared); !errors.Is(err, errReadOnly) {
			t.Fatalf("%s updated: %v", id, err)
		}
		if err = g.DeleteEvent(ctx, "outside-token", cal, Event{ID: id, Stamp: ev.Stamp}); !errors.Is(err, errReadOnly) {
			t.Fatalf("%s deleted: %v", id, err)
		}
	}
	old := ev
	old.Stamp = "2026-11-01T08:00:00.000Z"
	if _, err = g.UpdateEvent(ctx, "outside-token", cal, old); !errors.Is(err, errOutsideChanged) {
		t.Fatalf("another version: %v", err)
	}
	if len(rec.writes()) != 1 {
		t.Fatalf("written: %v", rec.writes())
	}
	// All day now: the time is sent, with the hour taken out.
	day := ev
	day.Location, day.AllDay = "Room 1", true
	day.Start, day.End = time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 6, 0, 0, 0, 0, time.UTC)
	if _, err = g.UpdateEvent(ctx, "outside-token", cal, day); err != nil {
		t.Fatal(err)
	}
	if got := rec.writes()[1]; got != `PATCH /calendar/v3/calendars/ada@example.org/events/E1?sendUpdates=none {"end":{"date":"2027-01-06","dateTime":null,"timeZone":null},"start":{"date":"2027-01-05","dateTime":null,"timeZone":null}}` {
		t.Fatalf("all day sent as %s", got)
	}
	made, err := g.CreateEvent(ctx, "outside-token", cal, Event{Summary: "Weekly", Start: start, End: start.Add(time.Hour), Zone: "Europe/Zurich",
		Recurrence: []string{"RRULE:FREQ=WEEKLY;BYDAY=TU", "EXDATE;TZID=Europe/Zurich:20270112T100000"}})
	if err != nil || made.ID != "E9" || made.Stamp != "2026-12-26T09:00:01.000Z" {
		t.Fatalf("create: %+v %v", made, err)
	}
	if got := rec.writes()[2]; got != `POST /calendar/v3/calendars/ada@example.org/events?sendUpdates=none {"description":"","end":{"dateTime":"2027-01-05T11:00:00+01:00","timeZone":"Europe/Zurich"},"location":"","recurrence":["RRULE:FREQ=WEEKLY;BYDAY=TU","EXDATE;TZID=Europe/Zurich:20270112T100000"],"start":{"dateTime":"2027-01-05T10:00:00+01:00","timeZone":"Europe/Zurich"},"summary":"Weekly"}` {
		t.Fatalf("created with %s", got)
	}
	if err = g.DeleteEvent(ctx, "outside-token", cal, Event{ID: "E1", Stamp: ev.Stamp}); err != nil {
		t.Fatal(err)
	}
	if got := rec.writes()[3]; got != "DELETE /calendar/v3/calendars/ada@example.org/events/E1?sendUpdates=none" {
		t.Fatalf("deleted with %s", got)
	}
	if err = g.DeleteEvent(ctx, "outside-token", cal, Event{ID: "GONE", Stamp: "x"}); err != nil {
		t.Fatalf("an event that is gone: %v", err)
	}
}

func TestGoogleContactsAreWrittenFieldByField(t *testing.T) {
	g, rec := googleStandIn(t, map[string]func(http.ResponseWriter, *http.Request, string){
		"GET /v1/people/c1": func(w http.ResponseWriter, r *http.Request, _ string) {
			if r.URL.Query().Get("personFields") != googlePersonFields {
				t.Errorf("read with other fields than a listing: %q", r.URL.RawQuery)
			}
			_, _ = io.WriteString(w, `{"resourceName":"people/c1","etag":"%EgUB","metadata":{"sources":[{"type":"CONTACT","id":"1","etag":"#s1"}]},
				"names":[{"displayName":"Grace Hopper","givenName":"Grace","familyName":"Hopper"}],
				"emailAddresses":[{"value":"grace@example.org","type":"other"}],"organizations":[{"name":"Navy"}]}`)
		},
		"PATCH /v1/people/c1:updateContact":  answer(`{"resourceName":"people/c1","etag":"%EgUC"}`),
		"DELETE /v1/people/c1:deleteContact": answer(`{}`),
		"POST /v1/people:createContact":      answer(`{"resourceName":"people/c9","etag":"%EgUX"}`),
	})
	ctx := context.Background()
	c := Contact{ID: "people/c1", Stamp: "%EgUB", FullName: "Grace Hopper", Given: "Grace", Family: "Hopper",
		Emails: []Typed{{Value: "grace@example.org"}}, Company: "Navy", Title: "Rear Admiral"}
	now, err := g.UpdateContact(ctx, "outside-token", c)
	if err != nil || now.Stamp != "%EgUC" {
		t.Fatalf("update: %+v %v", now, err)
	}
	// The organization differs: it alone is named to People, with the
	// version the contact is at. The email's type, which the home does not
	// keep, is no change.
	want(t, rec.writes(), []string{`PATCH /v1/people/c1:updateContact?personFields=names%2CemailAddresses%2CphoneNumbers%2Caddresses%2Corganizations%2Cbirthdays%2Cbiographies%2Cmetadata&updatePersonFields=organizations ` +
		`{"etag":"%EgUB","metadata":{"sources":[{"type":"CONTACT","id":"1","etag":"#s1"}]},"organizations":[{"department":"","name":"Navy","title":"Rear Admiral"}]}`})
	c.Stamp = "%old"
	if _, err = g.UpdateContact(ctx, "outside-token", c); !errors.Is(err, errOutsideChanged) {
		t.Fatalf("another version: %v", err)
	}
	if err = g.DeleteContact(ctx, "outside-token", c); !errors.Is(err, errOutsideChanged) {
		t.Fatalf("another version deleted: %v", err)
	}
	c.Stamp = "%EgUB"
	if err = g.DeleteContact(ctx, "outside-token", c); err != nil {
		t.Fatal(err)
	}
	if got := rec.writes()[1]; got != "DELETE /v1/people/c1:deleteContact" {
		t.Fatalf("deleted with %s", got)
	}
	made, err := g.CreateContact(ctx, "outside-token", Contact{FullName: "Emmy Noether", Given: "Emmy", Family: "Noether", Birthday: "--03-23",
		Phones: []Typed{{Type: "cell", Value: "+49 1"}}})
	if err != nil || made.ID != "people/c9" || made.Stamp != "%EgUX" {
		t.Fatalf("create: %+v %v", made, err)
	}
	last := rec.writes()[2]
	for _, part := range []string{`"names":[{"familyName":"Noether","givenName":"Emmy","middleName":""}]`, `"birthdays":[{"date":{"day":23,"month":3}}]`, `"phoneNumbers":[{"type":"mobile","value":"+49 1"}]`} {
		if !strings.Contains(last, part) {
			t.Errorf("the contact sent lacks %s: %s", part, last)
		}
	}
	if _, err = g.UpdateContact(ctx, "outside-token", Contact{ID: "otherContacts/x", Stamp: "s"}); err == nil {
		t.Fatal("a name that is none of People's was asked for")
	}
}

// The whole way out: a file made in the home reaches Graph, and the round
// after it has nothing to do.
func TestMicrosoftFilesGoOutwardAndDoNotComeBack(t *testing.T) {
	var base string
	uploaded := false
	m, rec := graphStandIn(t, map[string]func(http.ResponseWriter, *http.Request, string){
		"GET /v1.0/me/drive/root/delta": func(w http.ResponseWriter, _ *http.Request, _ string) {
			items := `{"id":"ROOT","root":{},"folder":{}}`
			if uploaded {
				items += `,{"id":"N1","name":"made here.txt","file":{},"size":9,"cTag":"cn","parentReference":{"id":"ROOT","path":"/drive/root:"}}`
			}
			fmt.Fprintf(w, `{"value":[%s],"@odata.deltaLink":"%s/me/drive/root/delta?token=later"}`, items, base)
		},
		"PUT /v1.0/me/drive/root:/made here.txt:/content": func(w http.ResponseWriter, _ *http.Request, body string) {
			uploaded = body == "made here"
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":"N1","name":"made here.txt","file":{},"size":9,"cTag":"cn"}`)
		},
	})
	base = m.base
	r := newRig(t, Files)
	r.engine.Driver = m
	r.liaison.creds = map[string]Credential{"ada": {Token: "outside-token", Scopes: []string{"Files.ReadWrite"}, Both: []Kind{Files}}}
	r.round(t)
	r.home.write("ada", "OneDrive/made here.txt", "made here")
	r.round(t)
	if !uploaded || len(rec.writes()) != 1 {
		t.Fatalf("written to Graph: %v", rec.writes())
	}
	r.home.forget()
	r.round(t)
	if len(rec.writes()) != 1 || r.home.writesAtHome() != 0 {
		t.Fatalf("the file bounced: %v %v", rec.writes(), r.home.requests)
	}
	if rep := r.liaison.last(t, "ada", Files); !rep.OK || rep.Items != 1 || rep.Detail != "" {
		t.Fatalf("report %+v", rep)
	}
	// With the read scope alone the kind goes one way, and says so.
	r.liaison.creds["ada"] = Credential{Token: "outside-token", Scopes: []string{"Files.Read"}, Both: []Kind{Files}}
	r.home.write("ada", "OneDrive/second.txt", "not sent")
	r.round(t)
	if rep := r.liaison.last(t, "ada", Files); len(rec.writes()) != 1 || !rep.OK || !strings.Contains(rep.Detail, "allow changes to your files") {
		t.Fatalf("one way: %v %+v", rec.writes(), rep)
	}
}
