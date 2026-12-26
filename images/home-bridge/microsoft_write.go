// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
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

// What the bridge writes to Microsoft 365, for a kind that goes both ways.
// Every change of something that is there starts with a look at it: the
// version the bridge knows must still be the one Graph has. Graph is then
// told that version again where it takes one (If-Match), so that a change
// made in the moment between is not written over either.

const (
	// graphSimpleUpload is the largest content Graph takes in one request
	// to .../content; anything larger goes through an upload session.
	graphSimpleUpload = int64(4) << 20
	// graphChunk is how much of a file one request of an upload session
	// carries. Graph asks for a multiple of 320 KiB.
	graphChunk = 16 * 320 * 1024
)

// graphItemFields are what the bridge reads of a drive item it wrote or is
// about to write.
const graphItemFields = "id,name,eTag,cTag,size,file,folder,parentReference"

// place is the address of a folder of the drive: by its id, or the top.
func (m *Microsoft) place(parent string) string {
	if parent == "" {
		return m.base + "/me/drive/root"
	}
	return m.base + "/me/drive/items/" + url.PathEscape(parent)
}

// fileOf is a drive item Graph answered, as the bridge keeps it.
func fileOf(it driveItem, parent string) FileItem {
	out := FileItem{ID: it.ID, Name: it.Name, Parent: parent, Folder: it.Folder != nil, Size: -1}
	if !out.Folder {
		out.Stamp = it.stamp()
		if it.Size != nil {
			out.Size = *it.Size
		}
	}
	return out
}

// look reads a drive item as it is now; ok is false where it is gone.
func (m *Microsoft) look(ctx context.Context, token, id string) (driveItem, bool, error) {
	var it driveItem
	err := m.api.getJSON(ctx, m.base+"/me/drive/items/"+url.PathEscape(id)+"?$select="+graphItemFields, token, nil, &it)
	if statusOf(err) == http.StatusNotFound {
		return driveItem{}, false, nil
	}
	return it, err == nil, err
}

// changed turns Graph's refusal of a version (412) into errOutsideChanged.
func changed(err error) error {
	if code := statusOf(err); code == http.StatusPreconditionFailed || code == http.StatusNotFound {
		return errOutsideChanged
	}
	return err
}

// CreateFolder makes a folder. Where the folder it is made in already has
// something of that name, Graph gives the new one another name.
func (m *Microsoft) CreateFolder(ctx context.Context, token, parent, name string) (FileItem, error) {
	var it driveItem
	err := m.api.sendJSON(ctx, http.MethodPost, m.place(parent)+"/children", token, nil, map[string]any{
		"name":                              name,
		"folder":                            map[string]any{},
		"@microsoft.graph.conflictBehavior": "rename",
	}, &it)
	if err != nil {
		return FileItem{}, err
	}
	return fileOf(it, parent), nil
}

// CreateFile uploads a new file, in one request up to 4 MiB and through an
// upload session above. Where the folder already has a file of that name,
// Graph gives the new one another name rather than replacing the other.
func (m *Microsoft) CreateFile(ctx context.Context, token, parent, name string, content io.Reader, size int64) (FileItem, error) {
	at := m.place(parent) + ":/" + url.PathEscape(name) + ":"
	it, err := m.put(ctx, token, at, "rename", "", content, size)
	if err != nil {
		return FileItem{}, err
	}
	return fileOf(it, parent), nil
}

// UpdateFile replaces a file's content while the file is still the version
// the bridge knows.
func (m *Microsoft) UpdateFile(ctx context.Context, token string, item FileItem, content io.Reader, size int64) (FileItem, error) {
	now, ok, err := m.look(ctx, token, item.ID)
	if err != nil {
		return FileItem{}, err
	}
	if !ok || now.Folder != nil || now.stamp() != item.Stamp {
		return FileItem{}, errOutsideChanged
	}
	it, err := m.put(ctx, token, m.base+"/me/drive/items/"+url.PathEscape(item.ID), "replace", now.ETag, content, size)
	if err != nil {
		return FileItem{}, changed(err)
	}
	return fileOf(it, item.Parent), nil
}

