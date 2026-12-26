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

// What the bridge writes to Google Workspace, for a kind that goes both
// ways. Every change of something that is there starts with a look at it:
// the version the bridge knows must still be the one Google has. Calendar
// and People are then told that version again (If-Match, the contact's
// etag), so that a change made in the moment between is not written over
// either. Drive v3 takes no such condition: there the look is all there is.

// folderOf is the folder of the drive a file is made in or moved to: by
// its id, or the top by the name Drive has for it.
func folderOf(parent string) string {
	if parent == "" {
		return "root"
	}
	return parent
}

// madeOf is a file Drive answered a write with, as the bridge keeps it.
func madeOf(f driveFile, parent string) FileItem {
	it := FileItem{ID: f.ID, Name: f.Name, Parent: parent, Folder: f.MimeType == googleFolder, Size: -1}
	if !it.Folder {
		it.Stamp = f.stamp()
		if n, err := strconv.ParseInt(f.Size, 10, 64); err == nil {
			it.Size = n
		}
	}
	return it
}

// look reads a file of the drive as it is now; ok is false where it is
// gone or in the trash.
func (g *Google) look(ctx context.Context, token, id string) (driveFile, bool, error) {
	var f driveFile
	err := g.api.getJSON(ctx, g.drive+"/files/"+url.PathEscape(id)+"?fields="+url.QueryEscape(driveFileFields), token, nil, &f)
	if statusOf(err) == http.StatusNotFound {
		return driveFile{}, false, nil
	}
	if err != nil {
		return driveFile{}, false, err
	}
	return f, !f.Trashed, nil
}

// CreateFolder makes a folder. Drive lets two things in a folder have one
// name; the home then tells them apart by a mark.
func (g *Google) CreateFolder(ctx context.Context, token, parent, name string) (FileItem, error) {
	var f driveFile
	target := g.drive + "/files?fields=" + url.QueryEscape(driveFileFields)
	err := g.api.sendJSON(ctx, http.MethodPost, target, token, nil, map[string]any{
		"name": name, "mimeType": googleFolder, "parents": []string{folderOf(parent)},
	}, &f)
	if err != nil {
		return FileItem{}, err
	}
	return madeOf(f, parent), nil
}

// CreateFile uploads a new file as it is: Drive converts nothing. The
// content goes through a resumable upload, sent in one piece.
func (g *Google) CreateFile(ctx context.Context, token, parent, name string, content io.Reader, size int64) (FileItem, error) {
	meta := map[string]any{"name": name, "parents": []string{folderOf(parent)}}
	var f driveFile
	var err error
	if size == 0 {
		// A file with nothing in it is its description alone.
		err = g.api.sendJSON(ctx, http.MethodPost, g.drive+"/files?fields="+url.QueryEscape(driveFileFields), token, nil, meta, &f)
	} else {
		f, err = g.resumable(ctx, token, http.MethodPost, g.upload+"/files", meta, content, size)
	}
	if err != nil {
		return FileItem{}, err
	}
	return madeOf(f, parent), nil
}

// UpdateFile replaces a file's content while the file is still the version
// the bridge knows. One of Google's own documents is never written: the
// home's copy of it is a conversion, and sending that would replace the
// document with it.
func (g *Google) UpdateFile(ctx context.Context, token string, item FileItem, content io.Reader, size int64) (FileItem, error) {
	now, ok, err := g.look(ctx, token, item.ID)
	if err != nil {
		return FileItem{}, err
	}
	if !ok {
		return FileItem{}, errOutsideChanged
	}
	if now.own() {
		return FileItem{}, errReadOnly
	}
	if now.stamp() != item.Stamp {
		return FileItem{}, errOutsideChanged
	}
	f, err := g.resumable(ctx, token, http.MethodPatch, g.upload+"/files/"+url.PathEscape(item.ID), map[string]any{}, content, size)
	if err != nil {
		if statusOf(err) == http.StatusNotFound {
			return FileItem{}, errOutsideChanged
		}
		return FileItem{}, err
	}
	return madeOf(f, item.Parent), nil
}

