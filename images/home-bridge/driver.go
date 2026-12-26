// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"io"
	"time"
)

// A Driver reads one outside service as a person: what is there, and what
// changed since it was last read. It writes nothing there: the bridge brings
// things into the home and asks the outside service for read access only.
// The other direction would be further methods here (create, update,
// delete), and an engine that reads the home's side as well.
type Driver interface {
	// Name is the driver's name in the environment: microsoft or google.
	Name() string
	// Label is the service's name as people know it.
	Label() string
	// Prefix starts the names of the collections the bridge makes at the
	// home.
	Prefix() string
	// FilesFolder is the folder in the person's home the files land in,
	// unless the installation names another.
	FilesFolder() string
	// Granted reports whether the scopes the person granted at sign-in open
	// a kind.
	Granted(kind Kind, scopes []string) bool

	// Files lists what changed in the person's drive since the cursor, or
	// everything where there is none or the service wants a new start.
	Files(ctx context.Context, token, cursor string) (FileListing, error)
	// Download opens a file's content, and names its length where the
	// service does (-1 otherwise). errUnavailable where the service does not
	// give this one out.
	Download(ctx context.Context, token string, item FileItem) (io.ReadCloser, int64, error)

	Calendars(ctx context.Context, token string) ([]Calendar, error)
	Events(ctx context.Context, token string, calendar Calendar, cursor string) (EventListing, error)
	People(ctx context.Context, token, cursor string) (ContactListing, error)
}

// errUnavailable is a file the outside service lists and does not give out:
// one it judges harmful, or one too large for it to convert.
var errUnavailable = errors.New("the outside service does not give this file out")

// FileItem is a file or a folder of the person's drive.
type FileItem struct {
	ID string
	// Name is its name there; for a document that is converted on the way,
	// with the extension of what it becomes.
	Name string
	// Parent is the folder it is in; "" is the top of the drive.
	Parent  string
	Folder  bool
	Deleted bool
	// Stamp changes when the content does.
	Stamp string
	Size  int64 // -1 where the service names none
	// Export is the type a document of the service's own is converted to.
	Export string
}

// FileListing is one reading of a drive.
type FileListing struct {
	Items []FileItem
	// Cursor is where the next reading starts.
	Cursor string
	// Full says the items are all there is: what is not among them is gone.
	Full bool
}

// Calendar is one calendar at the outside service.
type Calendar struct {
	ID   string
	Name string
}

// Attendee is somebody an event names.
type Attendee struct {
	Name  string
	Email string
}

// Event is one event, or the master of a series.
type Event struct {
	ID      string
	Stamp   string
	Deleted bool

	Summary     string
	Description string // plain text
	Location    string
	// AllDay events have dates: Start is the first day and End the day after
	// the last, both at midnight UTC.
	AllDay bool
	Start  time.Time
	End    time.Time
	// Zone is the IANA time zone a series repeats in, so that it keeps its
	// hour of the day across a change of the clocks; "" where the service
	// names none the bridge knows, and for single events, which are written
	// in UTC.
	Zone string
	// Recurrence is the series' rule as iCalendar lines (RRULE, EXDATE,
	// RDATE).
	Recurrence []string
	Cancelled  bool
	Organizer  Attendee
	Attendees  []Attendee
	Modified   time.Time
}

// EventListing is one reading of a calendar.
type EventListing struct {
	Events []Event
	Cursor string
	Full   bool
}

// Address is a postal address of a contact.
type Address struct {
	Type    string // home, work or ""
	Street  string
	City    string
	Region  string
	Zip     string
	Country string
}

// Typed is a value with what it is for (home, work, cell).
type Typed struct {
	Type  string
	Value string
}

// Contact is one contact.
type Contact struct {
	ID      string
	Stamp   string
	Deleted bool

	FullName   string
	Given      string
	Family     string
	Middle     string
	Emails     []Typed
	Phones     []Typed
	Addresses  []Address
	Company    string
	Department string
	Title      string
	Birthday   string // YYYY-MM-DD, or --MM-DD where the year is not known
	Note       string
}

// ContactListing is one reading of a person's contacts.
type ContactListing struct {
	Contacts []Contact
	Cursor   string
	Full     bool
}