// put sends a file's content to an address of the drive (an item, or a
// name in a folder): at/content takes it in one request, and
// at/createUploadSession opens a session for a larger one.
func (m *Microsoft) put(ctx context.Context, token, at, conflict, ifMatch string, content io.Reader, size int64) (driveItem, error) {
	if size < 0 {
		return driveItem{}, fmt.Errorf("a file of unknown length cannot be uploaded")
	}
	header := http.Header{}
	if ifMatch != "" {
		header.Set("If-Match", ifMatch)
	}
	var it driveItem
	if size <= graphSimpleUpload {
		header.Set("Content-Type", "application/octet-stream")
		target := at + "/content"
		if conflict != "replace" {
			// Replacing is what a write to an item's own content does; only
			// a new name in a folder needs to say what happens to a twin.
			target += "?@microsoft.graph.conflictBehavior=" + conflict
		}
		resp, err := m.api.upload(ctx, http.MethodPut, target, token, header, content, size)
		if err != nil {
			return driveItem{}, err
		}
		defer drain(resp)
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
			return driveItem{}, answered(resp)
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxDocument)).Decode(&it); err != nil {
			return driveItem{}, fmt.Errorf("Graph's answer to an upload was not read: %w", err)
		}
		return it, nil
	}
	var session struct {
		UploadURL string `json:"uploadUrl"`
	}
	err := m.api.sendJSON(ctx, http.MethodPost, at+"/createUploadSession", token, header, map[string]any{
		"item": map[string]any{"@microsoft.graph.conflictBehavior": conflict},
	}, &session)
	if err != nil {
		return driveItem{}, err
	}
	// The session's address is its own credential, at a host of Graph's
	// choosing: it is asked over https only (a stand-in for Graph in a test
	// answers in its own scheme) and without the person's credential.
	u, perr := url.Parse(session.UploadURL)
	if perr != nil || u.Host == "" || (u.Scheme != "https" && !strings.HasPrefix(m.base, u.Scheme+"://")) {
		return driveItem{}, fmt.Errorf("Graph named no address the bridge can upload to")
	}
	buf := make([]byte, graphChunk)
	for sent := int64(0); sent < size; {
		n, err := io.ReadFull(content, buf[:min(int64(graphChunk), size-sent)])
		if err != nil {
			m.abandon(ctx, session.UploadURL)
			return driveItem{}, fmt.Errorf("the content broke off: %w", err)
		}
		h := http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", sent, sent+int64(n)-1, size)}}
		resp, err := m.api.upload(ctx, http.MethodPut, session.UploadURL, "", h, bytes.NewReader(buf[:n]), int64(n))
		if err != nil {
			m.abandon(ctx, session.UploadURL)
			return driveItem{}, err
		}
		sent += int64(n)
		switch resp.StatusCode {
		case http.StatusAccepted:
			drain(resp)
			if sent == size {
				return driveItem{}, fmt.Errorf("Graph took a whole file and made none of it")
			}
		case http.StatusOK, http.StatusCreated:
			err := json.NewDecoder(io.LimitReader(resp.Body, maxDocument)).Decode(&it)
			drain(resp)
			if err != nil {
				return driveItem{}, fmt.Errorf("Graph's answer to an upload was not read: %w", err)
			}
			return it, nil
		default:
			err := answered(resp)
			drain(resp)
			m.abandon(ctx, session.UploadURL)
			return driveItem{}, err
		}
	}
	return driveItem{}, fmt.Errorf("Graph took a whole file and made none of it")
}

// abandon ends an upload session that will not be finished, so Graph keeps
// no part of a file around for it.
func (m *Microsoft) abandon(ctx context.Context, session string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), apiTimeout)
	defer cancel()
	if resp, err := m.api.send(ctx, http.MethodDelete, session, "", nil, nil); err == nil {
		drain(resp)
	}
}