// resumable sends a file's description and then its content: the first
// request opens a session at an address Drive names, the second sends the
// content there in one piece.
func (g *Google) resumable(ctx context.Context, token, method, target string, meta map[string]any, content io.Reader, size int64) (driveFile, error) {
	if size < 0 {
		return driveFile{}, fmt.Errorf("a file of unknown length cannot be uploaded")
	}
	encoded, err := json.Marshal(meta)
	if err != nil {
		return driveFile{}, err
	}
	open, cancel := context.WithTimeout(ctx, apiTimeout+maxWait*(maxTries-1))
	defer cancel()
	resp, err := g.api.send(open, method, target+"?uploadType=resumable&fields="+url.QueryEscape(driveFileFields), token, http.Header{
		"Content-Type":            {"application/json; charset=UTF-8"},
		"X-Upload-Content-Type":   {"application/octet-stream"},
		"X-Upload-Content-Length": {strconv.FormatInt(size, 10)},
	}, encoded)
	if err != nil {
		return driveFile{}, err
	}
	if resp.StatusCode != http.StatusOK {
		err := answered(resp)
		drain(resp)
		return driveFile{}, err
	}
	session := resp.Header.Get("Location")
	drain(resp)
	// The session is at Drive's own address for uploads; the person's
	// credential goes nowhere else.
	base, _ := url.Parse(g.upload)
	u, perr := url.Parse(session)
	if perr != nil || base == nil || u.Host != base.Host || u.Scheme != base.Scheme {
		return driveFile{}, fmt.Errorf("Drive named no address the bridge can upload to")
	}
	sent, err := g.api.upload(ctx, http.MethodPut, session, token, http.Header{"Content-Type": {"application/octet-stream"}}, content, size)
	if err != nil {
		return driveFile{}, err
	}
	defer drain(sent)
	if sent.StatusCode != http.StatusOK && sent.StatusCode != http.StatusCreated {
		return driveFile{}, answered(sent)
	}
	var f driveFile
	if err := json.NewDecoder(io.LimitReader(sent.Body, maxDocument)).Decode(&f); err != nil {
		return driveFile{}, fmt.Errorf("Drive's answer to an upload was not read: %w", err)
	}
	return f, nil
}

// MoveFile renames a file, moves it from the folder it is in to another,
// or both.
func (g *Google) MoveFile(ctx context.Context, token string, item FileItem, parent, name string) (FileItem, error) {
	query := url.Values{"fields": {driveFileFields}}
	if parent != item.Parent {
		now, ok, err := g.look(ctx, token, item.ID)
		if err != nil {
			return FileItem{}, err
		}
		if !ok {
			return FileItem{}, errOutsideChanged
		}
		query.Set("addParents", folderOf(parent))
		if len(now.Parents) > 0 {
			query.Set("removeParents", strings.Join(now.Parents, ","))
		}
	}
	var f driveFile
	target := g.drive + "/files/" + url.PathEscape(item.ID) + "?" + query.Encode()
	if err := g.api.sendJSON(ctx, http.MethodPatch, target, token, nil, map[string]any{"name": name}, &f); err != nil {
		if statusOf(err) == http.StatusNotFound {
			return FileItem{}, errOutsideChanged
		}
		return FileItem{}, err
	}
	return madeOf(f, parent), nil
}

// TrashFile moves a file or a folder to Drive's trash, where the person
// finds it for about thirty days and can put it back. The bridge never asks
// Drive to delete: that request (DELETE files/{id}) skips the trash.
func (g *Google) TrashFile(ctx context.Context, token string, item FileItem) error {
	now, ok, err := g.look(ctx, token, item.ID)
	if err != nil || !ok {
		return err
	}
	if now.MimeType == googleFolder {
		var inside struct {
			Files []struct {
				ID string `json:"id"`
			} `json:"files"`
		}
		query := url.Values{
			"q":        {"'" + strings.ReplaceAll(item.ID, "'", `\'`) + "' in parents and trashed = false"},
			"pageSize": {"1"},
			"fields":   {"files(id)"},
		}
		if err := g.api.getJSON(ctx, g.drive+"/files?"+query.Encode(), token, nil, &inside); err != nil {
			return err
		}
		if len(inside.Files) > 0 {
			return errOutsideChanged
		}
	} else if now.stamp() != item.Stamp {
		return errOutsideChanged
	}
	target := g.drive + "/files/" + url.PathEscape(item.ID) + "?fields=id,trashed"
	err = g.api.sendJSON(ctx, http.MethodPatch, target, token, nil, map[string]any{"trashed": true}, nil)
	if statusOf(err) == http.StatusNotFound {
		return nil
	}
	return err
}

