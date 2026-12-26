// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Google Workspace: Drive v3 (a listing of My Drive, then its changes),
// Calendar v3 and People v1 (each a listing, then what changed since the
// token the service gave for coming back). What is written there is in
// google_write.go.

const (
	googleDriveBase    = "https://www.googleapis.com/drive/v3"
	googleCalendarBase = "https://www.googleapis.com/calendar/v3"
	googlePeopleBase   = "https://people.googleapis.com/v1"
	googleUploadBase   = "https://www.googleapis.com/upload/drive/v3"
)

// Google is the driver for Google Workspace.
type Google struct {
	api *api
	// The services' addresses; tests put stand-ins here.
	drive    string
	calendar string
	people   string
	upload   string // where Drive takes a file's content
}

func newGoogle() *Google {
	return &Google{api: newAPI(), drive: googleDriveBase, calendar: googleCalendarBase, people: googlePeopleBase, upload: googleUploadBase}
}

func (g *Google) Name() string        { return "google" }
func (g *Google) Label() string       { return "Google" }
func (g *Google) Prefix() string      { return "google" }
func (g *Google) FilesFolder() string { return "Google Drive" }

// Granted: the read-only scope of the kind, or the full one, which allows
// writing and holds it.
func (g *Google) Granted(kind Kind, scopes []string) bool {
	if len(scopes) == 0 {
		return true
	}
	name := map[Kind]string{Files: "drive", Calendars: "calendar", Contacts: "contacts"}[kind]
	for _, s := range scopes {
		s = strings.TrimSpace(s)
		if s == "https://www.googleapis.com/auth/"+name+".readonly" || s == "https://www.googleapis.com/auth/"+name {
			return true
		}
	}
	return false
}

// GrantedWrite: the full scope of the kind.
func (g *Google) GrantedWrite(kind Kind, scopes []string) bool {
	name := map[Kind]string{Files: "drive", Calendars: "calendar", Contacts: "contacts"}[kind]
	for _, s := range scopes {
		if strings.TrimSpace(s) == "https://www.googleapis.com/auth/"+name {
			return true
		}
	}
	return false
}

const googleFolder = "application/vnd.google-apps.folder"

// googleExports is what Google's own documents are converted to on the way:
// the type asked for and the extension the file gets.
var googleExports = map[string][2]string{
	"application/vnd.google-apps.document":     {"application/vnd.openxmlformats-officedocument.wordprocessingml.document", ".docx"},
	"application/vnd.google-apps.spreadsheet":  {"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", ".xlsx"},
	"application/vnd.google-apps.presentation": {"application/vnd.openxmlformats-officedocument.presentationml.presentation", ".pptx"},
	"application/vnd.google-apps.drawing":      {"image/png", ".png"},
}

type driveFile struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	MimeType     string   `json:"mimeType"`
	Parents      []string `json:"parents"`
	Trashed      bool     `json:"trashed"`
	MD5          string   `json:"md5Checksum"`
	ModifiedTime string   `json:"modifiedTime"`
	Size         string   `json:"size"`
	OwnedByMe    *bool    `json:"ownedByMe"`
}

const driveFileFields = "id,name,mimeType,parents,trashed,md5Checksum,modifiedTime,size,ownedByMe"

// own reports whether a file is one of Google's own sorts (a document, a
// folder, a form), which has no content of its own to replace.
func (f driveFile) own() bool {
	return strings.HasPrefix(f.MimeType, "application/vnd.google-apps.")
}

// stamp is what tells a file's content from another: its checksum, or for
// what has none (Google's own documents) the time it last changed.
func (f driveFile) stamp() string {
	if f.MD5 != "" && !f.own() {
		return f.MD5
	}
	return f.ModifiedTime
}

