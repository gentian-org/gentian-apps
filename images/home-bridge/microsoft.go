// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Microsoft 365, through Microsoft Graph: OneDrive is read by its delta of
// the whole drive, calendars and contacts by listing them (their change
// times are the stamps, and what is no longer listed is gone). What is
// written there is in microsoft_write.go.

const graphBase = "https://graph.microsoft.com/v1.0"

// Microsoft is the driver for Microsoft 365.
type Microsoft struct {
	api *api
	// base is Graph's address; tests put a stand-in here.
	base string
}

func newMicrosoft() *Microsoft { return &Microsoft{api: newAPI(), base: graphBase} }

func (m *Microsoft) Name() string        { return "microsoft" }
func (m *Microsoft) Label() string       { return "Microsoft 365" }
func (m *Microsoft) Prefix() string      { return "m365" }
func (m *Microsoft) FilesFolder() string { return "OneDrive" }

// Granted: the read scope of the kind, or one that holds it, which the
// scope for writing does. Graph names a scope bare or as an address under
// its own, and both are taken.
func (m *Microsoft) Granted(kind Kind, scopes []string) bool {
	if len(scopes) == 0 {
		return true
	}
	family := map[Kind]string{Files: "files", Calendars: "calendars", Contacts: "contacts"}[kind]
	for _, s := range scopes {
		s = strings.ToLower(strings.TrimSpace(s))
		s = strings.TrimPrefix(s, "https://graph.microsoft.com/")
		switch s {
		case family + ".read", family + ".readwrite", family + ".read.all", family + ".readwrite.all":
			return true
		}
	}
	return false
}

// GrantedWrite: the scope of the kind that allows writing.
func (m *Microsoft) GrantedWrite(kind Kind, scopes []string) bool {
	family := map[Kind]string{Files: "files", Calendars: "calendars", Contacts: "contacts"}[kind]
	for _, s := range scopes {
		s = strings.ToLower(strings.TrimSpace(s))
		s = strings.TrimPrefix(s, "https://graph.microsoft.com/")
		if s == family+".readwrite" || s == family+".readwrite.all" {
			return true
		}
	}
	return false
}

// own reports whether an address Graph named for the next page is Graph's:
// the person's credential goes nowhere else.
func (m *Microsoft) own(target string) bool {
	base, err := url.Parse(m.base)
	if err != nil {
		return false
	}
	u, err := url.Parse(target)
	return err == nil && u.Scheme == base.Scheme && u.Host == base.Host
}

type driveItem struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	ETag            string `json:"eTag"`
	CTag            string `json:"cTag"`
	Size            *int64 `json:"size"`
	ParentReference struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	} `json:"parentReference"`
	File   *struct{} `json:"file"`
	Folder *struct {
		ChildCount int `json:"childCount"`
	} `json:"folder"`
	Deleted *struct{} `json:"deleted"`
	Root    *struct{} `json:"root"`
	Package *struct{} `json:"package"`
}

// stamp is what tells a file's content from another: the tag of the content
// where Graph names one, else the tag of the item.
func (it driveItem) stamp() string {
	if it.CTag != "" {
		return it.CTag
	}
	return it.ETag
}

