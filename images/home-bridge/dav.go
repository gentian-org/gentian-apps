/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
)

// The home's side: WebDAV, CalDAV and CardDAV, spoken as the person, with
// the few requests the bridge needs. The service assumes little of the home's
// paths: it asks the root who the person is (current-user-principal) and the
// principal where their calendars and address books are (the home sets).
// Every write names the version it replaces (If-Match) or says it makes
// something new (If-None-Match), so a change made at the home meanwhile is
// never written over unseen. Where a kind goes both ways the home is read
// as well: what is in a folder or collection, and the content of it.

var (
	// ErrChanged is the home's answer to a write whose version is not the
	// one named: the copy changed meanwhile, or is there where none was
	// expected.
	ErrChanged = errors.New("the copy changed at the home meanwhile")
	// ErrNoHome is the home's refusal of the person: they have no account
	// there yet, which the home makes at their first sign-in.
	ErrNoHome = errors.New("the home does not know the person yet")

	errMissing  = errors.New("not there at the home")
	errExists   = errors.New("already there at the home")
	errNoParent = errors.New("the folder it belongs in is not there at the home")
)

// DAV is the home's side for one person and one kind.
type DAV struct {
	Root string // the contract's address, the DAV root
	// Token is the person's token for the home, asked for at every request:
	// a round may outlast one.
	Token  func(ctx context.Context) (string, error)
	Client *http.Client
}

const (
	nsCalDAV  = "urn:ietf:params:xml:ns:caldav"
	nsCardDAV = "urn:ietf:params:xml:ns:carddav"
)

func (d *DAV) base() string {
	if strings.HasSuffix(d.Root, "/") {
		return d.Root
	}
	return d.Root + "/"
}

// resolve is a path the home named, as an address. One at another host than
// the home's is refused: the person's token goes to the home only.
func (d *DAV) resolve(href string) (string, error) {
	base, err := url.Parse(d.base())
	if err != nil {
		return "", err
	}
	ref, err := url.Parse(href)
	if err != nil {
		return "", err
	}
	target := base.ResolveReference(ref)
	if target.Host != base.Host || target.Scheme != base.Scheme {
		return "", fmt.Errorf("the home named an address at another host: %s", target.Host)
	}
	return target.String(), nil
}

// do makes a request at an address of the home. A body of unknown length
// (-1) is sent as it comes.
func (d *DAV) do(ctx context.Context, method, target string, header http.Header, body io.Reader, length int64) (*http.Response, error) {
	token, err := d.Token(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	if body != nil && length >= 0 {
		req.ContentLength = length
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return d.Client.Do(req)
}

// multistatus is the answer of a PROPFIND, as far as it is read here.
type multistatus struct {
	Responses []struct {
		Href      string `xml:"DAV: href"`
		Propstats []struct {
			Status string `xml:"DAV: status"`
			Prop   struct {
				Collection *struct{} `xml:"DAV: resourcetype>collection"`
				Length     *int64    `xml:"DAV: getcontentlength"`
				ETag       string    `xml:"DAV: getetag"`
				Principal  struct {
					Href string `xml:"DAV: href"`
				} `xml:"DAV: current-user-principal"`
				CalendarHome struct {
					Href string `xml:"DAV: href"`
				} `xml:"urn:ietf:params:xml:ns:caldav calendar-home-set"`
				AddressbookHome struct {
					Href string `xml:"DAV: href"`
				} `xml:"urn:ietf:params:xml:ns:carddav addressbook-home-set"`
			} `xml:"DAV: prop"`
		} `xml:"DAV: propstat"`
	} `xml:"DAV: response"`
}

// propfind asks for properties. An answer that is no listing comes back as
// its status alone.
func (d *DAV) propfind(ctx context.Context, target, depth, props string) (*multistatus, int, error) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	body := `<?xml version="1.0" encoding="utf-8"?><d:propfind xmlns:d="DAV:" xmlns:c="` + nsCalDAV + `" xmlns:a="` + nsCardDAV + `"><d:prop>` + props + `</d:prop></d:propfind>`
	resp, err := d.do(ctx, "PROPFIND", target, http.Header{"Depth": {depth}, "Content-Type": {"application/xml; charset=utf-8"}}, strings.NewReader(body), int64(len(body)))
	if err != nil {
		return nil, 0, err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusMultiStatus {
		return nil, resp.StatusCode, nil
	}
	ms := &multistatus{}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, maxDocument)).Decode(ms); err != nil {
		return nil, 0, fmt.Errorf("the home's listing: %w", err)
	}
	return ms, resp.StatusCode, nil
}