// MoveFile renames a file, moves it, or both.
func (m *Microsoft) MoveFile(ctx context.Context, token string, item FileItem, parent, name string) (FileItem, error) {
	body := map[string]any{"name": name}
	if parent != item.Parent {
		target := parent
		if target == "" {
			// A move to the top names the top by its id: Graph takes no
			// other name for it here.
			var root driveItem
			if err := m.api.getJSON(ctx, m.base+"/me/drive/root?$select=id", token, nil, &root); err != nil {
				return FileItem{}, err
			}
			target = root.ID
		}
		body["parentReference"] = map[string]any{"id": target}
	}
	var it driveItem
	err := m.api.sendJSON(ctx, http.MethodPatch, m.base+"/me/drive/items/"+url.PathEscape(item.ID)+"?$select="+graphItemFields, token, nil, body, &it)
	if err != nil {
		return FileItem{}, changed(err)
	}
	return fileOf(it, parent), nil
}

// TrashFile deletes a drive item, which at OneDrive moves it to the recycle
// bin: the person finds it there and can put it back. Graph has no request
// that deletes for good on this path, and the bridge uses no other.
func (m *Microsoft) TrashFile(ctx context.Context, token string, item FileItem) error {
	now, ok, err := m.look(ctx, token, item.ID)
	if err != nil || !ok {
		return err
	}
	if now.Folder != nil {
		if now.Folder.ChildCount > 0 {
			return errOutsideChanged
		}
	} else if now.stamp() != item.Stamp {
		return errOutsideChanged
	}
	header := http.Header{}
	if now.ETag != "" {
		header.Set("If-Match", now.ETag)
	}
	err = m.api.sendJSON(ctx, http.MethodDelete, m.base+"/me/drive/items/"+url.PathEscape(item.ID), token, header, nil, nil)
	if statusOf(err) == http.StatusNotFound {
		return nil
	}
	return changed(err)
}

// graphText asks Graph for descriptions as plain text.
var graphText = http.Header{"Prefer": {`outlook.body-content-type="text"`}}

// lookEvent reads an event as it is now; ok is false where it is gone.
func (m *Microsoft) lookEvent(ctx context.Context, token, id string) (graphEvent, bool, error) {
	var ge graphEvent
	err := m.api.getJSON(ctx, m.base+"/me/events/"+url.PathEscape(id)+"?$select="+graphEventFields, token, graphText, &ge)
	if statusOf(err) == http.StatusNotFound {
		return graphEvent{}, false, nil
	}
	return ge, err == nil, err
}

// graphWhen is a time as Graph takes it: the hour in a zone and the zone.
func graphWhen(t time.Time, zone string) map[string]any {
	if zone == "" {
		zone = "UTC"
	}
	return map[string]any{"dateTime": t.In(zoneOf(zone)).Format(graphLocal), "timeZone": zone}
}

// graphEventBody is an event's fields as Graph takes them: all that the
// bridge maps (only is nil), or those of them that are named. zone is the
// zone an all-day event's days are written in.
func graphEventBody(ev Event, only map[string]bool, zone string) (map[string]any, error) {
	body := map[string]any{}
	has := func(field string) bool { return only == nil || only[field] }
	if has("summary") {
		body["subject"] = ev.Summary
	}
	if has("description") {
		body["body"] = map[string]any{"contentType": "text", "content": ev.Description}
	}
	if has("location") {
		body["location"] = map[string]any{"displayName": ev.Location}
	}
	if has("time") {
		body["isAllDay"] = ev.AllDay
		if ev.AllDay {
			// An all-day event starts and ends at midnight in one zone; the
			// days are the dates as written.
			if zone == "" {
				zone = "UTC"
			}
			body["start"] = map[string]any{"dateTime": ev.Start.Format("2006-01-02") + "T00:00:00", "timeZone": zone}
			body["end"] = map[string]any{"dateTime": ev.End.Format("2006-01-02") + "T00:00:00", "timeZone": zone}
		} else {
			body["start"] = graphWhen(ev.Start, ev.Zone)
			body["end"] = graphWhen(ev.End, ev.Zone)
		}
	}
	if has("recurrence") {
		if len(ev.Recurrence) == 0 {
			if only != nil {
				body["recurrence"] = nil
			}
		} else {
			rec, err := graphRecurrenceOf(ev)
			if err != nil {
				return nil, err
			}
			body["recurrence"] = rec
		}
	}
	return body, nil
}