// Files reads the drive's delta: everything the first time, then what
// changed since the address Graph gave for coming back.
func (m *Microsoft) Files(ctx context.Context, token, cursor string) (FileListing, error) {
	start := m.base + "/me/drive/root/delta"
	target, full := cursor, false
	if cursor == "" || !m.own(cursor) {
		target, full = start, true
	}
	var raw []driveItem
	next := ""
	for pages := 0; ; pages++ {
		if pages > 100000 {
			return FileListing{}, fmt.Errorf("the drive's delta does not end")
		}
		var page struct {
			Value []driveItem `json:"value"`
			Next  string      `json:"@odata.nextLink"`
			Delta string      `json:"@odata.deltaLink"`
		}
		err := m.api.getJSON(ctx, target, token, nil, &page)
		if statusOf(err) == http.StatusGone && !full {
			// Graph has let go of the place the bridge came back to: the
			// drive is read from the start, and what is missing from that
			// reading is gone.
			target, full, raw = start, true, nil
			continue
		}
		if err != nil {
			return FileListing{}, err
		}
		raw = append(raw, page.Value...)
		if page.Next != "" {
			if !m.own(page.Next) {
				return FileListing{}, fmt.Errorf("the drive's delta continues at another host")
			}
			target = page.Next
			continue
		}
		next = page.Delta
		break
	}
	if next == "" {
		return FileListing{}, fmt.Errorf("the drive's delta names no place to come back to")
	}
	rootID := ""
	for _, it := range raw {
		if it.Root != nil {
			rootID = it.ID
		}
	}
	listing := FileListing{Cursor: next, Full: full}
	for _, it := range raw {
		switch {
		case it.ID == "" || it.Root != nil:
			continue
		case it.Deleted != nil:
			listing.Items = append(listing.Items, FileItem{ID: it.ID, Deleted: true})
			continue
		case it.Package != nil || (it.File == nil && it.Folder == nil):
			// A OneNote notebook, or something else that is neither a file
			// nor a folder: there is nothing to bring.
			continue
		}
		item := FileItem{ID: it.ID, Name: it.Name, Folder: it.Folder != nil, Size: -1}
		// The top of the drive is told by the path of the folder an item is
		// in ("/drive/root:"), or by that folder being the root item.
		if !strings.HasSuffix(it.ParentReference.Path, "root:") && it.ParentReference.ID != rootID {
			item.Parent = it.ParentReference.ID
		}
		if !item.Folder {
			item.Stamp = it.stamp()
			if it.Size != nil {
				item.Size = *it.Size
			}
		}
		listing.Items = append(listing.Items, item)
	}
	return listing, nil
}

// Download asks Graph for the content, which answers with a redirect to an
// address at another host that is its own credential for a short while. That
// address is asked without the person's credential.
func (m *Microsoft) Download(ctx context.Context, token string, item FileItem) (io.ReadCloser, int64, error) {
	resp, err := m.api.open(ctx, m.base+"/me/drive/items/"+url.PathEscape(item.ID)+"/content", token, nil)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusMovedPermanently ||
		resp.StatusCode == http.StatusTemporaryRedirect || resp.StatusCode == http.StatusSeeOther {
		location := resp.Header.Get("Location")
		drain(resp)
		u, perr := url.Parse(location)
		// Over https only, as Graph itself is asked; a stand-in for Graph in
		// a test answers in its own scheme.
		if perr != nil || u.Host == "" || (u.Scheme != "https" && !strings.HasPrefix(m.base, u.Scheme+"://")) {
			return nil, 0, fmt.Errorf("the content of a file is at no address the bridge can ask")
		}
		if resp, err = m.api.open(ctx, u.String(), "", nil); err != nil {
			return nil, 0, err
		}
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return resp.Body, resp.ContentLength, nil
	case http.StatusForbidden, http.StatusNotFound:
		drain(resp)
		return nil, 0, errUnavailable
	}
	err = answered(resp)
	drain(resp)
	return nil, 0, err
}

