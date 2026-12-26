// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"fmt"
	"html"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// What the home is given: an iCalendar object with one VEVENT per event
// (RFC 5545) and a vCard 3.0 per contact (RFC 2426). Only what the bridge
// reads from the outside service is written, and the home's copy is written
// whole each time. The other way (decodeEvent, decodeContact) reads the same
// fields from an entry of the home and nothing else: what the bridge does
// not map is not taken out of the home.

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

// contentLine is one line of an iCalendar object or a vCard, unfolded.
type contentLine struct {
	raw    string              // the whole line
	name   string              // in upper case, without a group before it
	params map[string][]string // by name in upper case
	value  string              // as written, escapes and all
}

func (l contentLine) param(name string) string {
	if v := l.params[name]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// parseLines reads the content lines of an entry.
func parseLines(body []byte) []contentLine {
	s := strings.ReplaceAll(string(body), "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "\n ", "")
	s = strings.ReplaceAll(s, "\n\t", "")
	var out []contentLine
	for _, raw := range strings.Split(s, "\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		out = append(out, parseLine(raw))
	}
	return out
}

// cut splits s at every sep that is not inside quotes.
func cut(s string, sep byte) []string {
	var out []string
	quoted, start := false, 0
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '"':
			quoted = !quoted
		case s[i] == sep && !quoted:
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

func parseLine(raw string) contentLine {
	l := contentLine{raw: raw, params: map[string][]string{}}
	head := raw
	quoted := false
	for i := 0; i < len(raw); i++ {
		if raw[i] == '"' {
			quoted = !quoted
		}
		if raw[i] == ':' && !quoted {
			head, l.value = raw[:i], raw[i+1:]
			break
		}
	}
	parts := cut(head, ';')
	l.name = strings.ToUpper(strings.TrimSpace(parts[0]))
	if dot := strings.LastIndex(l.name, "."); dot >= 0 {
		l.name = l.name[dot+1:]
	}
	for _, p := range parts[1:] {
		key, val, found := strings.Cut(p, "=")
		if !found {
			// vCard 2.1 writes a type bare.
			key, val = "TYPE", p
		}
		key = strings.ToUpper(strings.TrimSpace(key))
		for _, v := range cut(val, ',') {
			v = strings.Trim(strings.TrimSpace(v), `"`)
			if key == "TYPE" {
				// vCard 4 writes several types as one quoted list.
				l.params[key] = append(l.params[key], strings.Split(v, ",")...)
				continue
			}
			l.params[key] = append(l.params[key], v)
		}
	}
	return l
}

// untext is a TEXT value without its escapes.
func untext(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'n', 'N':
			b.WriteByte('\n')
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// parts splits a structured value at every sep that is not escaped, and
// takes the escapes out of each part.
func parts(s string, sep byte) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == sep {
			out = append(out, untext(s[start:i]))
			start = i + 1
		}
	}
	return append(out, untext(s[start:]))
}

func part(p []string, i int) string {
	if i < len(p) {
		return strings.TrimSpace(p[i])
	}
	return ""
}

// when reads a date or a time of an event: whether it is a date, and the
// zone it names ("" for UTC and for a time that names none, which is taken
// as UTC).
func when(l contentLine) (t time.Time, date bool, zone string, err error) {
	v := strings.TrimSpace(l.value)
	if strings.EqualFold(l.param("VALUE"), "DATE") || len(v) == len(icalDate) {
		t, err = time.Parse(icalDate, v)
		return t, true, "", err
	}
	if strings.HasSuffix(v, "Z") {
		t, err = time.Parse(icalUTC, v)
		return t, false, "", err
	}
	loc := time.UTC
	if tzid := l.param("TZID"); tzid != "" {
		zone = ianaZone(tzid)
		if zone == "" {
			return time.Time{}, false, "", fmt.Errorf("a time zone the bridge does not know: %s", tzid)
		}
		if loc, err = time.LoadLocation(zone); err != nil {
			return time.Time{}, false, "", err
		}
		if zone == "UTC" {
			zone = ""
		}
	}
	t, err = time.ParseInLocation(icalLocal, v, loc)
	return t, false, zone, err
}

var icalDuration = regexp.MustCompile(`^([+-])?P(?:(\d+)W)?(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:(\d+)S)?)?$`)

// duration reads a DURATION value.
func duration(v string) (time.Duration, error) {
	m := icalDuration.FindStringSubmatch(strings.ToUpper(strings.TrimSpace(v)))
	if m == nil {
		return 0, fmt.Errorf("a duration that is none: %q", v)
	}
	var d time.Duration
	for i, unit := range []time.Duration{7 * 24 * time.Hour, 24 * time.Hour, time.Hour, time.Minute, time.Second} {
		if m[i+2] != "" {
			n, _ := strconv.Atoi(m[i+2])
			d += time.Duration(n) * unit
		}
	}
	if m[1] == "-" {
		d = -d
	}
	return d, nil
}

// person reads an ORGANIZER or ATTENDEE line.
func person(l contentLine) Attendee {
	a := Attendee{Name: l.param("CN")}
	if v := strings.TrimSpace(l.value); len(v) > 7 && strings.EqualFold(v[:7], "mailto:") {
		a.Email = v[7:]
	}
	return a
}

// decodeEvent reads an event from an entry of the home, and its UID: the
// fields encodeEvent writes and no others. Of a series it reads the master;
// occurrences changed one by one are left where they are. An entry without
// an event the bridge can read is errUnsendable.
func decodeEvent(body []byte) (Event, string, error) {
	var master []contentLine
	var current []contentLine
	depth, inside := 0, false
	for _, l := range parseLines(body) {
		switch {
		case l.name == "BEGIN" && strings.EqualFold(strings.TrimSpace(l.value), "VEVENT") && !inside:
			inside, depth, current = true, 0, nil
		case l.name == "BEGIN" && inside:
			depth++ // an alarm or the like inside the event
		case l.name == "END" && inside && depth > 0:
			depth--
		case l.name == "END" && inside:
			inside = false
			override := false
			for _, c := range current {
				override = override || c.name == "RECURRENCE-ID"
			}
			if !override && master == nil {
				master = current
			}
		case inside && depth == 0:
			current = append(current, l)
		}
	}
	if master == nil {
		return Event{}, "", fmt.Errorf("%w: no event in it", errUnsendable)
	}
	var ev Event
	uid := ""
	var start, end *contentLine
	var length *time.Duration
	for i, l := range master {
		switch l.name {
		case "UID":
			uid = untext(strings.TrimSpace(l.value))
		case "SUMMARY":
			ev.Summary = untext(l.value)
		case "DESCRIPTION":
			ev.Description = untext(l.value)
		case "LOCATION":
			ev.Location = untext(l.value)
		case "DTSTART":
			start = &master[i]
		case "DTEND":
			end = &master[i]
		case "DURATION":
			d, err := duration(l.value)
			if err != nil {
				return Event{}, "", fmt.Errorf("%w: %v", errUnsendable, err)
			}
			length = &d
		case "RRULE", "EXDATE", "RDATE", "EXRULE":
			ev.Recurrence = append(ev.Recurrence, strings.TrimSpace(l.raw))
		case "STATUS":
			ev.Cancelled = strings.EqualFold(strings.TrimSpace(l.value), "CANCELLED")
		case "ORGANIZER":
			ev.Organizer = person(l)
		case "ATTENDEE":
			ev.Attendees = append(ev.Attendees, person(l))
		case "LAST-MODIFIED":
			if t, err := time.Parse(icalUTC, strings.TrimSpace(l.value)); err == nil {
				ev.Modified = t
			}
		}
	}
	if start == nil {
		return Event{}, "", fmt.Errorf("%w: an event without a start", errUnsendable)
	}
	var err error
	if ev.Start, ev.AllDay, ev.Zone, err = when(*start); err != nil {
		return Event{}, "", fmt.Errorf("%w: %v", errUnsendable, err)
	}
	switch {
	case end != nil:
		var date bool
		if ev.End, date, _, err = when(*end); err != nil || date != ev.AllDay {
			return Event{}, "", fmt.Errorf("%w: an end that does not go with the start", errUnsendable)
		}
	case length != nil:
		ev.End = ev.Start.Add(*length)
	case ev.AllDay:
		ev.End = ev.Start.AddDate(0, 0, 1)
	default:
		ev.End = ev.Start
	}
	if ev.End.Before(ev.Start) {
		return Event{}, "", fmt.Errorf("%w: an end before the start", errUnsendable)
	}
	if ev.AllDay && !ev.End.After(ev.Start) {
		ev.End = ev.Start.AddDate(0, 0, 1)
	}
	return ev, uid, nil
}

// typeOf is what a vCard's TYPE parameters say a value is for: home, work,
// cell or "".
func typeOf(l contentLine, phone bool) string {
	out := ""
	for _, t := range l.params["TYPE"] {
		switch strings.ToUpper(t) {
		case "HOME":
			if out == "" {
				out = "home"
			}
		case "WORK":
			if out == "" {
				out = "work"
			}
		case "CELL":
			if phone {
				out = "cell"
			}
		}
	}
	return out
}

var (
	bdayFull   = regexp.MustCompile(`^(\d{4})-?(\d{2})-?(\d{2})`)
	bdayNoYear = regexp.MustCompile(`^--(\d{2})-?(\d{2})`)
)

// decodeContact reads a contact from an entry of the home, and its UID: the
// fields encodeContact writes and no others. An entry without a card is
// errUnsendable.
func decodeContact(body []byte) (Contact, string, error) {
	var c Contact
	uid := ""
	inside, found := false, false
	for _, l := range parseLines(body) {
		switch {
		case l.name == "BEGIN" && strings.EqualFold(strings.TrimSpace(l.value), "VCARD"):
			if found {
				return c, uid, nil // the first card is the contact
			}
			inside = true
			continue
		case l.name == "END" && strings.EqualFold(strings.TrimSpace(l.value), "VCARD"):
			inside, found = false, true
			continue
		case !inside:
			continue
		}
		switch l.name {
		case "UID":
			uid = untext(strings.TrimSpace(l.value))
		case "FN":
			c.FullName = strings.TrimSpace(untext(l.value))
		case "N":
			p := parts(l.value, ';')
			c.Family, c.Given, c.Middle = part(p, 0), part(p, 1), part(p, 2)
		case "EMAIL":
			if v := strings.TrimSpace(untext(l.value)); v != "" {
				c.Emails = append(c.Emails, Typed{Type: typeOf(l, false), Value: v})
			}
		case "TEL":
			v := strings.TrimSpace(untext(l.value))
			// vCard 4 writes a number as an address.
			if len(v) > 4 && strings.EqualFold(v[:4], "tel:") {
				v = v[4:]
			}
			if v != "" {
				c.Phones = append(c.Phones, Typed{Type: typeOf(l, true), Value: v})
			}
		case "ADR":
			p := parts(l.value, ';')
			a := Address{Type: typeOf(l, false), Street: part(p, 2), City: part(p, 3), Region: part(p, 4), Zip: part(p, 5), Country: part(p, 6)}
			if a.Street+a.City+a.Region+a.Zip+a.Country != "" {
				c.Addresses = append(c.Addresses, a)
			}
		case "ORG":
			p := parts(l.value, ';')
			c.Company, c.Department = part(p, 0), part(p, 1)
		case "TITLE":
			c.Title = strings.TrimSpace(untext(l.value))
		case "BDAY":
			v := strings.TrimSpace(l.value)
			if m := bdayNoYear.FindStringSubmatch(v); m != nil {
				c.Birthday = "--" + m[1] + "-" + m[2]
			} else if m := bdayFull.FindStringSubmatch(v); m != nil {
				c.Birthday = m[1] + "-" + m[2] + "-" + m[3]
			}
		case "NOTE":
			c.Note = untext(l.value)
		}
	}
	if !found {
		return Contact{}, "", fmt.Errorf("%w: no card in it", errUnsendable)
	}
	return c, uid, nil
}

// conflictCopy is an entry of the home as a new one beside it: under another
// UID, and with a mark after its summary or name that says what it is.
// Everything else in it stays as it was written.
func conflictCopy(body []byte, uid, mark string) []byte {
	var l lines
	named, kind := false, ""
	for _, line := range parseLines(body) {
		value := strings.ToUpper(strings.TrimSpace(line.value))
		switch {
		case line.name == "BEGIN" && kind == "" && (value == "VEVENT" || value == "VCARD"):
			kind, named = value, false
		case line.name == "END" && value == kind && kind != "":
			if !named && kind == "VEVENT" {
				l.add("SUMMARY:" + text(strings.TrimSpace(mark)))
			}
			kind = ""
		case kind != "" && line.name == "UID":
			l.add("UID:" + text(uid))
			continue
		case (kind == "VEVENT" && line.name == "SUMMARY") || (kind == "VCARD" && line.name == "FN"):
			named = true
			l.add(line.raw + text(mark))
			continue
		}
		l.add(line.raw)
	}
	return l.b.Bytes()
}

// eventAtHome is an event as the home gives it back: what is left of it
// once it was written there and read again. Two events are compared in this
// form, so that what the way through the home alone does to one is not taken
// for a change.
func eventAtHome(ev Event) Event {
	out, _, err := decodeEvent(encodeEvent(ev, "x", time.Unix(0, 0)))
	if err != nil {
		return ev
	}
	return out
}

// contactAtHome is a contact as the home gives it back.
func contactAtHome(c Contact) Contact {
	out, _, err := decodeContact(encodeContact(c, "x"))
	if err != nil {
		return c
	}
	return out
}

// sameText compares two texts as people see them.
func sameText(a, b string) bool {
	norm := func(s string) string {
		return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	}
	return norm(a) == norm(b)
}

// sameRules compares two sets of recurrence lines, whatever order they and
// the parts of their rules are in.
func sameRules(a, b []string) bool {
	norm := func(rules []string) []string {
		var out []string
		for _, r := range rules {
			name, value, _ := strings.Cut(strings.ToUpper(strings.TrimSpace(r)), ":")
			p := strings.Split(value, ";")
			sort.Strings(p)
			out = append(out, name+":"+strings.Join(p, ";"))
		}
		sort.Strings(out)
		return out
	}
	x, y := norm(a), norm(b)
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// eventDiff names what differs between an event as the outside service has
// it and as the home has it, of what the bridge maps: summary, description,
// location, time, recurrence.
func eventDiff(outside, home Event) map[string]bool {
	a, b := eventAtHome(outside), eventAtHome(home)
	diff := map[string]bool{}
	if !sameText(a.Summary, b.Summary) {
		diff["summary"] = true
	}
	if !sameText(a.Description, b.Description) {
		diff["description"] = true
	}
	if !sameText(a.Location, b.Location) {
		diff["location"] = true
	}
	if a.AllDay != b.AllDay || !a.Start.Equal(b.Start) || !a.End.Equal(b.End) {
		diff["time"] = true
	}
	if !sameRules(a.Recurrence, b.Recurrence) {
		diff["recurrence"] = true
	}
	return diff
}

// contactDiff names what differs between a contact as the outside service
// has it and as the home has it, of what the bridge maps: names, emails,
// phones, addresses, organization, birthday, note.
func contactDiff(outside, home Contact) map[string]bool {
	a, b := contactAtHome(outside), contactAtHome(home)
	diff := map[string]bool{}
	if a.FullName != b.FullName || a.Given != b.Given || a.Family != b.Family || a.Middle != b.Middle {
		diff["names"] = true
	}
	same := func(x, y []Typed) bool {
		if len(x) != len(y) {
			return false
		}
		for i := range x {
			if x[i] != y[i] {
				return false
			}
		}
		return true
	}
	if !same(a.Emails, b.Emails) {
		diff["emails"] = true
	}
	if !same(a.Phones, b.Phones) {
		diff["phones"] = true
	}
	if len(a.Addresses) != len(b.Addresses) {
		diff["addresses"] = true
	} else {
		for i := range a.Addresses {
			if a.Addresses[i] != b.Addresses[i] {
				diff["addresses"] = true
			}
		}
	}
	if a.Company != b.Company || a.Department != b.Department || a.Title != b.Title {
		diff["organization"] = true
	}
	if a.Birthday != b.Birthday {
		diff["birthday"] = true
	}
	if !sameText(a.Note, b.Note) {
		diff["note"] = true
	}
	return diff
}
