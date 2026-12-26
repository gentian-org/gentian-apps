// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"html"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// What the home is given: an iCalendar object with one VEVENT per event
// (RFC 5545) and a vCard 3.0 per contact (RFC 2426). Only what the bridge
// reads from the outside service is written; the home's copy is a mirror and
// is written whole each time.

const prodID = "-//Gentian//home bridge//EN"

// lines collects content lines, folded as the formats ask.
type lines struct{ b bytes.Buffer }

// add writes one content line, folded at 75 octets between characters.
func (l *lines) add(line string) {
	const limit = 75
	room := limit
	for len(line) > room {
		cut := room
		for cut > 0 && !utf8.RuneStart(line[cut]) {
			cut--
		}
		if cut == 0 {
			cut = room
		}
		l.b.WriteString(line[:cut])
		l.b.WriteString("\r\n ")
		line = line[cut:]
		room = limit - 1
	}
	l.b.WriteString(line)
	l.b.WriteString("\r\n")
}

// text is a value escaped as TEXT.
func text(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case ';':
			b.WriteString(`\;`)
		case ',':
			b.WriteString(`\,`)
		case '\n':
			b.WriteString(`\n`)
		default:
			if r < 0x20 && r != '\t' {
				continue
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}

// param is a parameter's value: quoted where it holds what would end it.
func param(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '"' || r < 0x20 {
			return -1
		}
		return r
	}, s)
	if strings.ContainsAny(s, ":;,") {
		return `"` + s + `"`
	}
	return s
}

// mailto is an address as a calendar user address; "" where it is none.
func mailto(email string) string {
	email = strings.TrimSpace(email)
	if email == "" || strings.ContainsAny(email, " \r\n\t") || !strings.Contains(email, "@") {
		return ""
	}
	return "mailto:" + email
}

const (
	icalUTC   = "20060102T150405Z"
	icalLocal = "20060102T150405"
	icalDate  = "20060102"
)

// encodeEvent is an event as the home takes it. now stamps an event the
// outside service names no change time for.
func encodeEvent(ev Event, uid string, now time.Time) []byte {
	var l lines
	l.add("BEGIN:VCALENDAR")
	l.add("VERSION:2.0")
	l.add("PRODID:" + prodID)
	l.add("BEGIN:VEVENT")
	l.add("UID:" + text(uid))
	stamp := ev.Modified
	if stamp.IsZero() {
		stamp = now
	}
	l.add("DTSTAMP:" + stamp.UTC().Format(icalUTC))
	if !ev.Modified.IsZero() {
		l.add("LAST-MODIFIED:" + ev.Modified.UTC().Format(icalUTC))
	}
	if ev.Summary != "" {
		l.add("SUMMARY:" + text(ev.Summary))
	}
	if ev.Description != "" {
		l.add("DESCRIPTION:" + text(ev.Description))
	}
	if ev.Location != "" {
		l.add("LOCATION:" + text(ev.Location))
	}

	// A series repeats at an hour of the day in its own time zone, so its
	// times are written in that zone where the bridge knows it. The zone is
	// named by its IANA name alone, with no VTIMEZONE of its own beside it.
	var zone *time.Location
	if !ev.AllDay && len(ev.Recurrence) > 0 && ev.Zone != "" && ev.Zone != "UTC" {
		if loc, err := time.LoadLocation(ev.Zone); err == nil {
			zone = loc
		}
	}
	end := ev.End
	switch {
	case ev.AllDay:
		if !end.After(ev.Start) {
			end = ev.Start.AddDate(0, 0, 1)
		}
		l.add("DTSTART;VALUE=DATE:" + ev.Start.Format(icalDate))
		l.add("DTEND;VALUE=DATE:" + end.Format(icalDate))
	case zone != nil:
		if end.Before(ev.Start) {
			end = ev.Start
		}
		l.add("DTSTART;TZID=" + ev.Zone + ":" + ev.Start.In(zone).Format(icalLocal))
		l.add("DTEND;TZID=" + ev.Zone + ":" + end.In(zone).Format(icalLocal))
	default:
		if end.Before(ev.Start) {
			end = ev.Start
		}
		l.add("DTSTART:" + ev.Start.UTC().Format(icalUTC))
		l.add("DTEND:" + end.UTC().Format(icalUTC))
	}
	for _, rule := range ev.Recurrence {
		rule = strings.TrimSpace(rule)
		upper := strings.ToUpper(rule)
		if strings.ContainsAny(rule, "\r\n") {
			continue
		}
		if strings.HasPrefix(upper, "RRULE:") || strings.HasPrefix(upper, "EXDATE") || strings.HasPrefix(upper, "RDATE") || strings.HasPrefix(upper, "EXRULE:") {
			l.add(rule)
		}
	}
	if ev.Cancelled {
		l.add("STATUS:CANCELLED")
	}
	// The people an event names are written for reading only. SCHEDULE-AGENT
	// tells the home that inviting them is not its business (RFC 6638): the
	// outside service did that, and a mirror must send nobody anything.
	if addr := mailto(ev.Organizer.Email); addr != "" {
		line := "ORGANIZER;SCHEDULE-AGENT=CLIENT"
		if ev.Organizer.Name != "" {
			line += ";CN=" + param(ev.Organizer.Name)
		}
		l.add(line + ":" + addr)
		for _, a := range ev.Attendees {
			addr := mailto(a.Email)
			if addr == "" {
				continue
			}
			line := "ATTENDEE;SCHEDULE-AGENT=CLIENT"
			if a.Name != "" {
				line += ";CN=" + param(a.Name)
			}
			l.add(line + ":" + addr)
		}
	}
	l.add("END:VEVENT")
	l.add("END:VCALENDAR")
	return l.b.Bytes()
}