// Calendars lists the person's calendars.
func (m *Microsoft) Calendars(ctx context.Context, token string) ([]Calendar, error) {
	var out []Calendar
	target := m.base + "/me/calendars?$top=100&$select=id,name"
	for target != "" {
		var page struct {
			Value []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"value"`
			Next string `json:"@odata.nextLink"`
		}
		if err := m.api.getJSON(ctx, target, token, nil, &page); err != nil {
			return nil, err
		}
		for _, c := range page.Value {
			if c.ID != "" {
				out = append(out, Calendar{ID: c.ID, Name: c.Name})
			}
		}
		if page.Next != "" && !m.own(page.Next) {
			return nil, fmt.Errorf("the list of calendars continues at another host")
		}
		target = page.Next
	}
	return out, nil
}

type graphTime struct {
	DateTime string `json:"dateTime"`
	TimeZone string `json:"timeZone"`
}

type graphAddress struct {
	EmailAddress struct {
		Name    string `json:"name"`
		Address string `json:"address"`
	} `json:"emailAddress"`
}

type graphRecurrence struct {
	Pattern struct {
		Type           string   `json:"type"`
		Interval       int      `json:"interval"`
		DaysOfWeek     []string `json:"daysOfWeek"`
		DayOfMonth     int      `json:"dayOfMonth"`
		Month          int      `json:"month"`
		Index          string   `json:"index"`
		FirstDayOfWeek string   `json:"firstDayOfWeek"`
	} `json:"pattern"`
	Range struct {
		Type                string `json:"type"`
		EndDate             string `json:"endDate"`
		NumberOfOccurrences int    `json:"numberOfOccurrences"`
		RecurrenceTimeZone  string `json:"recurrenceTimeZone"`
	} `json:"range"`
}

type graphEvent struct {
	ID      string `json:"id"`
	Subject string `json:"subject"`
	Body    struct {
		ContentType string `json:"contentType"`
		Content     string `json:"content"`
	} `json:"body"`
	Location struct {
		DisplayName string `json:"displayName"`
	} `json:"location"`
	Start                 graphTime        `json:"start"`
	End                   graphTime        `json:"end"`
	IsAllDay              bool             `json:"isAllDay"`
	IsCancelled           bool             `json:"isCancelled"`
	Type                  string           `json:"type"`
	Recurrence            *graphRecurrence `json:"recurrence"`
	Attendees             []graphAddress   `json:"attendees"`
	Organizer             graphAddress     `json:"organizer"`
	LastModifiedDateTime  string           `json:"lastModifiedDateTime"`
	OriginalStartTimeZone string           `json:"originalStartTimeZone"`
	IsOrganizer           *bool            `json:"isOrganizer"`
	ETag                  string           `json:"@odata.etag"`
}

const graphEventFields = "id,subject,body,location,start,end,isAllDay,isCancelled,type,recurrence,attendees,organizer,lastModifiedDateTime,originalStartTimeZone,isOrganizer"

// Events lists a calendar's events: single ones and the masters of series.
// The occurrences of a series that were changed one by one (exceptions) are
// not brought: the series shows in the home as its rule says, and such an
// occurrence at the time the rule gives it.
func (m *Microsoft) Events(ctx context.Context, token string, calendar Calendar, _ string) (EventListing, error) {
	listing := EventListing{Full: true}
	target := m.base + "/me/calendars/" + url.PathEscape(calendar.ID) + "/events?$top=100&$select=" + graphEventFields
	// Descriptions as plain text rather than HTML.
	header := http.Header{"Prefer": {`outlook.body-content-type="text"`}}
	for target != "" {
		var page struct {
			Value []graphEvent `json:"value"`
			Next  string       `json:"@odata.nextLink"`
		}
		if err := m.api.getJSON(ctx, target, token, header, &page); err != nil {
			return EventListing{}, err
		}
		for _, ge := range page.Value {
			if ge.ID == "" || ge.Type == "occurrence" || ge.Type == "exception" {
				continue
			}
			ev, err := graphToEvent(ge)
			if err != nil {
				continue // an event without a time the bridge can read
			}
			listing.Events = append(listing.Events, ev)
		}
		if page.Next != "" && !m.own(page.Next) {
			return EventListing{}, fmt.Errorf("the list of events continues at another host")
		}
		target = page.Next
	}
	return listing, nil
}

const graphLocal = "2006-01-02T15:04:05"

func graphToEvent(ge graphEvent) (Event, error) {
	ev := Event{
		ID:        ge.ID,
		Stamp:     ge.LastModifiedDateTime,
		Summary:   ge.Subject,
		Location:  ge.Location.DisplayName,
		AllDay:    ge.IsAllDay,
		Cancelled: ge.IsCancelled,
		Organizer: Attendee{Name: ge.Organizer.EmailAddress.Name, Email: ge.Organizer.EmailAddress.Address},
	}
	ev.Description = ge.Body.Content
	if strings.EqualFold(ge.Body.ContentType, "html") {
		ev.Description = plain(ev.Description)
	}
	ev.Description = strings.TrimSpace(ev.Description)
	if t, err := time.Parse(time.RFC3339, ge.LastModifiedDateTime); err == nil {
		ev.Modified = t
	}
	for _, a := range ge.Attendees {
		ev.Attendees = append(ev.Attendees, Attendee{Name: a.EmailAddress.Name, Email: a.EmailAddress.Address})
	}
	ev.Shared = len(ev.Attendees) > 0 || (ge.IsOrganizer != nil && !*ge.IsOrganizer)
	var err error
	if ge.IsAllDay {
		// An all-day event starts and ends at midnight; its days are the
		// dates as written.
		if len(ge.Start.DateTime) < 10 || len(ge.End.DateTime) < 10 {
			return Event{}, fmt.Errorf("no date")
		}
		if ev.Start, err = time.Parse("2006-01-02", ge.Start.DateTime[:10]); err != nil {
			return Event{}, err
		}
		if ev.End, err = time.Parse("2006-01-02", ge.End.DateTime[:10]); err != nil {
			return Event{}, err
		}
	} else {
		if ev.Start, err = time.ParseInLocation(graphLocal, ge.Start.DateTime, zoneOf(ge.Start.TimeZone)); err != nil {
			return Event{}, err
		}
		if ev.End, err = time.ParseInLocation(graphLocal, ge.End.DateTime, zoneOf(ge.End.TimeZone)); err != nil {
			return Event{}, err
		}
	}
	if ge.Recurrence != nil {
		ev.Zone = ianaZone(ge.Recurrence.Range.RecurrenceTimeZone)
		if ev.Zone == "" {
			ev.Zone = ianaZone(ge.OriginalStartTimeZone)
		}
		if rule := graphRule(ge.Recurrence, ev.AllDay, ev.Zone); rule != "" {
			ev.Recurrence = []string{rule}
		}
	}
	return ev, nil
}

var graphDays = map[string]string{
	"sunday": "SU", "monday": "MO", "tuesday": "TU", "wednesday": "WE",
	"thursday": "TH", "friday": "FR", "saturday": "SA",
}

var graphIndex = map[string]int{"first": 1, "second": 2, "third": 3, "fourth": 4, "last": -1}

// graphRule is Graph's recurrence as an RRULE; "" for a pattern the bridge
// does not know.
func graphRule(rec *graphRecurrence, allDay bool, zone string) string {
	p := rec.Pattern
	var days []string
	for _, d := range p.DaysOfWeek {
		if code, ok := graphDays[strings.ToLower(d)]; ok {
			days = append(days, code)
		}
	}
	// "The first Monday" is the day with its number; "the last weekday" is
	// several days and the place among them.
	relative := func() string {
		n, ok := graphIndex[strings.ToLower(p.Index)]
		if !ok {
			n = 1
		}
		switch len(days) {
		case 0:
			return ""
		case 1:
			return ";BYDAY=" + strconv.Itoa(n) + days[0]
		}
		return ";BYDAY=" + strings.Join(days, ",") + ";BYSETPOS=" + strconv.Itoa(n)
	}
	rule := ""
	switch strings.ToLower(p.Type) {
	case "daily":
		rule = "FREQ=DAILY"
	case "weekly":
		rule = "FREQ=WEEKLY"
		if len(days) > 0 {
			rule += ";BYDAY=" + strings.Join(days, ",")
		}
		if wkst, ok := graphDays[strings.ToLower(p.FirstDayOfWeek)]; ok {
			rule += ";WKST=" + wkst
		}
	case "absolutemonthly":
		rule = "FREQ=MONTHLY"
		if p.DayOfMonth > 0 {
			rule += ";BYMONTHDAY=" + strconv.Itoa(p.DayOfMonth)
		}
	case "relativemonthly":
		rule = "FREQ=MONTHLY" + relative()
	case "absoluteyearly":
		rule = "FREQ=YEARLY"
		if p.Month > 0 {
			rule += ";BYMONTH=" + strconv.Itoa(p.Month)
		}
		if p.DayOfMonth > 0 {
			rule += ";BYMONTHDAY=" + strconv.Itoa(p.DayOfMonth)
		}
	case "relativeyearly":
		rule = "FREQ=YEARLY"
		if p.Month > 0 {
			rule += ";BYMONTH=" + strconv.Itoa(p.Month)
		}
		rule += relative()
	default:
		return ""
	}
	if p.Interval > 1 {
		rule += ";INTERVAL=" + strconv.Itoa(p.Interval)
	}
	switch strings.ToLower(rec.Range.Type) {
	case "numbered":
		if rec.Range.NumberOfOccurrences > 0 {
			rule += ";COUNT=" + strconv.Itoa(rec.Range.NumberOfOccurrences)
		}
	case "enddate":
		// The last day the series may fall on. UNTIL is written the way the
		// start is: a date for an all-day series, else the end of that day
		// in the series' time zone, in UTC.
		if day, err := time.ParseInLocation("2006-01-02", rec.Range.EndDate, zoneOf(zone)); err == nil {
			if allDay {
				rule += ";UNTIL=" + day.Format(icalDate)
			} else {
				rule += ";UNTIL=" + day.AddDate(0, 0, 1).Add(-time.Second).UTC().Format(icalUTC)
			}
		}
	}
	return "RRULE:" + rule
}

type graphPostal struct {
	Street          string `json:"street"`
	City            string `json:"city"`
	State           string `json:"state"`
	PostalCode      string `json:"postalCode"`
	CountryOrRegion string `json:"countryOrRegion"`
}

func (p graphPostal) address(kind string) Address {
	return Address{Type: kind, Street: p.Street, City: p.City, Region: p.State, Zip: p.PostalCode, Country: p.CountryOrRegion}
}

type graphContact struct {
	ID             string `json:"id"`
	DisplayName    string `json:"displayName"`
	GivenName      string `json:"givenName"`
	Surname        string `json:"surname"`
	MiddleName     string `json:"middleName"`
	EmailAddresses []struct {
		Address string `json:"address"`
	} `json:"emailAddresses"`
	BusinessPhones       []string    `json:"businessPhones"`
	HomePhones           []string    `json:"homePhones"`
	MobilePhone          string      `json:"mobilePhone"`
	HomeAddress          graphPostal `json:"homeAddress"`
	BusinessAddress      graphPostal `json:"businessAddress"`
	OtherAddress         graphPostal `json:"otherAddress"`
	CompanyName          string      `json:"companyName"`
	Department           string      `json:"department"`
	JobTitle             string      `json:"jobTitle"`
	Birthday             string      `json:"birthday"`
	PersonalNotes        string      `json:"personalNotes"`
	LastModifiedDateTime string      `json:"lastModifiedDateTime"`
	ETag                 string      `json:"@odata.etag"`
}

const graphContactFields = "id,displayName,givenName,surname,middleName,emailAddresses,businessPhones,homePhones,mobilePhone,homeAddress,businessAddress,otherAddress,companyName,department,jobTitle,birthday,personalNotes,lastModifiedDateTime"

// People lists the person's contacts: those of their own contacts folder,
// which is what Graph answers at /me/contacts.
func (m *Microsoft) People(ctx context.Context, token, _ string) (ContactListing, error) {
	listing := ContactListing{Full: true}
	target := m.base + "/me/contacts?$top=100&$select=" + graphContactFields
	for target != "" {
		var page struct {
			Value []graphContact `json:"value"`
			Next  string         `json:"@odata.nextLink"`
		}
		if err := m.api.getJSON(ctx, target, token, nil, &page); err != nil {
			return ContactListing{}, err
		}
		for _, gc := range page.Value {
			if gc.ID != "" {
				listing.Contacts = append(listing.Contacts, graphToContact(gc))
			}
		}
		if page.Next != "" && !m.own(page.Next) {
			return ContactListing{}, fmt.Errorf("the list of contacts continues at another host")
		}
		target = page.Next
	}
	return listing, nil
}

func graphToContact(gc graphContact) Contact {
	c := Contact{
		ID: gc.ID, Stamp: gc.LastModifiedDateTime,
		FullName: gc.DisplayName, Given: gc.GivenName, Family: gc.Surname, Middle: gc.MiddleName,
		Company: gc.CompanyName, Department: gc.Department, Title: gc.JobTitle, Note: gc.PersonalNotes,
	}
	for _, e := range gc.EmailAddresses {
		c.Emails = append(c.Emails, Typed{Value: e.Address})
	}
	if gc.MobilePhone != "" {
		c.Phones = append(c.Phones, Typed{Type: "cell", Value: gc.MobilePhone})
	}
	for _, p := range gc.BusinessPhones {
		c.Phones = append(c.Phones, Typed{Type: "work", Value: p})
	}
	for _, p := range gc.HomePhones {
		c.Phones = append(c.Phones, Typed{Type: "home", Value: p})
	}
	c.Addresses = []Address{gc.BusinessAddress.address("work"), gc.HomeAddress.address("home"), gc.OtherAddress.address("")}
	// A birthday is a day; Outlook writes one whose year is not known with
	// a year long past.
	if t, err := time.Parse(time.RFC3339, gc.Birthday); err == nil {
		if t.Year() <= 1604 {
			c.Birthday = t.Format("--01-02")
		} else {
			c.Birthday = t.Format("2006-01-02")
		}
	}
	return c
}
