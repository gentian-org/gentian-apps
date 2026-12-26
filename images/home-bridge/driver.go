// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"io"
	"time"
)

// A Driver speaks to one outside service as a person. It reads what is there
// and what changed since it was last read, and for a kind that goes both ways
// it writes what changed in the home: it makes, changes, moves and takes
// away. The writing methods are only called for a kind the workspace set to
// go both ways and the person granted writing for.
//
// Every write that replaces or takes away something names the version the
// bridge knows (the item's Stamp). The driver looks at the item first and
// answers errOutsideChanged where it is another version by now, so that a
// change made at the service meanwhile is never written over. Nothing is
// ever deleted for good: what is taken away goes where the service keeps
// such things for a while.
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
	// GrantedWrite reports whether the scopes the person granted allow
	// writing a kind. Where the liaison names no scopes the answer is no.
	GrantedWrite(kind Kind, scopes []string) bool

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

	// CreateFolder makes a folder in a folder of the person's drive (parent;
	// "" is the top) and answers it as the service has it.
	CreateFolder(ctx context.Context, token, parent, name string) (FileItem, error)
	// CreateFile makes a new file in a folder of the person's drive from
	// content of the length named, and answers it as the service has it:
	// its id, its stamp, and its name, which is another where the service
	// already had one of that name.
	CreateFile(ctx context.Context, token, parent, name string, content io.Reader, size int64) (FileItem, error)
	// UpdateFile replaces a file's content. item names the file and the
	// stamp the bridge knows; the answer carries the new stamp.
	// errOutsideChanged where the file is another version by now or gone,
	// errReadOnly for a document of the service's own.
	UpdateFile(ctx context.Context, token string, item FileItem, content io.Reader, size int64) (FileItem, error)
	// MoveFile gives a file another name, another folder or both, and
	// leaves its content alone.
	MoveFile(ctx context.Context, token string, item FileItem, parent, name string) (FileItem, error)
	// TrashFile moves a file or a folder to the service's trash; it never
	// deletes for good. A file goes only while it is still at the stamp the
	// bridge knows, a folder only once it is empty: errOutsideChanged
	// otherwise. What is gone already is gone.
	TrashFile(ctx context.Context, token string, item FileItem) error

	// CreateEvent makes an event in a calendar and answers its id and
	// stamp. errUnsendable for an event of a form the service does not take.
	CreateEvent(ctx context.Context, token string, calendar Calendar, ev Event) (Event, error)
	// UpdateEvent changes an event to what ev says, writing only the fields
	// the bridge maps and of those only the ones that differ from what the
	// service has. ev names the event and the stamp the bridge knows; the
	// answer carries the new stamp. errOutsideChanged where the event is
	// another version by now or gone; errReadOnly for an event with
	// attendees or one somebody else organizes. Nobody is sent anything.
	UpdateEvent(ctx context.Context, token string, calendar Calendar, ev Event) (Event, error)
	// DeleteEvent takes an event away, under the conditions of UpdateEvent.
	// An event that is gone already is gone.
	DeleteEvent(ctx context.Context, token string, calendar Calendar, ev Event) error

	// CreateContact makes a contact and answers its id and stamp.
	CreateContact(ctx context.Context, token string, c Contact) (Contact, error)
	// UpdateContact changes a contact to what c says, writing only the
	// fields the bridge maps and of those only the ones that differ from
	// what the service has. errOutsideChanged where the contact is another
	// version by now or gone.
	UpdateContact(ctx context.Context, token string, c Contact) (Contact, error)
	// DeleteContact takes a contact away while it is still at the stamp the
	// bridge knows. A contact that is gone already is gone.
	DeleteContact(ctx context.Context, token string, c Contact) error
}

// errUnavailable is a file the outside service lists and does not give out:
// one it judges harmful, or one too large for it to convert.
var errUnavailable = errors.New("the outside service does not give this file out")

var (
	// errOutsideChanged is an item that is not at the version the bridge
	// knows anymore: it changed at the outside service meanwhile. Nothing is
	// written; the next reading brings the change.
	errOutsideChanged = errors.New("the item changed at the outside service meanwhile")
	// errReadOnly is an item the bridge never writes back: a document the
	// service converts on the way, an event with attendees or one somebody
	// else organizes.
	errReadOnly = errors.New("the item is one the bridge does not write back")
	// errUnsendable is an entry of the home in a form the outside service
	// does not take, or one the bridge cannot read.
	errUnsendable = errors.New("the entry is of a form that is not written back")
)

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
	// Shared says the event has attendees or is organized by somebody else.
	// Such an event stays read-only: it is never written back.
	Shared   bool
	Modified time.Time
}

// readOnly reports whether an event is one that is never written back.
func (ev Event) readOnly() bool {
	return ev.Shared || len(ev.Attendees) > 0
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