// googleEventBody is an event's fields as Calendar takes them: all that the
// bridge maps (only is nil), or those of them that are named. In a patch
// the half of a time that is not used is named as empty, so that an event
// that was all day stops being it and the other way round.
func googleEventBody(ev Event, only map[string]bool) map[string]any {
	body := map[string]any{}
	has := func(field string) bool { return only == nil || only[field] }
	if has("summary") {
		body["summary"] = ev.Summary
	}
	if has("description") {
		body["description"] = ev.Description
	}
	if has("location") {
		body["location"] = ev.Location
	}
	if has("time") {
		at := func(t time.Time) map[string]any {
			if ev.AllDay {
				when := map[string]any{"date": t.Format("2006-01-02")}
				if only != nil {
					when["dateTime"], when["timeZone"] = nil, nil
				}
				return when
			}
			// A series needs its zone named to keep its hour of the day.
			zone := ev.Zone
			if zone == "" {
				zone = "UTC"
			}
			when := map[string]any{"dateTime": t.In(zoneOf(zone)).Format(time.RFC3339), "timeZone": zone}
			if only != nil {
				when["date"] = nil
			}
			return when
		}
		body["start"], body["end"] = at(ev.Start), at(ev.End)
	}
	if has("recurrence") && (len(ev.Recurrence) > 0 || only != nil) {
		rules := []string{}
		for _, r := range ev.Recurrence {
			if !strings.ContainsAny(r, "\r\n") {
				rules = append(rules, strings.TrimSpace(r))
			}
		}
		body["recurrence"] = rules
	}
	return body
}

func (g *Google) eventURL(calendar Calendar, id string) string {
	target := g.calendar + "/calendars/" + url.PathEscape(calendar.ID) + "/events"
	if id != "" {
		target += "/" + url.PathEscape(id)
	}
	// Nobody is sent anything about what the bridge writes, whatever the
	// event is.
	return target + "?sendUpdates=none"
}

// CreateEvent makes an event in a calendar.
func (g *Google) CreateEvent(ctx context.Context, token string, calendar Calendar, ev Event) (Event, error) {
	if ev.readOnly() {
		return Event{}, errReadOnly
	}
	var ge googleEvent
	if err := g.api.sendJSON(ctx, http.MethodPost, g.eventURL(calendar, ""), token, nil, googleEventBody(ev, nil), &ge); err != nil {
		return Event{}, err
	}
	if ge.ID == "" {
		return Event{}, fmt.Errorf("Calendar made an event and named none")
	}
	return Event{ID: ge.ID, Stamp: googleStamp(ge)}, nil
}

func googleStamp(ge googleEvent) string {
	if ge.Updated != "" {
		return ge.Updated
	}
	return ge.ETag
}

// current reads an event the bridge is about to write and checks that it
// may: that it is still the version the bridge knows, and not one with
// attendees or of somebody else's making. ok is false where it is gone.
func (g *Google) current(ctx context.Context, token string, calendar Calendar, ev Event) (googleEvent, Event, bool, error) {
	var ge googleEvent
	target := g.calendar + "/calendars/" + url.PathEscape(calendar.ID) + "/events/" + url.PathEscape(ev.ID)
	err := g.api.getJSON(ctx, target, token, nil, &ge)
	if code := statusOf(err); code == http.StatusNotFound || code == http.StatusGone {
		return googleEvent{}, Event{}, false, nil
	}
	if err != nil {
		return googleEvent{}, Event{}, false, err
	}
	if ge.Status == "cancelled" {
		return googleEvent{}, Event{}, false, nil
	}
	now, err := googleToEvent(ge)
	if err != nil {
		return googleEvent{}, Event{}, true, fmt.Errorf("%w: its time at Calendar is not read", errUnsendable)
	}
	if googleStamp(ge) != ev.Stamp {
		return googleEvent{}, Event{}, true, errOutsideChanged
	}
	if now.readOnly() || ev.readOnly() || ge.RecurringEventID != "" {
		return googleEvent{}, Event{}, true, errReadOnly
	}
	return ge, now, true, nil
}