var (
	graphDayNames   = map[string]string{"SU": "sunday", "MO": "monday", "TU": "tuesday", "WE": "wednesday", "TH": "thursday", "FR": "friday", "SA": "saturday"}
	graphIndexNames = map[int]string{1: "first", 2: "second", 3: "third", 4: "fourth", -1: "last"}
)

// graphRecurrenceOf is a series' rule as Graph takes it: the other way of
// graphRule, for the rules that one writes. A series with anything else to
// it (single days taken out or added, a rule by the hour or by the week of
// the year) is errUnsendable: Graph has no such master, and a series sent
// without it would be another series.
func graphRecurrenceOf(ev Event) (map[string]any, error) {
	unsendable := func(why string) (map[string]any, error) {
		return nil, fmt.Errorf("%w: %s", errUnsendable, why)
	}
	if len(ev.Recurrence) != 1 || !strings.HasPrefix(strings.ToUpper(ev.Recurrence[0]), "RRULE:") {
		return unsendable("a series with more than one rule to it")
	}
	rule := map[string]string{}
	for _, p := range strings.Split(strings.TrimSpace(ev.Recurrence[0])[len("RRULE:"):], ";") {
		key, value, _ := strings.Cut(p, "=")
		rule[strings.ToUpper(strings.TrimSpace(key))] = strings.ToUpper(strings.TrimSpace(value))
	}
	for key := range rule {
		switch key {
		case "FREQ", "INTERVAL", "COUNT", "UNTIL", "BYDAY", "BYMONTHDAY", "BYMONTH", "BYSETPOS", "WKST":
		default:
			return unsendable("a rule by " + key)
		}
	}
	number := func(key string) (int, bool) {
		n, err := strconv.Atoi(rule[key])
		return n, err == nil
	}
	loc := time.UTC
	if !ev.AllDay {
		loc = zoneOf(ev.Zone)
	}
	start := ev.Start.In(loc)

	// BYDAY is days, or one day with its place in the month before it.
	var days []string
	index := 0
	if by := rule["BYDAY"]; by != "" {
		for _, d := range strings.Split(by, ",") {
			if len(d) < 2 || graphDayNames[d[len(d)-2:]] == "" {
				return unsendable("a rule by a day that is none")
			}
			if len(d) > 2 {
				n, err := strconv.Atoi(d[:len(d)-2])
				if err != nil || (index != 0 && index != n) {
					return unsendable("a rule by days at several places")
				}
				index = n
			}
			days = append(days, graphDayNames[d[len(d)-2:]])
		}
	}
	if pos, ok := number("BYSETPOS"); ok {
		if index != 0 {
			return unsendable("a rule with two places")
		}
		index = pos
	} else if rule["BYSETPOS"] != "" {
		return unsendable("a rule with several places")
	}
	pattern := map[string]any{"interval": 1}
	if n, ok := number("INTERVAL"); ok && n > 0 {
		pattern["interval"] = n
	}
	relative := func() error {
		name := graphIndexNames[index]
		if name == "" || len(days) == 0 {
			return fmt.Errorf("%w: a rule by a place Graph has no name for", errUnsendable)
		}
		pattern["daysOfWeek"], pattern["index"] = days, name
		return nil
	}
	monthDay := func() (int, error) {
		if rule["BYMONTHDAY"] == "" {
			return start.Day(), nil
		}
		n, ok := number("BYMONTHDAY")
		if !ok || n < 1 || n > 31 {
			return 0, fmt.Errorf("%w: a rule by several days of the month", errUnsendable)
		}
		return n, nil
	}
	month := int(start.Month())
	if rule["BYMONTH"] != "" {
		n, ok := number("BYMONTH")
		if !ok || n < 1 || n > 12 {
			return unsendable("a rule by several months")
		}
		month = n
	}
	switch rule["FREQ"] {
	case "DAILY":
		if len(days) > 0 || rule["BYMONTHDAY"] != "" || rule["BYMONTH"] != "" || index != 0 {
			return unsendable("a daily rule by days")
		}
		pattern["type"] = "daily"
	case "WEEKLY":
		if index != 0 || rule["BYMONTHDAY"] != "" || rule["BYMONTH"] != "" {
			return unsendable("a weekly rule by more than days")
		}
		if len(days) == 0 {
			days = []string{strings.ToLower(start.Weekday().String())}
		}
		pattern["type"], pattern["daysOfWeek"] = "weekly", days
		pattern["firstDayOfWeek"] = "sunday"
		if wkst := graphDayNames[rule["WKST"]]; wkst != "" {
			pattern["firstDayOfWeek"] = wkst
		}
	case "MONTHLY":
		if rule["BYMONTH"] != "" {
			return unsendable("a monthly rule by months")
		}
		if len(days) > 0 {
			if rule["BYMONTHDAY"] != "" {
				return unsendable("a rule by days of the week and of the month")
			}
			pattern["type"] = "relativeMonthly"
			if err := relative(); err != nil {
				return nil, err
			}
		} else {
			day, err := monthDay()
			if err != nil {
				return nil, err
			}
			pattern["type"], pattern["dayOfMonth"] = "absoluteMonthly", day
		}
	case "YEARLY":
		pattern["month"] = month
		if len(days) > 0 {
			if rule["BYMONTHDAY"] != "" {
				return unsendable("a rule by days of the week and of the month")
			}
			pattern["type"] = "relativeYearly"
			if err := relative(); err != nil {
				return nil, err
			}
		} else {
			day, err := monthDay()
			if err != nil {
				return nil, err
			}
			pattern["type"], pattern["dayOfMonth"] = "absoluteYearly", day
		}
	default:
		return unsendable("a rule Graph has no pattern for")
	}

	span := map[string]any{"type": "noEnd", "startDate": start.Format("2006-01-02")}
	if !ev.AllDay && ev.Zone != "" {
		// Graph takes IANA names for time zones beside the Windows ones.
		span["recurrenceTimeZone"] = ev.Zone
	}
	switch {
	case rule["COUNT"] != "":
		n, ok := number("COUNT")
		if !ok || n < 1 {
			return unsendable("a rule with a count that is none")
		}
		span["type"], span["numberOfOccurrences"] = "numbered", n
	case rule["UNTIL"] != "":
		// The last day the series may fall on, in the series' zone.
		var until time.Time
		var err error
		switch v := rule["UNTIL"]; {
		case len(v) == len(icalDate):
			until, err = time.Parse(icalDate, v)
		case strings.HasSuffix(v, "Z"):
			if until, err = time.Parse(icalUTC, v); err == nil {
				until = until.In(loc)
			}
		default:
			until, err = time.ParseInLocation(icalLocal, v, loc)
		}
		if err != nil {
			return unsendable("a rule with an end that is none")
		}
		span["type"], span["endDate"] = "endDate", until.Format("2006-01-02")
	}
	return map[string]any{"pattern": pattern, "range": span}, nil
}