// structured joins the parts of a structured value.
func structured(parts ...string) string {
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = text(p)
	}
	return strings.Join(out, ";")
}

// vcardType is a type as vCard 3.0 names it.
func vcardType(t string, phone bool) string {
	switch strings.ToLower(t) {
	case "home":
		return "HOME"
	case "work", "business":
		return "WORK"
	case "cell", "mobile":
		if phone {
			return "CELL"
		}
	case "other", "":
	}
	return ""
}

// encodeContact is a contact as the home takes it.
func encodeContact(c Contact, uid string) []byte {
	var l lines
	l.add("BEGIN:VCARD")
	l.add("VERSION:3.0")
	l.add("PRODID:" + prodID)
	l.add("UID:" + text(uid))
	full := strings.TrimSpace(c.FullName)
	if full == "" {
		full = strings.TrimSpace(strings.Join(strings.Fields(c.Given+" "+c.Middle+" "+c.Family), " "))
	}
	if full == "" {
		full = c.Company
	}
	if full == "" && len(c.Emails) > 0 {
		full = c.Emails[0].Value
	}
	// FN and N are what a vCard 3.0 must have.
	l.add("FN:" + text(full))
	l.add("N:" + structured(c.Family, c.Given, c.Middle, "", ""))
	for _, e := range c.Emails {
		if strings.TrimSpace(e.Value) == "" {
			continue
		}
		line := "EMAIL;TYPE=INTERNET"
		if t := vcardType(e.Type, false); t != "" {
			line += "," + t
		}
		l.add(line + ":" + text(strings.TrimSpace(e.Value)))
	}
	for _, p := range c.Phones {
		if strings.TrimSpace(p.Value) == "" {
			continue
		}
		line := "TEL"
		if t := vcardType(p.Type, true); t != "" {
			line += ";TYPE=" + t
		}
		l.add(line + ":" + text(strings.TrimSpace(p.Value)))
	}
	for _, a := range c.Addresses {
		if a.Street+a.City+a.Region+a.Zip+a.Country == "" {
			continue
		}
		line := "ADR"
		if t := vcardType(a.Type, false); t != "" {
			line += ";TYPE=" + t
		}
		l.add(line + ":" + structured("", "", a.Street, a.City, a.Region, a.Zip, a.Country))
	}
	if c.Company != "" || c.Department != "" {
		org := text(c.Company)
		if c.Department != "" {
			org += ";" + text(c.Department)
		}
		l.add("ORG:" + org)
	}
	if c.Title != "" {
		l.add("TITLE:" + text(c.Title))
	}
	if c.Birthday != "" {
		l.add("BDAY:" + c.Birthday)
	}
	if c.Note != "" {
		l.add("NOTE:" + text(c.Note))
	}
	l.add("END:VCARD")
	return l.b.Bytes()
}

var (
	htmlBreak  = regexp.MustCompile(`(?i)<br\s*/?>|</p>|</div>|</li>|</tr>|</h[1-6]>`)
	htmlHidden = regexp.MustCompile(`(?is)<(script|style|head)[^>]*>.*?</(script|style|head)>`)
	htmlTag    = regexp.MustCompile(`(?s)<[^>]*>`)
	blankLines = regexp.MustCompile(`\n{3,}`)
)

// plain is a description as plain text: one written in HTML loses its
// markup and keeps its words and line breaks.
func plain(s string) string {
	if !strings.Contains(s, "<") && !strings.Contains(s, "&") {
		return strings.TrimSpace(s)
	}
	if strings.Contains(s, "<") {
		s = htmlHidden.ReplaceAllString(s, "")
		s = htmlBreak.ReplaceAllString(s, "\n")
		s = htmlTag.ReplaceAllString(s, "")
	}
	s = html.UnescapeString(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\u00a0", " ")
	return strings.TrimSpace(blankLines.ReplaceAllString(s, "\n\n"))
}