// refused reports whether a status is the home not knowing the person.
func refused(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound
}

// principal asks the home who the person is. It answers "" where the home
// is one that names nobody (a plain WebDAV server).
func (d *DAV) principal(ctx context.Context) (string, error) {
	ms, status, err := d.propfind(ctx, d.base(), "0", `<d:current-user-principal/>`)
	if err != nil {
		return "", err
	}
	if refused(status) {
		return "", fmt.Errorf("%w (the home answered %d)", ErrNoHome, status)
	}
	if status != http.StatusMultiStatus {
		return "", fmt.Errorf("the home answered %d", status)
	}
	for _, r := range ms.Responses {
		for _, ps := range r.Propstats {
			if h := ps.Prop.Principal.Href; h != "" {
				return h, nil
			}
		}
	}
	return "", nil
}

// filesRoot is where the person's files are, ending in a slash: files/<the
// principal's name>/ under the root where the home has such a place, or else
// the root itself.
func (d *DAV) filesRoot(ctx context.Context) (string, error) {
	principal, err := d.principal(ctx)
	if err != nil {
		return "", err
	}
	if unescaped, err := url.PathUnescape(principal); err == nil {
		principal = unescaped
	}
	name := path.Base(strings.TrimSuffix(principal, "/"))
	if principal == "" || name == "" || name == "." || name == "/" {
		return d.base(), nil
	}
	candidate := d.base() + "files/" + url.PathEscape(name) + "/"
	if _, status, err := d.propfind(ctx, candidate, "0", `<d:resourcetype/>`); err != nil {
		return "", err
	} else if status == http.StatusMultiStatus {
		return candidate, nil
	}
	return d.base(), nil
}

// homeSet is where the person's calendars or address books are, ending in a
// slash.
func (d *DAV) homeSet(ctx context.Context, kind Kind) (string, error) {
	principal, err := d.principal(ctx)
	if err != nil {
		return "", err
	}
	if principal == "" {
		return "", errors.New("the home names no principal for the person")
	}
	target, err := d.resolve(principal)
	if err != nil {
		return "", err
	}
	prop := `<c:calendar-home-set/>`
	if kind == Contacts {
		prop = `<a:addressbook-home-set/>`
	}
	ms, status, err := d.propfind(ctx, target, "0", prop)
	if err != nil {
		return "", err
	}
	if refused(status) {
		return "", fmt.Errorf("%w (the home answered %d)", ErrNoHome, status)
	}
	if status != http.StatusMultiStatus {
		return "", fmt.Errorf("the home answered %d", status)
	}
	set := ""
	for _, r := range ms.Responses {
		for _, ps := range r.Propstats {
			if kind == Contacts && ps.Prop.AddressbookHome.Href != "" {
				set = ps.Prop.AddressbookHome.Href
			}
			if kind == Calendars && ps.Prop.CalendarHome.Href != "" {
				set = ps.Prop.CalendarHome.Href
			}
		}
	}
	if set == "" {
		return "", fmt.Errorf("the home names no place for the person's %s", kind)
	}
	resolved, err := d.resolve(set)
	if err != nil {
		return "", err
	}
	if !strings.HasSuffix(resolved, "/") {
		resolved += "/"
	}
	return resolved, nil
}

// tag is a version as the home names it, without the quotes and the weak
// mark it comes with in some answers and not in others.
func tag(etag string) string {
	etag = strings.TrimSpace(etag)
	etag = strings.TrimPrefix(etag, "W/")
	return strings.Trim(etag, `"`)
}

// state is what is at an address of the home.
type state struct {
	Exists bool
	Folder bool
	ETag   string
	Size   int64 // -1 where the home names none
}