// item is a file of the drive as the bridge brings it; false for what it
// does not bring: a shortcut, a form, a site and whatever else of Google's
// own has no file to it, and what is in no folder of My Drive.
func (g *Google) item(f driveFile, rootID string) (FileItem, bool) {
	if f.ID == "" || len(f.Parents) == 0 {
		return FileItem{}, false
	}
	it := FileItem{ID: f.ID, Name: f.Name, Size: -1}
	if f.Parents[0] != rootID {
		it.Parent = f.Parents[0]
	}
	switch {
	case f.MimeType == googleFolder:
		it.Folder = true
	case googleExports[f.MimeType][0] != "":
		export := googleExports[f.MimeType]
		it.Export = export[0]
		if !strings.HasSuffix(strings.ToLower(it.Name), export[1]) {
			it.Name += export[1]
		}
		it.Stamp = f.stamp()
	case f.own():
		return FileItem{}, false
	default:
		it.Stamp = f.stamp()
		if n, err := strconv.ParseInt(f.Size, 10, 64); err == nil {
			it.Size = n
		}
	}
	return it, true
}

// Files lists My Drive the first time, and after that the changes since the
// token Drive gave. The token for coming back is asked for before the
// listing, so that what changes while it runs is not missed.
func (g *Google) Files(ctx context.Context, token, cursor string) (FileListing, error) {
	var root struct {
		ID string `json:"id"`
	}
	if err := g.api.getJSON(ctx, g.drive+"/files/root?fields=id", token, nil, &root); err != nil {
		return FileListing{}, err
	}
	if cursor != "" {
		listing, err := g.changes(ctx, token, cursor, root.ID)
		if err == nil {
			return listing, nil
		}
		// A token Drive no longer takes: the drive is listed anew.
		if code := statusOf(err); code != http.StatusBadRequest && code != http.StatusNotFound && code != http.StatusGone {
			return FileListing{}, err
		}
	}
	var start struct {
		Token string `json:"startPageToken"`
	}
	if err := g.api.getJSON(ctx, g.drive+"/changes/startPageToken", token, nil, &start); err != nil {
		return FileListing{}, err
	}
	if start.Token == "" {
		return FileListing{}, fmt.Errorf("Drive names no place to come back to")
	}
	listing := FileListing{Cursor: start.Token, Full: true}
	query := url.Values{
		"q":        {"'me' in owners and trashed = false"},
		"spaces":   {"drive"},
		"pageSize": {"1000"},
		"fields":   {"nextPageToken,files(" + driveFileFields + ")"},
	}
	for {
		var page struct {
			Files []driveFile `json:"files"`
			Next  string      `json:"nextPageToken"`
		}
		if err := g.api.getJSON(ctx, g.drive+"/files?"+query.Encode(), token, nil, &page); err != nil {
			return FileListing{}, err
		}
		for _, f := range page.Files {
			if it, ok := g.item(f, root.ID); ok {
				listing.Items = append(listing.Items, it)
			}
		}
		if page.Next == "" {
			return listing, nil
		}
		query.Set("pageToken", page.Next)
	}
}

func (g *Google) changes(ctx context.Context, token, cursor, rootID string) (FileListing, error) {
	listing := FileListing{}
	query := url.Values{
		"pageToken":         {cursor},
		"spaces":            {"drive"},
		"pageSize":          {"1000"},
		"includeRemoved":    {"true"},
		"restrictToMyDrive": {"true"},
		"fields":            {"nextPageToken,newStartPageToken,changes(fileId,removed,file(" + driveFileFields + "))"},
	}
	for {
		var page struct {
			Changes []struct {
				FileID  string     `json:"fileId"`
				Removed bool       `json:"removed"`
				File    *driveFile `json:"file"`
			} `json:"changes"`
			Next     string `json:"nextPageToken"`
			NewStart string `json:"newStartPageToken"`
		}
		if err := g.api.getJSON(ctx, g.drive+"/changes?"+query.Encode(), token, nil, &page); err != nil {
			return FileListing{}, err
		}
		for _, c := range page.Changes {
			if c.FileID == "" {
				continue
			}
			// In the trash counts as gone, and so does what is no longer
			// the person's own or no longer something the bridge brings.
			gone := FileItem{ID: c.FileID, Deleted: true}
			if c.Removed || c.File == nil || c.File.Trashed || (c.File.OwnedByMe != nil && !*c.File.OwnedByMe) {
				listing.Items = append(listing.Items, gone)
				continue
			}
			f := *c.File
			if f.ID == "" {
				f.ID = c.FileID
			}
			if it, ok := g.item(f, rootID); ok {
				listing.Items = append(listing.Items, it)
			} else {
				listing.Items = append(listing.Items, gone)
			}
		}
		if page.Next != "" {
			query.Set("pageToken", page.Next)
			continue
		}
		if page.NewStart == "" {
			return FileListing{}, fmt.Errorf("Drive names no place to come back to")
		}
		listing.Cursor = page.NewStart
		return listing, nil
	}
}