// eventOf is what the bridge keeps of an event Graph answered a write with.
func eventOf(ge graphEvent) Event {
	return Event{ID: ge.ID, Stamp: ge.LastModifiedDateTime}
}

// CreateEvent makes an event in a calendar. An event the bridge sends has
// no attendees, so Graph sends nobody anything.
func (m *Microsoft) CreateEvent(ctx context.Context, token string, calendar Calendar, ev Event) (Event, error) {
	if ev.readOnly() {
		return Event{}, errReadOnly
	}
	body, err := graphEventBody(ev, nil, "")
	if err != nil {
		return Event{}, err
	}
	var ge graphEvent
	target := m.base + "/me/calendars/" + url.PathEscape(calendar.ID) + "/events"
	if err := m.api.sendJSON(ctx, http.MethodPost, target, token, nil, body, &ge); err != nil {
		return Event{}, err
	}
	if ge.ID == "" {
		return Event{}, fmt.Errorf("Graph made an event and named none")
	}
	return eventOf(ge), nil
}

// current reads an event the bridge is about to write and checks that it
// may: that it is still the version the bridge knows, and not one with
// attendees or of somebody else's making. ok is false where it is gone.
func (m *Microsoft) current(ctx context.Context, token string, ev Event) (graphEvent, Event, bool, error) {
	ge, ok, err := m.lookEvent(ctx, token, ev.ID)
	if err != nil || !ok {
		return graphEvent{}, Event{}, false, err
	}
	now, err := graphToEvent(ge)
	if err != nil {
		return graphEvent{}, Event{}, true, fmt.Errorf("%w: its time at Graph is not read", errUnsendable)
	}
	if ge.LastModifiedDateTime != ev.Stamp {
		return graphEvent{}, Event{}, true, errOutsideChanged
	}
	if now.readOnly() || ev.readOnly() || ge.Type == "occurrence" || ge.Type == "exception" {
		return graphEvent{}, Event{}, true, errReadOnly
	}
	return ge, now, true, nil
}