// stat asks what is at an address.
func (d *DAV) stat(ctx context.Context, target string) (state, error) {
	ms, status, err := d.propfind(ctx, target, "0", `<d:resourcetype/><d:getetag/><d:getcontentlength/>`)
	if err != nil {
		return state{}, err
	}
	if status == http.StatusNotFound {
		return state{}, nil
	}
	if status != http.StatusMultiStatus {
		return state{}, fmt.Errorf("the home answered %d", status)
	}
	st := state{Exists: true, Size: -1}
	for _, r := range ms.Responses {
		for _, ps := range r.Propstats {
			if !strings.Contains(ps.Status, " 200") {
				continue
			}
			if ps.Prop.Collection != nil {
				st.Folder = true
			}
			if ps.Prop.ETag != "" {
				st.ETag = tag(ps.Prop.ETag)
			}
			if ps.Prop.Length != nil {
				st.Size = *ps.Prop.Length
			}
		}
	}
	return st, nil
}

// children counts what is in a folder or collection.
func (d *DAV) children(ctx context.Context, target string) (int, error) {
	ms, status, err := d.propfind(ctx, target, "1", `<d:resourcetype/>`)
	if err != nil {
		return 0, err
	}
	if status == http.StatusNotFound {
		return 0, errMissing
	}
	if status != http.StatusMultiStatus {
		return 0, fmt.Errorf("the home answered %d", status)
	}
	n := len(ms.Responses) - 1
	if n < 0 {
		n = 0
	}
	return n, nil
}

// listed is one thing in a folder or collection of the home.
type listed struct {
	Name   string // its name there, unescaped
	Folder bool
	ETag   string
	Size   int64 // -1 where the home names none
}

// list reads what is in a folder or collection: one level, without the
// folder itself.
func (d *DAV) list(ctx context.Context, target string) ([]listed, error) {
	ms, status, err := d.propfind(ctx, target, "1", `<d:resourcetype/><d:getetag/><d:getcontentlength/>`)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, errMissing
	}
	if status != http.StatusMultiStatus {
		return nil, fmt.Errorf("the home answered %d", status)
	}
	self := ""
	if u, err := url.Parse(target); err == nil {
		self = strings.TrimSuffix(u.Path, "/")
	}
	var out []listed
	for _, r := range ms.Responses {
		u, err := url.Parse(strings.TrimSpace(r.Href))
		if err != nil {
			return nil, fmt.Errorf("the home's listing names an address that is none: %w", err)
		}
		p := strings.TrimSuffix(u.Path, "/")
		// Only what is right inside the folder counts: the folder itself
		// is in the answer too.
		if p == self || path.Dir(p) != self {
			continue
		}
		en := listed{Name: path.Base(p), Size: -1}
		for _, ps := range r.Propstats {
			if !strings.Contains(ps.Status, " 200") {
				continue
			}
			if ps.Prop.Collection != nil {
				en.Folder = true
			}
			if ps.Prop.ETag != "" {
				en.ETag = tag(ps.Prop.ETag)
			}
			if ps.Prop.Length != nil {
				en.Size = *ps.Prop.Length
			}
		}
		out = append(out, en)
	}
	return out, nil
}

// get opens the content of what is at an address, with its length (-1
// where the home names none) and its version. The caller closes the body
// and bounds the context.
func (d *DAV) get(ctx context.Context, target string) (io.ReadCloser, int64, string, error) {
	resp, err := d.do(ctx, http.MethodGet, target, nil, nil, 0)
	if err != nil {
		return nil, 0, "", err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		etag := resp.Header.Get("ETag")
		if etag == "" {
			etag = resp.Header.Get("OC-ETag")
		}
		return resp.Body, resp.ContentLength, tag(etag), nil
	case http.StatusNotFound:
		drain(resp)
		return nil, 0, "", errMissing
	}
	err = answered(resp)
	drain(resp)
	return nil, 0, "", err
}

