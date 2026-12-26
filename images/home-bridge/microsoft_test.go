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
	"sync"
	"testing"
	"time"
)

// fakeGraph is Microsoft Graph as far as the bridge asks it.
type fakeGraph struct {
	mu       sync.Mutex
	srv      *httptest.Server
	content  *httptest.Server // the other host file content comes from
	requests []string
	routes   map[string]func(w http.ResponseWriter, r *http.Request)
	waits    []time.Duration
}

func newFakeGraph(t *testing.T) (*fakeGraph, *Microsoft) {
	t.Helper()
	g := &fakeGraph{routes: map[string]func(http.ResponseWriter, *http.Request){}}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.requests = append(g.requests, r.Method+" "+r.URL.RequestURI())
		route := g.routes[r.URL.Path]
		g.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer outside-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if route == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		route(w, r)
	}))
	t.Cleanup(g.srv.Close)
	g.content = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("the person's credential went to the content host")
		}
		if r.URL.Query().Get("tempauth") != "yes" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, "content of "+strings.TrimPrefix(r.URL.Path, "/dl/"))
	}))
	t.Cleanup(g.content.Close)
	m := newMicrosoft()
	m.base = g.srv.URL + "/v1.0"
	m.api.Sleep = func(_ context.Context, d time.Duration) error {
		g.waits = append(g.waits, d)
		return nil
	}
	return g, m
}

func (g *fakeGraph) json(path, body string) {
	g.routes[path] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}
}

func TestMicrosoftGranted(t *testing.T) {
	m := newMicrosoft()
	for _, c := range []struct {
		kind   Kind
		scopes []string
		ok     bool
	}{
		{Files, nil, true},
		{Files, []string{"Files.Read"}, true},
		{Files, []string{"https://graph.microsoft.com/Files.Read.All"}, true},
		{Files, []string{"files.readwrite"}, true},
		{Files, []string{"Calendars.Read", "Contacts.Read", "offline_access"}, false},
		{Files, []string{"Files.Read.Selected"}, false},
		{Calendars, []string{"Calendars.ReadWrite"}, true},
		{Contacts, []string{"https://graph.microsoft.com/Contacts.Read"}, true},
		{Contacts, []string{"User.Read"}, false},
	} {
		if got := m.Granted(c.kind, c.scopes); got != c.ok {
			t.Errorf("Granted(%s, %v) = %v", c.kind, c.scopes, got)
		}
	}
}