// UpdateEvent patches an event with the mapped fields that differ, and with
// nothing where none does. Calendar holds the patch to the version named
// in If-Match.
func (g *Google) UpdateEvent(ctx context.Context, token string, calendar Calendar, ev Event) (Event, error) {
	ge, now, ok, err := g.current(ctx, token, calendar, ev)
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
	header := http.Header{}
	if ge.ETag != "" {
		header.Set("If-Match", ge.ETag)
	}
	var out googleEvent
	if err := g.api.sendJSON(ctx, http.MethodPatch, g.eventURL(calendar, ev.ID), token, header, googleEventBody(ev, diff), &out); err != nil {
		return Event{}, changed(err)
	}
	return Event{ID: ev.ID, Stamp: googleStamp(out)}, nil
}

// DeleteEvent deletes an event, which moves it to the calendar's trash: the
// person finds it there for about thirty days and can put it back.
func (g *Google) DeleteEvent(ctx context.Context, token string, calendar Calendar, ev Event) error {
	ge, _, ok, err := g.current(ctx, token, calendar, ev)
	if err != nil || !ok {
		return err
	}
	header := http.Header{}
	if ge.ETag != "" {
		header.Set("If-Match", ge.ETag)
	}
	err = g.api.sendJSON(ctx, http.MethodDelete, g.eventURL(calendar, ev.ID), token, header, nil, nil)
	if code := statusOf(err); code == http.StatusNotFound || code == http.StatusGone {
		return nil
	}
	return changed(err)
}

// googleContactFieldsOf are People's names for what the bridge maps.
var googleContactFieldsOf = map[string]string{
	"names": "names", "emails": "emailAddresses", "phones": "phoneNumbers", "addresses": "addresses",
	"organization": "organizations", "birthday": "birthdays", "note": "biographies",
}

// googleType is a type as People names it.
func googleType(t string) string {
	if t == "cell" {
		return "mobile"
	}
	return t
}

// googleContactBody is a contact's fields as People takes them: all that
// the bridge maps (only is nil), or those of them that are named. People
// replaces a field whole, so each one named is sent whole.
func googleContactBody(c Contact, only map[string]bool) map[string]any {
	body := map[string]any{}
	has := func(field string) bool { return only == nil || only[field] }
	if has("names") {
		name := map[string]any{"givenName": c.Given, "familyName": c.Family, "middleName": c.Middle}
		if c.Given+c.Family+c.Middle == "" {
			name = map[string]any{"unstructuredName": c.FullName}
		}
		body["names"] = []map[string]any{name}
		if c.Given+c.Family+c.Middle+c.FullName == "" {
			body["names"] = []map[string]any{}
		}
	}
	typed := func(values []Typed) []map[string]any {
		out := []map[string]any{}
		for _, v := range values {
			entry := map[string]any{"value": v.Value}
			if t := googleType(v.Type); t != "" {
				entry["type"] = t
			}
			out = append(out, entry)
		}
		return out
	}
	if has("emails") {
		body["emailAddresses"] = typed(c.Emails)
	}
	if has("phones") {
		body["phoneNumbers"] = typed(c.Phones)
	}
	if has("addresses") {
		addresses := []map[string]any{}
		for _, a := range c.Addresses {
			entry := map[string]any{"streetAddress": a.Street, "city": a.City, "region": a.Region, "postalCode": a.Zip, "country": a.Country}
			if a.Type != "" {
				entry["type"] = a.Type
			}
			addresses = append(addresses, entry)
		}
		body["addresses"] = addresses
	}
	if has("organization") {
		body["organizations"] = []map[string]any{}
		if c.Company+c.Department+c.Title != "" {
			body["organizations"] = []map[string]any{{"name": c.Company, "department": c.Department, "title": c.Title}}
		}
	}
	if has("birthday") {
		body["birthdays"] = []map[string]any{}
		var year, month, day int
		switch b := c.Birthday; {
		case strings.HasPrefix(b, "--") && len(b) == 7:
			month, _ = strconv.Atoi(b[2:4])
			day, _ = strconv.Atoi(b[5:7])
		case len(b) == 10:
			year, _ = strconv.Atoi(b[0:4])
			month, _ = strconv.Atoi(b[5:7])
			day, _ = strconv.Atoi(b[8:10])
		}
		if month > 0 && day > 0 {
			date := map[string]any{"month": month, "day": day}
			if year > 0 {
				date["year"] = year
			}
			body["birthdays"] = []map[string]any{{"date": date}}
		}
	}
	if has("note") {
		body["biographies"] = []map[string]any{}
		if c.Note != "" {
			body["biographies"] = []map[string]any{{"value": c.Note, "contentType": "TEXT_PLAIN"}}
		}
	}
	return body
}