// UpdateEvent patches an event with the mapped fields that differ, and with
// nothing where none does. Whether Graph holds a PATCH of an event to the
// version named in If-Match is not something its reference says; the look
// before it is what the bridge relies on.
func (m *Microsoft) UpdateEvent(ctx context.Context, token string, _ Calendar, ev Event) (Event, error) {
	ge, now, ok, err := m.current(ctx, token, ev)
	if err != nil {
		return Event{}, err
	}
	if !ok {
		return Event{}, errOutsideChanged
	}
	diff := eventDiff(now, ev)
	if len(diff) == 0 {
		return Event{ID: ev.ID, Stamp: ev.Stamp}, nil
	}
	body, err := graphEventBody(ev, diff, ge.Start.TimeZone)
	if err != nil {
		return Event{}, err
	}
	header := http.Header{}
	if ge.ETag != "" {
		header.Set("If-Match", ge.ETag)
	}
	var out graphEvent
	target := m.base + "/me/events/" + url.PathEscape(ev.ID) + "?$select=id,lastModifiedDateTime"
	if err := m.api.sendJSON(ctx, http.MethodPatch, target, token, header, body, &out); err != nil {
		return Event{}, changed(err)
	}
	out.ID = ev.ID
	return eventOf(out), nil
}

// DeleteEvent deletes an event, which at Outlook moves it to the Deleted
// Items folder: the person can put it back from there. An event the bridge
// deletes has no attendees, so nobody is sent a cancellation.
func (m *Microsoft) DeleteEvent(ctx context.Context, token string, _ Calendar, ev Event) error {
	ge, _, ok, err := m.current(ctx, token, ev)
	if err != nil || !ok {
		return err
	}
	header := http.Header{}
	if ge.ETag != "" {
		header.Set("If-Match", ge.ETag)
	}
	err = m.api.sendJSON(ctx, http.MethodDelete, m.base+"/me/events/"+url.PathEscape(ev.ID), token, header, nil, nil)
	if statusOf(err) == http.StatusNotFound {
		return nil
	}
	return changed(err)
}

// graphContactBody is a contact's fields as Graph takes them: all that the
// bridge maps (only is nil), or those of them that are named. Graph keeps
// one mobile number and three addresses (work, home, other); of several the
// first of each sort is sent.
func graphContactBody(c Contact, only map[string]bool) map[string]any {
	body := map[string]any{}
	has := func(field string) bool { return only == nil || only[field] }
	if has("names") {
		body["givenName"], body["surname"], body["middleName"] = c.Given, c.Family, c.Middle
		if c.FullName != "" || only != nil {
			body["displayName"] = c.FullName
		}
	}
	if has("emails") {
		emails := []map[string]any{}
		for _, e := range c.Emails {
			emails = append(emails, map[string]any{"address": e.Value, "name": e.Value})
		}
		body["emailAddresses"] = emails
	}
	if has("phones") {
		mobile, work, home := "", []string{}, []string{}
		for _, p := range c.Phones {
			switch {
			case p.Type == "work":
				work = append(work, p.Value)
			case p.Type == "home":
				home = append(home, p.Value)
			case mobile == "":
				mobile = p.Value
			default:
				home = append(home, p.Value)
			}
		}
		body["mobilePhone"], body["businessPhones"], body["homePhones"] = mobile, work, home
	}
	if has("addresses") {
		slots := map[string]map[string]any{"businessAddress": {}, "homeAddress": {}, "otherAddress": {}}
		filled := map[string]bool{}
		for _, a := range c.Addresses {
			slot := map[string]string{"work": "businessAddress", "home": "homeAddress"}[a.Type]
			if slot == "" {
				slot = "otherAddress"
			}
			if filled[slot] {
				continue
			}
			filled[slot] = true
			slots[slot] = map[string]any{"street": a.Street, "city": a.City, "state": a.Region, "postalCode": a.Zip, "countryOrRegion": a.Country}
		}
		for slot, address := range slots {
			if filled[slot] || only != nil {
				body[slot] = address
			}
		}
	}
	if has("organization") {
		body["companyName"], body["department"], body["jobTitle"] = c.Company, c.Department, c.Title
	}
	if has("birthday") {
		// A day, written at noon so that no time zone turns it into the day
		// before; a birthday without a year gets the year Outlook writes for
		// such a one.
		switch {
		case strings.HasPrefix(c.Birthday, "--") && len(c.Birthday) == 7:
			body["birthday"] = "1604-" + c.Birthday[2:] + "T11:59:00Z"
		case len(c.Birthday) == 10:
			body["birthday"] = c.Birthday + "T11:59:00Z"
		case only != nil:
			body["birthday"] = nil
		}
	}
	if has("note") {
		body["personalNotes"] = c.Note
	}
	return body
}