func TestMicrosoftDeltaPagesAndComesBack(t *testing.T) {
	g, m := newFakeGraph(t)
	base := g.srv.URL + "/v1.0"
	calls := 0
	g.routes["/v1.0/me/drive/root/delta"] = func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.URL.Query().Get("token") {
		case "":
			if calls == 1 {
				// Graph asks to be left alone for a moment first.
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			fmt.Fprintf(w, `{"value":[
				{"id":"ROOT","name":"root","root":{},"folder":{"childCount":3}},
				{"id":"D1","name":"Work","folder":{"childCount":1},"parentReference":{"id":"ROOT","path":"/drive/root:"}},
				{"id":"F1","name":"a.txt","file":{},"size":5,"cTag":"c1","eTag":"e1","parentReference":{"id":"D1","path":"/drive/root:/Work"}}
			],"@odata.nextLink":"%s/me/drive/root/delta?token=page2"}`, base)
		case "page2":
			fmt.Fprintf(w, `{"value":[
				{"id":"F2","name":"top.txt","file":{},"size":7,"eTag":"e2","parentReference":{"id":"ROOT"}},
				{"id":"N1","name":"Notebook","package":{"type":"oneNote"},"folder":{},"parentReference":{"id":"ROOT","path":"/drive/root:"}},
				{"id":"X1","name":"neither","parentReference":{"id":"ROOT","path":"/drive/root:"}},
				{"id":"G1","deleted":{"state":"deleted"}}
			],"@odata.deltaLink":"%s/me/drive/root/delta?token=later"}`, base)
		case "later":
			fmt.Fprintf(w, `{"value":[{"id":"F1","deleted":{}}],"@odata.deltaLink":"%s/me/drive/root/delta?token=latest"}`, base)
		case "stale":
			w.WriteHeader(http.StatusGone)
			_, _ = io.WriteString(w, `{"error":{"code":"resyncRequired"}}`)
		}
	}
	listing, err := m.Files(context.Background(), "outside-token", "")
	if err != nil {
		t.Fatal(err)
	}
	if !listing.Full || listing.Cursor != base+"/me/drive/root/delta?token=later" {
		t.Fatalf("listing %+v", listing)
	}
	wantItems := []FileItem{
		{ID: "D1", Name: "Work", Folder: true, Size: -1},
		{ID: "F1", Name: "a.txt", Parent: "D1", Stamp: "c1", Size: 5},
		{ID: "F2", Name: "top.txt", Stamp: "e2", Size: 7},
		{ID: "G1", Deleted: true},
	}
	if fmt.Sprint(listing.Items) != fmt.Sprint(wantItems) {
		t.Fatalf("items\n%+v\nwant\n%+v", listing.Items, wantItems)
	}
	if len(g.waits) != 1 || g.waits[0] != 7*time.Second {
		t.Fatalf("Retry-After was not honored: %v", g.waits)
	}

	// Coming back with the address Graph gave.
	listing, err = m.Files(context.Background(), "outside-token", listing.Cursor)
	if err != nil || listing.Full || len(listing.Items) != 1 || !listing.Items[0].Deleted || !strings.HasSuffix(listing.Cursor, "token=latest") {
		t.Fatalf("incremental %+v %v", listing, err)
	}

	// An address Graph has let go of: the drive is read from the start.
	calls = 5
	listing, err = m.Files(context.Background(), "outside-token", base+"/me/drive/root/delta?token=stale")
	if err != nil || !listing.Full || len(listing.Items) != 4 {
		t.Fatalf("resync %+v %v", listing, err)
	}

	// A cursor that is not Graph's address is not asked.
	g.requests = nil
	listing, err = m.Files(context.Background(), "outside-token", "https://evil.example/delta")
	if err != nil || !listing.Full {
		t.Fatalf("foreign cursor %+v %v", listing, err)
	}
	for _, r := range g.requests {
		if strings.Contains(r, "evil") {
			t.Fatalf("asked %s", r)
		}
	}
}

func TestMicrosoftDeltaRefusesANextPageElsewhere(t *testing.T) {
	g, m := newFakeGraph(t)
	g.json("/v1.0/me/drive/root/delta", `{"value":[],"@odata.nextLink":"https://elsewhere.example/delta"}`)
	if _, err := m.Files(context.Background(), "outside-token", ""); err == nil {
		t.Fatal("a next page at another host was followed")
	}
}

func TestMicrosoftDownloadFollowsTheRedirectWithoutTheCredential(t *testing.T) {
	g, m := newFakeGraph(t)
	g.routes["/v1.0/me/drive/items/F1/content"] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", g.content.URL+"/dl/F1?tempauth=yes")
		w.WriteHeader(http.StatusFound)
	}
	g.routes["/v1.0/me/drive/items/BAD/content"] = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}
	g.routes["/v1.0/me/drive/items/DOWN/content"] = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}
	body, length, err := m.Download(context.Background(), "outside-token", FileItem{ID: "F1"})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(body)
	_ = body.Close()
	if string(got) != "content of F1" || length != int64(len(got)) {
		t.Fatalf("%q (%d)", got, length)
	}
	if _, _, err := m.Download(context.Background(), "outside-token", FileItem{ID: "BAD"}); !errors.Is(err, errUnavailable) {
		t.Fatalf("a refused file came as %v", err)
	}
	if _, _, err := m.Download(context.Background(), "outside-token", FileItem{ID: "DOWN"}); err == nil || errors.Is(err, errUnavailable) || statusOf(err) != 500 {
		t.Fatalf("an outage came as %v", err)
	}
}