// getEntry reads a calendar or address book entry, with its version.
func (d *DAV) getEntry(ctx context.Context, target string) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	body, _, etag, err := d.get(ctx, target)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(io.LimitReader(body, maxEntry+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > maxEntry {
		return nil, "", fmt.Errorf("an entry of the home is larger than %d bytes", maxEntry)
	}
	return data, etag, nil
}

// maxEntry bounds a calendar or address book entry read from the home.
const maxEntry = 4 << 20

// mkcol makes a folder. One already there is there.
func (d *DAV) mkcol(ctx context.Context, target string) error {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	resp, err := d.do(ctx, "MKCOL", target, nil, nil, 0)
	if err != nil {
		return err
	}
	defer drain(resp)
	switch resp.StatusCode {
	case http.StatusCreated, http.StatusOK, http.StatusNoContent, http.StatusMethodNotAllowed:
		return nil
	case http.StatusConflict:
		return errNoParent
	}
	return answered(resp)
}

// move moves what is at one address to another, where nothing is.
func (d *DAV) move(ctx context.Context, from, to string) error {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	resp, err := d.do(ctx, "MOVE", from, http.Header{"Destination": {to}, "Overwrite": {"F"}}, nil, 0)
	if err != nil {
		return err
	}
	defer drain(resp)
	switch resp.StatusCode {
	case http.StatusCreated, http.StatusNoContent, http.StatusOK:
		return nil
	case http.StatusNotFound:
		return errMissing
	case http.StatusPreconditionFailed:
		return errExists
	case http.StatusConflict:
		return errNoParent
	}
	return answered(resp)
}

// put writes a copy as its content comes: over the version named (ifMatch),
// or as a new one (new). It returns the new version, or "" where the home
// names none. The caller bounds the context.
func (d *DAV) put(ctx context.Context, target, contentType string, body io.Reader, length int64, ifMatch string, new bool) (string, error) {
	h := http.Header{"Content-Type": {contentType}}
	if new {
		h.Set("If-None-Match", "*")
	} else if ifMatch != "" {
		h.Set("If-Match", `"`+ifMatch+`"`)
	}
	resp, err := d.do(ctx, http.MethodPut, target, h, body, length)
	if err != nil {
		return "", err
	}
	defer drain(resp)
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
		if etag := resp.Header.Get("ETag"); etag != "" {
			return tag(etag), nil
		}
		return tag(resp.Header.Get("OC-ETag")), nil
	case http.StatusPreconditionFailed:
		return "", ErrChanged
	case http.StatusConflict:
		return "", errNoParent
	}
	return "", answered(resp)
}

// putEntry writes a calendar or address book entry.
func (d *DAV) putEntry(ctx context.Context, target, contentType string, body []byte, ifMatch string, new bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	return d.put(ctx, target, contentType, bytes.NewReader(body), int64(len(body)), ifMatch, new)
}

// remove deletes what is at an address, of the version named where one is.
// What is already gone is gone.
func (d *DAV) remove(ctx context.Context, target, ifMatch string) error {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	h := http.Header{}
	if ifMatch != "" {
		h.Set("If-Match", `"`+ifMatch+`"`)
	}
	resp, err := d.do(ctx, http.MethodDelete, target, h, nil, 0)
	if err != nil {
		return err
	}
	defer drain(resp)
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent, http.StatusNotFound, http.StatusGone:
		return nil
	case http.StatusPreconditionFailed:
		return ErrChanged
	}
	return answered(resp)
}

func xmlText(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// ensureCollection makes the calendar or the address book at an address
// where none is, with the name people see, and reports whether it made it.
func (d *DAV) ensureCollection(ctx context.Context, target string, kind Kind, displayName string) (bool, error) {
	_, status, err := d.propfind(ctx, target, "0", `<d:resourcetype/>`)
	if err != nil {
		return false, err
	}
	if status == http.StatusMultiStatus {
		return false, nil
	}
	if status != http.StatusNotFound {
		return false, fmt.Errorf("the home answered %d", status)
	}
	method := "MKCALENDAR"
	body := `<?xml version="1.0" encoding="utf-8"?><c:mkcalendar xmlns:d="DAV:" xmlns:c="` + nsCalDAV + `"><d:set><d:prop>` +
		`<d:displayname>` + xmlText(displayName) + `</d:displayname>` +
		`<c:supported-calendar-component-set><c:comp name="VEVENT"/></c:supported-calendar-component-set>` +
		`</d:prop></d:set></c:mkcalendar>`
	if kind == Contacts {
		method = "MKCOL"
		body = `<?xml version="1.0" encoding="utf-8"?><d:mkcol xmlns:d="DAV:" xmlns:a="` + nsCardDAV + `"><d:set><d:prop>` +
			`<d:resourcetype><d:collection/><a:addressbook/></d:resourcetype>` +
			`<d:displayname>` + xmlText(displayName) + `</d:displayname>` +
			`</d:prop></d:set></d:mkcol>`
	}
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	resp, err := d.do(ctx, method, target, http.Header{"Content-Type": {"application/xml; charset=utf-8"}}, strings.NewReader(body), int64(len(body)))
	if err != nil {
		return false, err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return false, answered(resp)
	}
	return true, nil
}