// Download asks for a file's content, or for one of Google's own documents
// converted.
func (g *Google) Download(ctx context.Context, token string, item FileItem) (io.ReadCloser, int64, error) {
	target := g.drive + "/files/" + url.PathEscape(item.ID) + "?alt=media"
	if item.Export != "" {
		target = g.drive + "/files/" + url.PathEscape(item.ID) + "/export?mimeType=" + url.QueryEscape(item.Export)
	}
	resp, err := g.api.open(ctx, target, token, nil)
	if err != nil {
		return nil, 0, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return resp.Body, resp.ContentLength, nil
	case http.StatusForbidden, http.StatusNotFound:
		// Among others: a file Drive judges harmful, and a document too
		// large for Drive to convert.
		drain(resp)
		return nil, 0, errUnavailable
	}
	err = answered(resp)
	drain(resp)
	return nil, 0, err
}

// Calendars lists the calendars the person may write to: their own.
func (g *Google) Calendars(ctx context.Context, token string) ([]Calendar, error) {
	var out []Calendar
	query := url.Values{"minAccessRole": {"writer"}, "maxResults": {"250"}}
	for {
		var page struct {
			Items []struct {
				ID              string `json:"id"`
				Summary         string `json:"summary"`
				SummaryOverride string `json:"summaryOverride"`
				AccessRole      string `json:"accessRole"`
				Deleted         bool   `json:"deleted"`
			} `json:"items"`
			Next string `json:"nextPageToken"`
		}
		if err := g.api.getJSON(ctx, g.calendar+"/users/me/calendarList?"+query.Encode(), token, nil, &page); err != nil {
			return nil, err
		}
		for _, c := range page.Items {
			if c.ID == "" || c.Deleted || (c.AccessRole != "owner" && c.AccessRole != "writer") {
				continue
			}
			name := c.SummaryOverride
			if name == "" {
				name = c.Summary
			}
			out = append(out, Calendar{ID: c.ID, Name: name})
		}
		if page.Next == "" {
			return out, nil
		}
		query.Set("pageToken", page.Next)
	}
}

type googleWhen struct {
	Date     string `json:"date"`
	DateTime string `json:"dateTime"`
	TimeZone string `json:"timeZone"`
}

type googlePerson struct {
	Email       string `json:"email"`
	DisplayName string `json:"displayName"`
	// Self says the organizer is the calendar the event is read in.
	Self bool `json:"self"`
}

type googleEvent struct {
	ID               string         `json:"id"`
	Status           string         `json:"status"`
	Summary          string         `json:"summary"`
	Description      string         `json:"description"`
	Location         string         `json:"location"`
	Start            googleWhen     `json:"start"`
	End              googleWhen     `json:"end"`
	Recurrence       []string       `json:"recurrence"`
	RecurringEventID string         `json:"recurringEventId"`
	Organizer        googlePerson   `json:"organizer"`
	Attendees        []googlePerson `json:"attendees"`
	Updated          string         `json:"updated"`
	ETag             string         `json:"etag"`
}

// Events lists a calendar's events the first time, and after that what
// changed since the token Calendar gave. A series comes as its master with
// its rule. The occurrences of a series that were changed or canceled one by
// one are not brought: the series shows in the home as its rule says.
func (g *Google) Events(ctx context.Context, token string, calendar Calendar, cursor string) (EventListing, error) {
	listing, err := g.events(ctx, token, calendar, cursor)
	if cursor != "" && statusOf(err) == http.StatusGone {
		// The token is too old: the calendar is listed anew.
		return g.events(ctx, token, calendar, "")
	}
	return listing, err
}