func TestMicrosoftEvents(t *testing.T) {
	g, m := newFakeGraph(t)
	base := g.srv.URL + "/v1.0"
	g.json("/v1.0/me/calendars", fmt.Sprintf(`{"value":[{"id":"CAL=1","name":"Calendar"}],"@odata.nextLink":"%s/me/calendars2"}`, base))
	g.json("/v1.0/me/calendars2", `{"value":[{"id":"CAL2","name":"Team"}]}`)
	g.routes["/v1.0/me/calendars/CAL=1/events"] = func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Prefer") != `outlook.body-content-type="text"` || !strings.Contains(r.URL.RawQuery, "select=id,subject") {
			t.Errorf("events asked with %q %q", r.Header.Get("Prefer"), r.URL.RawQuery)
		}
		_, _ = io.WriteString(w, `{"value":[
		{"id":"E1","subject":"Weekly","type":"seriesMaster","body":{"contentType":"text","content":"Agenda\r\n"},
		 "location":{"displayName":"Room 1"},
		 "start":{"dateTime":"2027-01-05T09:00:00.0000000","timeZone":"UTC"},
		 "end":{"dateTime":"2027-01-05T10:00:00.0000000","timeZone":"UTC"},
		 "originalStartTimeZone":"W. Europe Standard Time","lastModifiedDateTime":"2026-12-01T08:00:00Z",
		 "organizer":{"emailAddress":{"name":"Grace","address":"grace@example.org"}},
		 "attendees":[{"type":"required","emailAddress":{"name":"Alan","address":"alan@example.org"}}],
		 "recurrence":{"pattern":{"type":"weekly","interval":2,"daysOfWeek":["tuesday","thursday"],"firstDayOfWeek":"monday"},
		               "range":{"type":"endDate","startDate":"2027-01-05","endDate":"2027-06-30","recurrenceTimeZone":"W. Europe Standard Time"}}},
		{"id":"E2","subject":"Holiday","type":"singleInstance","isAllDay":true,"isCancelled":true,
		 "body":{"contentType":"html","content":"<p>Out</p>"},
		 "start":{"dateTime":"2027-02-01T00:00:00.0000000","timeZone":"UTC"},
		 "end":{"dateTime":"2027-02-03T00:00:00.0000000","timeZone":"UTC"},"lastModifiedDateTime":"2026-12-02T08:00:00Z"},
		{"id":"E3","subject":"Changed occurrence","type":"exception",
		 "start":{"dateTime":"2027-01-12T11:00:00.0000000","timeZone":"UTC"},"end":{"dateTime":"2027-01-12T12:00:00.0000000","timeZone":"UTC"}},
		{"id":"E4","subject":"In Pacific time","type":"singleInstance",
		 "start":{"dateTime":"2027-01-05T09:00:00.0000000","timeZone":"Pacific Standard Time"},
		 "end":{"dateTime":"2027-01-05T10:00:00.0000000","timeZone":"Pacific Standard Time"}}
		]}`)
	}
	cals, err := m.Calendars(context.Background(), "outside-token")
	if err != nil || len(cals) != 2 || cals[0].ID != "CAL=1" || cals[1].Name != "Team" {
		t.Fatalf("calendars %+v %v", cals, err)
	}
	listing, err := m.Events(context.Background(), "outside-token", cals[0], "")
	if err != nil {
		t.Fatal(err)
	}
	if !listing.Full || len(listing.Events) != 3 {
		t.Fatalf("listing %+v", listing)
	}
	e1 := listing.Events[0]
	if e1.Summary != "Weekly" || e1.Description != "Agenda" || e1.Location != "Room 1" || e1.Stamp != "2026-12-01T08:00:00Z" ||
		e1.Zone != "Europe/Berlin" || e1.Organizer.Email != "grace@example.org" || len(e1.Attendees) != 1 ||
		!e1.Start.Equal(time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("e1 %+v", e1)
	}
	// The series ends with 30 June in Berlin: 21:59:59 UTC in summer.
	want(t, e1.Recurrence, []string{"RRULE:FREQ=WEEKLY;BYDAY=TU,TH;WKST=MO;INTERVAL=2;UNTIL=20270630T215959Z"})
	body := string(encodeEvent(e1, "E1@microsoft.bridge", time.Now()))
	if lineOf(body, "DTSTART") != "DTSTART;TZID=Europe/Berlin:20270105T100000" {
		t.Fatalf("the series' start: %q", lineOf(body, "DTSTART"))
	}
	e2 := listing.Events[1]
	if !e2.AllDay || !e2.Cancelled || e2.Description != "Out" || e2.Start.Format("2006-01-02") != "2027-02-01" || e2.End.Format("2006-01-02") != "2027-02-03" {
		t.Fatalf("e2 %+v", e2)
	}
	if e4 := listing.Events[2]; !e4.Start.Equal(time.Date(2027, 1, 5, 17, 0, 0, 0, time.UTC)) {
		t.Fatalf("e4 starts %v", e4.Start)
	}
}