// contactURL is the address of a contact, or "" for a name that is none of
// People's.
func (g *Google) contactURL(id string) string {
	rest, ok := strings.CutPrefix(id, "people/")
	if !ok || rest == "" || strings.Contains(rest, "/") {
		return ""
	}
	return g.people + "/people/" + url.PathEscape(rest)
}

// CreateContact makes a contact among the person's own.
func (g *Google) CreateContact(ctx context.Context, token string, c Contact) (Contact, error) {
	var gc googleContact
	target := g.people + "/people:createContact?personFields=" + googlePersonFields
	if err := g.api.sendJSON(ctx, http.MethodPost, target, token, nil, googleContactBody(c, nil), &gc); err != nil {
		return Contact{}, err
	}
	if gc.ResourceName == "" {
		return Contact{}, fmt.Errorf("People made a contact and named none")
	}
	return Contact{ID: gc.ResourceName, Stamp: gc.ETag}, nil
}

// lookContact reads a contact as it is now; ok is false where it is gone.
// It is read with the fields a listing asks for, so that its version reads
// as it does there.
func (g *Google) lookContact(ctx context.Context, token, id string) (googleContact, bool, error) {
	target := g.contactURL(id)
	if target == "" {
		return googleContact{}, false, fmt.Errorf("a contact with a name that is none of People's")
	}
	var gc googleContact
	err := g.api.getJSON(ctx, target+"?personFields="+googlePersonFields, token, nil, &gc)
	if statusOf(err) == http.StatusNotFound {
		return googleContact{}, false, nil
	}
	if err != nil {
		return googleContact{}, false, err
	}
	return gc, !gc.Metadata.Deleted, nil
}

// UpdateContact writes the mapped fields that differ and names only those
// to People (updatePersonFields), with the version the contact is at: People
// refuses the change where the contact is another version by then.
func (g *Google) UpdateContact(ctx context.Context, token string, c Contact) (Contact, error) {
	gc, ok, err := g.lookContact(ctx, token, c.ID)
	if err != nil {
		return Contact{}, err
	}
	if !ok || gc.ETag != c.Stamp {
		return Contact{}, errOutsideChanged
	}
	diff := contactDiff(googleToContact(gc), c)
	if len(diff) == 0 {
		return Contact{ID: c.ID, Stamp: c.Stamp}, nil
	}
	var fields []string
	for _, field := range []string{"names", "emails", "phones", "addresses", "organization", "birthday", "note"} {
		if diff[field] {
			fields = append(fields, googleContactFieldsOf[field])
		}
	}
	body := googleContactBody(c, diff)
	body["etag"] = gc.ETag
	if len(gc.Metadata.Sources) > 0 {
		body["metadata"] = map[string]any{"sources": gc.Metadata.Sources}
	}
	query := url.Values{"updatePersonFields": {strings.Join(fields, ",")}, "personFields": {googlePersonFields}}
	var out googleContact
	if err := g.api.sendJSON(ctx, http.MethodPatch, g.contactURL(c.ID)+":updateContact?"+query.Encode(), token, nil, body, &out); err != nil {
		return Contact{}, changed(err)
	}
	return Contact{ID: c.ID, Stamp: out.ETag}, nil
}

// DeleteContact deletes a contact, which moves it to the trash of Google
// Contacts: the person finds it there for about thirty days and can put it
// back.
func (g *Google) DeleteContact(ctx context.Context, token string, c Contact) error {
	gc, ok, err := g.lookContact(ctx, token, c.ID)
	if err != nil || !ok {
		return err
	}
	if gc.ETag != c.Stamp {
		return errOutsideChanged
	}
	err = g.api.sendJSON(ctx, http.MethodDelete, g.contactURL(c.ID)+":deleteContact", token, nil, nil, nil)
	if statusOf(err) == http.StatusNotFound {
		return nil
	}
	return err
}