func (g *Google) events(ctx context.Context, token string, calendar Calendar, cursor string) (EventListing, error) {
	listing := EventListing{Full: cursor == ""}
	query := url.Values{"maxResults": {"250"}}
	if cursor != "" {
		query.Set("syncToken", cursor)
		query.Set("showDeleted", "true")
	}
	target := g.calendar + "/calendars/" + url.PathEscape(calendar.ID) + "/events?"
	for {
		var page struct {
			Items    []googleEvent `json:"items"`
			Next     string        `json:"nextPageToken"`
			NextSync string        `json:"nextSyncToken"`
		}
		if err := g.api.getJSON(ctx, target+query.Encode(), token, nil, &page); err != nil {
			return EventListing{}, err
		}
		for _, ge := range page.Items {
			if ge.ID == "" || ge.RecurringEventID != "" {
				continue
			}
			if ge.Status == "cancelled" {
				listing.Events = append(listing.Events, Event{ID: ge.ID, Deleted: true})
				continue
			}
			ev, err := googleToEvent(ge)
			if err != nil {
				continue // an event without a time the bridge can read
			}
			listing.Events = append(listing.Events, ev)
		}
		if page.Next != "" {
			query.Set("pageToken", page.Next)
			continue
		}
		listing.Cursor = page.NextSync
		return listing, nil
	}
}

func googleToEvent(ge googleEvent) (Event, error) {
	ev := Event{
		ID:          ge.ID,
		Stamp:       ge.Updated,
		Summary:     ge.Summary,
		Description: plain(ge.Description),
		Location:    ge.Location,
		Recurrence:  ge.Recurrence,
		Organizer:   Attendee{Name: ge.Organizer.DisplayName, Email: ge.Organizer.Email},
		Zone:        ianaZone(ge.Start.TimeZone),
	}
	if ev.Stamp == "" {
		ev.Stamp = ge.ETag
	}
	if t, err := time.Parse(time.RFC3339, ge.Updated); err == nil {
		ev.Modified = t
	}
	for _, a := range ge.Attendees {
		ev.Attendees = append(ev.Attendees, Attendee{Name: a.DisplayName, Email: a.Email})
	}
	ev.Shared = len(ev.Attendees) > 0 || (ge.Organizer.Email != "" && !ge.Organizer.Self)
	var err error
	if ge.Start.Date != "" {
		ev.AllDay = true
		if ev.Start, err = time.Parse("2006-01-02", ge.Start.Date); err != nil {
			return Event{}, err
		}
		if ev.End, err = time.Parse("2006-01-02", ge.End.Date); err != nil {
			ev.End = ev.Start.AddDate(0, 0, 1)
		}
		return ev, nil
	}
	if ev.Start, err = time.Parse(time.RFC3339, ge.Start.DateTime); err != nil {
		return Event{}, err
	}
	if ev.End, err = time.Parse(time.RFC3339, ge.End.DateTime); err != nil {
		ev.End = ev.Start
	}
	return ev, nil
}

type googleDate struct {
	Year  int `json:"year"`
	Month int `json:"month"`
	Day   int `json:"day"`
}

type googleContact struct {
	ResourceName string `json:"resourceName"`
	ETag         string `json:"etag"`
	Metadata     struct {
		Deleted bool `json:"deleted"`
		// Sources are where the contact's data is from, each with a version;
		// People asks for them back with a change.
		Sources json.RawMessage `json:"sources"`
	} `json:"metadata"`
	Names []struct {
		DisplayName string `json:"displayName"`
		GivenName   string `json:"givenName"`
		FamilyName  string `json:"familyName"`
		MiddleName  string `json:"middleName"`
	} `json:"names"`
	EmailAddresses []struct {
		Value string `json:"value"`
		Type  string `json:"type"`
	} `json:"emailAddresses"`
	PhoneNumbers []struct {
		Value string `json:"value"`
		Type  string `json:"type"`
	} `json:"phoneNumbers"`
	Addresses []struct {
		Type          string `json:"type"`
		StreetAddress string `json:"streetAddress"`
		City          string `json:"city"`
		Region        string `json:"region"`
		PostalCode    string `json:"postalCode"`
		Country       string `json:"country"`
	} `json:"addresses"`
	Organizations []struct {
		Name       string `json:"name"`
		Department string `json:"department"`
		Title      string `json:"title"`
	} `json:"organizations"`
	Birthdays []struct {
		Date *googleDate `json:"date"`
	} `json:"birthdays"`
	Biographies []struct {
		Value string `json:"value"`
	} `json:"biographies"`
}