func TestGraphRule(t *testing.T) {
	rule := func(patternType string, mutate func(*graphRecurrence)) string {
		rec := &graphRecurrence{}
		rec.Pattern.Type, rec.Pattern.Interval, rec.Range.Type = patternType, 1, "noEnd"
		if mutate != nil {
			mutate(rec)
		}
		return graphRule(rec, false, "")
	}
	for got, expected := range map[string]string{
		rule("daily", func(r *graphRecurrence) {
			r.Pattern.Interval = 3
			r.Range.Type = "numbered"
			r.Range.NumberOfOccurrences = 10
		}): "RRULE:FREQ=DAILY;INTERVAL=3;COUNT=10",
		rule("absoluteMonthly", func(r *graphRecurrence) { r.Pattern.DayOfMonth = 15 }):                                           "RRULE:FREQ=MONTHLY;BYMONTHDAY=15",
		rule("relativeMonthly", func(r *graphRecurrence) { r.Pattern.DaysOfWeek = []string{"friday"}; r.Pattern.Index = "last" }): "RRULE:FREQ=MONTHLY;BYDAY=-1FR",
		rule("relativeMonthly", func(r *graphRecurrence) {
			r.Pattern.DaysOfWeek = []string{"monday", "tuesday", "wednesday", "thursday", "friday"}
			r.Pattern.Index = "first"
		}): "RRULE:FREQ=MONTHLY;BYDAY=MO,TU,WE,TH,FR;BYSETPOS=1",
		rule("absoluteYearly", func(r *graphRecurrence) { r.Pattern.Month = 12; r.Pattern.DayOfMonth = 24 }): "RRULE:FREQ=YEARLY;BYMONTH=12;BYMONTHDAY=24",
		rule("relativeYearly", func(r *graphRecurrence) {
			r.Pattern.Month = 11
			r.Pattern.DaysOfWeek = []string{"thursday"}
			r.Pattern.Index = "fourth"
		}): "RRULE:FREQ=YEARLY;BYMONTH=11;BYDAY=4TH",
		rule("somethingNew", nil): "",
	} {
		if got != expected {
			t.Errorf("got %q, want %q", got, expected)
		}
	}
	rec := &graphRecurrence{}
	rec.Pattern.Type, rec.Range.Type, rec.Range.EndDate = "daily", "endDate", "2027-03-01"
	if got := graphRule(rec, true, ""); got != "RRULE:FREQ=DAILY;UNTIL=20270301" {
		t.Errorf("all-day until: %q", got)
	}
}