// CreateContact makes a contact in the person's own contacts folder.
func (m *Microsoft) CreateContact(ctx context.Context, token string, c Contact) (Contact, error) {
	var gc graphContact
	if err := m.api.sendJSON(ctx, http.MethodPost, m.base+"/me/contacts", token, nil, graphContactBody(c, nil), &gc); err != nil {
		return Contact{}, err
	}
	if gc.ID == "" {
		return Contact{}, fmt.Errorf("Graph made a contact and named none")
	}
	return Contact{ID: gc.ID, Stamp: gc.LastModifiedDateTime}, nil
}

// lookContact reads a contact as it is now; ok is false where it is gone.
func (m *Microsoft) lookContact(ctx context.Context, token, id string) (graphContact, bool, error) {
	var gc graphContact
	err := m.api.getJSON(ctx, m.base+"/me/contacts/"+url.PathEscape(id)+"?$select="+graphContactFields, token, nil, &gc)
	if statusOf(err) == http.StatusNotFound {
		return graphContact{}, false, nil
	}
	return gc, err == nil, err
}

// UpdateContact patches a contact with the mapped fields that differ.
func (m *Microsoft) UpdateContact(ctx context.Context, token string, c Contact) (Contact, error) {
	gc, ok, err := m.lookContact(ctx, token, c.ID)
	if err != nil {
		return Contact{}, err
	}
	if !ok || gc.LastModifiedDateTime != c.Stamp {
		return Contact{}, errOutsideChanged
	}
	diff := contactDiff(graphToContact(gc), c)
	if len(diff) == 0 {
		return Contact{ID: c.ID, Stamp: c.Stamp}, nil
	}
	header := http.Header{}
	if gc.ETag != "" {
		header.Set("If-Match", gc.ETag)
	}
	var out graphContact
	target := m.base + "/me/contacts/" + url.PathEscape(c.ID) + "?$select=id,lastModifiedDateTime"
	if err := m.api.sendJSON(ctx, http.MethodPatch, target, token, header, graphContactBody(c, diff), &out); err != nil {
		return Contact{}, changed(err)
	}
	return Contact{ID: c.ID, Stamp: out.LastModifiedDateTime}, nil
}

// DeleteContact deletes a contact, which at Outlook moves it to the Deleted
// Items folder: the person can put it back from there.
func (m *Microsoft) DeleteContact(ctx context.Context, token string, c Contact) error {
	gc, ok, err := m.lookContact(ctx, token, c.ID)
	if err != nil || !ok {
		return err
	}
	if gc.LastModifiedDateTime != c.Stamp {
		return errOutsideChanged
	}
	header := http.Header{}
	if gc.ETag != "" {
		header.Set("If-Match", gc.ETag)
	}
	err = m.api.sendJSON(ctx, http.MethodDelete, m.base+"/me/contacts/"+url.PathEscape(c.ID), token, header, nil, nil)
	if statusOf(err) == http.StatusNotFound {
		return nil
	}
	return changed(err)
}