const googlePersonFields = "names,emailAddresses,phoneNumbers,addresses,organizations,birthdays,biographies,metadata"

// People lists the person's contacts the first time, and after that what
// changed since the token People gave. A token People no longer takes
// (they last about a week) starts the listing anew.
func (g *Google) People(ctx context.Context, token, cursor string) (ContactListing, error) {
	listing, err := g.connections(ctx, token, cursor)
	if cursor != "" && (statusOf(err) == http.StatusGone || statusOf(err) == http.StatusBadRequest) {
		return g.connections(ctx, token, "")
	}
	return listing, err
}

func (g *Google) connections(ctx context.Context, token, cursor string) (ContactListing, error) {
	listing := ContactListing{Full: cursor == ""}
	query := url.Values{
		"personFields":     {googlePersonFields},
		"pageSize":         {"1000"},
		"requestSyncToken": {"true"},
	}
	if cursor != "" {
		query.Set("syncToken", cursor)
	}
	for {
		var page struct {
			Connections []googleContact `json:"connections"`
			Next        string          `json:"nextPageToken"`
			NextSync    string          `json:"nextSyncToken"`
		}
		if err := g.api.getJSON(ctx, g.people+"/people/me/connections?"+query.Encode(), token, nil, &page); err != nil {
			return ContactListing{}, err
		}
		for _, gc := range page.Connections {
			if gc.ResourceName == "" {
				continue
			}
			if gc.Metadata.Deleted {
				listing.Contacts = append(listing.Contacts, Contact{ID: gc.ResourceName, Deleted: true})
				continue
			}
			listing.Contacts = append(listing.Contacts, googleToContact(gc))
		}
		if page.Next != "" {
			query.Set("pageToken", page.Next)
			continue
		}
		listing.Cursor = page.NextSync
		return listing, nil
	}
}

func googleToContact(gc googleContact) Contact {
	c := Contact{ID: gc.ResourceName, Stamp: gc.ETag}
	if len(gc.Names) > 0 {
		n := gc.Names[0]
		c.FullName, c.Given, c.Family, c.Middle = n.DisplayName, n.GivenName, n.FamilyName, n.MiddleName
	}
	for _, e := range gc.EmailAddresses {
		c.Emails = append(c.Emails, Typed{Type: e.Type, Value: e.Value})
	}
	for _, p := range gc.PhoneNumbers {
		c.Phones = append(c.Phones, Typed{Type: p.Type, Value: p.Value})
	}
	for _, a := range gc.Addresses {
		c.Addresses = append(c.Addresses, Address{Type: a.Type, Street: a.StreetAddress, City: a.City, Region: a.Region, Zip: a.PostalCode, Country: a.Country})
	}
	if len(gc.Organizations) > 0 {
		o := gc.Organizations[0]
		c.Company, c.Department, c.Title = o.Name, o.Department, o.Title
	}
	for _, b := range gc.Birthdays {
		if b.Date == nil || b.Date.Month == 0 || b.Date.Day == 0 {
			continue
		}
		if b.Date.Year > 0 {
			c.Birthday = fmt.Sprintf("%04d-%02d-%02d", b.Date.Year, b.Date.Month, b.Date.Day)
		} else {
			c.Birthday = fmt.Sprintf("--%02d-%02d", b.Date.Month, b.Date.Day)
		}
		break
	}
	if len(gc.Biographies) > 0 {
		c.Note = gc.Biographies[0].Value
	}
	return c
}