func TestMicrosoftContacts(t *testing.T) {
	g, m := newFakeGraph(t)
	g.json("/v1.0/me/contacts", `{"value":[{"id":"C1","displayName":"Grace Hopper","givenName":"Grace","surname":"Hopper",
		"emailAddresses":[{"name":"Grace","address":"grace@example.org"}],
		"businessPhones":["+1 555 0100"],"homePhones":[],"mobilePhone":"+1 555 0199",
		"businessAddress":{"street":"1 Navy Yard","city":"Arlington","state":"VA","postalCode":"22202","countryOrRegion":"USA"},
		"homeAddress":{},"otherAddress":{},
		"companyName":"US Navy","jobTitle":"Rear Admiral","birthday":"1906-12-09T11:59:00Z","personalNotes":"COBOL",
		"lastModifiedDateTime":"2026-12-01T08:00:00Z"},
		{"id":"C2","displayName":"No Year","birthday":"1604-05-17T11:59:00Z"}]}`)
	listing, err := m.People(context.Background(), "outside-token", "ignored")
	if err != nil || !listing.Full || len(listing.Contacts) != 2 {
		t.Fatalf("%+v %v", listing, err)
	}
	c := listing.Contacts[0]
	if c.Stamp != "2026-12-01T08:00:00Z" || c.Family != "Hopper" || c.Birthday != "1906-12-09" || c.Company != "US Navy" || c.Note != "COBOL" ||
		len(c.Phones) != 2 || c.Phones[0] != (Typed{Type: "cell", Value: "+1 555 0199"}) || c.Emails[0].Value != "grace@example.org" {
		t.Fatalf("contact %+v", c)
	}
	card := string(encodeContact(c, "C1@microsoft.bridge"))
	if !strings.Contains(card, "ADR;TYPE=WORK:;;1 Navy Yard;Arlington;VA;22202;USA\r\n") || strings.Count(card, "ADR") != 1 {
		t.Fatalf("card:\n%s", card)
	}
	if listing.Contacts[1].Birthday != "--05-17" {
		t.Fatalf("a birthday without its year: %q", listing.Contacts[1].Birthday)
	}
}

// The whole way: Graph's delta, its redirect for content, the home.
func TestMicrosoftFilesReachTheHome(t *testing.T) {
	g, m := newFakeGraph(t)
	base := g.srv.URL + "/v1.0"
	g.json("/v1.0/me/drive/root/delta", fmt.Sprintf(`{"value":[
		{"id":"ROOT","root":{},"folder":{}},
		{"id":"D1","name":"Work","folder":{},"parentReference":{"id":"ROOT","path":"/drive/root:"}},
		{"id":"F1","name":"a.txt","file":{},"size":13,"cTag":"c1","parentReference":{"id":"D1","path":"/drive/root:/Work"}}
	],"@odata.deltaLink":"%s/me/drive/root/delta?token=later"}`, base))
	g.routes["/v1.0/me/drive/items/F1/content"] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", g.content.URL+"/dl/F1?tempauth=yes")
		w.WriteHeader(http.StatusFound)
	}
	r := newRig(t, Files)
	r.engine.Driver = m
	r.liaison.creds = map[string]Credential{"ada": {Token: "outside-token", Scopes: []string{"Files.Read"}}}
	r.round(t)
	want(t, r.files(t), []string{"OneDrive", "OneDrive/Work", "OneDrive/Work/a.txt"})
	if got, _ := r.home.file("ada", "OneDrive/Work/a.txt"); got != "content of F1" {
		t.Fatalf("content %q", got)
	}
	if rep := r.liaison.last(t, "ada", Files); !rep.OK || rep.Items != 1 {
		t.Fatalf("report %+v", rep)
	}
	// The scope taken away: the kind waits for a new sign-in.
	r.liaison.creds["ada"] = Credential{Token: "outside-token", Scopes: []string{"Calendars.Read"}}
	r.round(t)
	if rep := r.liaison.last(t, "ada", Files); rep.OK || !strings.Contains(rep.Detail, "Sign in to Microsoft 365 again") {
		t.Fatalf("report %+v", rep)
	}
}

func TestRetryGivesUpAndWaitsAreCapped(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Retry-After", "86400")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	var waits []time.Duration
	a := newAPI()
	a.Sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	var out map[string]any
	err := a.getJSON(context.Background(), srv.URL, "t", nil, &out)
	if statusOf(err) != http.StatusServiceUnavailable || calls != maxTries || len(waits) != maxTries-1 || waits[0] != maxWait {
		t.Fatalf("%v calls=%d waits=%v", err, calls, waits)
	}
}
