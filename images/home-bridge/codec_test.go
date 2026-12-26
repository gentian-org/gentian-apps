// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"strings"
	"testing"
	"time"
)

func TestSafeName(t *testing.T) {
	for in, out := range map[string]string{
		"report.docx":      "report.docx",
		"a/b\\c.txt":       "a_b_c.txt",
		"..":               "_",
		".":                "_",
		"":                 "_",
		"   ":              "_",
		"../../etc/passwd": "__.._etc_passwd",
		".hidden":          "_hidden",
		"...":              "_",
		"trailing. . ":     "trailing",
		"  padded  ":       "padded",
		"tab\there\x00\n":  "tab_here__",
		"bad\xffutf8":      "bad_utf8",
		"upload.part":      "upload.part_",
		"Ünïcödé 文件.txt":   "Ünïcödé 文件.txt",
	} {
		if got := safeName(in); got != out {
			t.Errorf("safeName(%q) = %q, want %q", in, got, out)
		}
		again := safeName(in)
		if strings.ContainsAny(again, "/\\") || again == "." || again == ".." || again == "" {
			t.Errorf("safeName(%q) = %q is not one safe segment", in, again)
		}
	}
	long := safeName(strings.Repeat("é", 300) + ".docx")
	if len(long) > maxName || !strings.HasSuffix(long, ".docx") || strings.ContainsRune(long, '\uFFFD') {
		t.Errorf("a long name became %d bytes: %q", len(long), long)
	}
	if got := safeFolder("/My/../Drive//"); got != "My/_/Drive" {
		t.Errorf("safeFolder = %q", got)
	}
	if got := fileURL("http://h/dav/files/ada/", "One Drive/a#b?.txt"); got != "http://h/dav/files/ada/One%20Drive/a%23b%3F.txt" {
		t.Errorf("fileURL = %q", got)
	}
	if got := withSuffix("report.docx", " (x)"); got != "report (x).docx" {
		t.Errorf("withSuffix = %q", got)
	}
	if got := withSuffix("Makefile", " (x)"); got != "Makefile (x)" {
		t.Errorf("withSuffix = %q", got)
	}
}

func lineOf(body, prefix string) string {
	unfolded := strings.ReplaceAll(body, "\r\n ", "")
	for _, l := range strings.Split(unfolded, "\r\n") {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

func TestEncodeEvent(t *testing.T) {
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	zurich, _ := time.LoadLocation("Europe/Zurich")
	ev := Event{
		ID: "e1", Summary: "Planning; Q1, all hands", Description: "Line one\nLine two \\ done",
		Location: strings.Repeat("Großer Saal, ", 12),
		Start:    time.Date(2027, 1, 5, 10, 0, 0, 0, zurich), End: time.Date(2027, 1, 5, 11, 30, 0, 0, zurich),
		Modified:  time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC),
		Organizer: Attendee{Name: "Hopper, Grace", Email: "grace@example.org"},
		Attendees: []Attendee{{Name: "Alan", Email: "alan@example.org"}, {Name: "No Mail"}},
	}
	body := string(encodeEvent(ev, "e1@microsoft.bridge", now))
	for _, l := range strings.Split(strings.TrimSuffix(body, "\r\n"), "\r\n") {
		if len(l) > 75 {
			t.Errorf("a line of %d octets: %q", len(l), l)
		}
	}
	if !strings.HasPrefix(body, "BEGIN:VCALENDAR\r\nVERSION:2.0\r\n") || !strings.HasSuffix(body, "END:VEVENT\r\nEND:VCALENDAR\r\n") {
		t.Fatalf("frame:\n%s", body)
	}
	for prefix, line := range map[string]string{
		"UID:":           "UID:e1@microsoft.bridge",
		"SUMMARY:":       `SUMMARY:Planning\; Q1\, all hands`,
		"DESCRIPTION:":   `DESCRIPTION:Line one\nLine two \\ done`,
		"DTSTART":        "DTSTART:20270105T090000Z",
		"DTEND":          "DTEND:20270105T103000Z",
		"LAST-MODIFIED:": "LAST-MODIFIED:20261201T080000Z",
		"DTSTAMP:":       "DTSTAMP:20261201T080000Z",
		"ORGANIZER":      `ORGANIZER;SCHEDULE-AGENT=CLIENT;CN="Hopper, Grace":mailto:grace@example.org`,
		"ATTENDEE":       "ATTENDEE;SCHEDULE-AGENT=CLIENT;CN=Alan:mailto:alan@example.org",
	} {
		if got := lineOf(body, prefix); got != line {
			t.Errorf("%s line is %q, want %q", prefix, got, line)
		}
	}
	if strings.Count(body, "ATTENDEE") != 1 || strings.Contains(body, "STATUS") || strings.Contains(body, "RRULE") {
		t.Errorf("body:\n%s", body)
	}
	if !strings.Contains(lineOf(body, "LOCATION:"), "Großer Saal\\, Großer Saal") {
		t.Errorf("a folded line did not unfold: %q", lineOf(body, "LOCATION:"))
	}

	// A series keeps its hour of the day in its own time zone.
	ev.Zone, ev.Recurrence, ev.Cancelled = "Europe/Zurich", []string{"RRULE:FREQ=WEEKLY;BYDAY=TU", "EXDATE;TZID=Europe/Zurich:20270112T100000", "X-EVIL:1"}, true
	body = string(encodeEvent(ev, "e1@microsoft.bridge", now))
	if lineOf(body, "DTSTART") != "DTSTART;TZID=Europe/Zurich:20270105T100000" || lineOf(body, "DTEND") != "DTEND;TZID=Europe/Zurich:20270105T113000" {
		t.Errorf("series times: %q %q", lineOf(body, "DTSTART"), lineOf(body, "DTEND"))
	}
	if lineOf(body, "RRULE") != "RRULE:FREQ=WEEKLY;BYDAY=TU" || lineOf(body, "EXDATE") == "" || strings.Contains(body, "X-EVIL") || lineOf(body, "STATUS") != "STATUS:CANCELLED" {
		t.Errorf("series:\n%s", body)
	}

	// All day: dates, the end the day after the last.
	day := Event{ID: "e2", AllDay: true, Start: time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2027, 2, 3, 0, 0, 0, 0, time.UTC)}
	body = string(encodeEvent(day, "e2@google.bridge", now))
	if lineOf(body, "DTSTART") != "DTSTART;VALUE=DATE:20270201" || lineOf(body, "DTEND") != "DTEND;VALUE=DATE:20270203" || lineOf(body, "DTSTAMP") != "DTSTAMP:20261226T090000Z" {
		t.Errorf("all day:\n%s", body)
	}
}

func TestEncodeContact(t *testing.T) {
	c := Contact{
		ID: "c1", FullName: "Grace Hopper", Given: "Grace", Family: "Hopper", Middle: "B.",
		Emails:    []Typed{{Type: "work", Value: "grace@example.org"}, {Value: " "}},
		Phones:    []Typed{{Type: "mobile", Value: "+1 555 0100"}, {Type: "home", Value: "+1 555 0101"}},
		Addresses: []Address{{Type: "work", Street: "1 Navy Yard; Bldg 2", City: "Arlington", Region: "VA", Zip: "22202", Country: "USA"}, {}},
		Company:   "US Navy", Department: "Research", Title: "Rear Admiral", Birthday: "1906-12-09", Note: "COBOL,\nFLOW-MATIC",
	}
	body := string(encodeContact(c, "c1@google.bridge"))
	for _, line := range []string{
		"BEGIN:VCARD", "VERSION:3.0", "UID:c1@google.bridge", "FN:Grace Hopper", "N:Hopper;Grace;B.;;",
		"EMAIL;TYPE=INTERNET,WORK:grace@example.org", "TEL;TYPE=CELL:+1 555 0100", "TEL;TYPE=HOME:+1 555 0101",
		`ADR;TYPE=WORK:;;1 Navy Yard\; Bldg 2;Arlington;VA;22202;USA`, "ORG:US Navy;Research", "TITLE:Rear Admiral",
		"BDAY:1906-12-09", `NOTE:COBOL\,\nFLOW-MATIC`, "END:VCARD",
	} {
		if !strings.Contains(body, line+"\r\n") {
			t.Errorf("no line %q in\n%s", line, body)
		}
	}
	if strings.Count(body, "EMAIL") != 1 || strings.Count(body, "ADR") != 1 {
		t.Errorf("empty values were written:\n%s", body)
	}
	// A contact that is only a company or an address still has its FN.
	if body := string(encodeContact(Contact{Company: "ACME"}, "u")); !strings.Contains(body, "FN:ACME\r\n") {
		t.Errorf("FN of a company:\n%s", body)
	}
	if body := string(encodeContact(Contact{Emails: []Typed{{Value: "a@b.c"}}}, "u")); !strings.Contains(body, "FN:a@b.c\r\n") {
		t.Errorf("FN of an address:\n%s", body)
	}
}

func TestPlain(t *testing.T) {
	for in, out := range map[string]string{
		"just text": "just text",
		"<html><head><style>p{}</style></head><body><p>Hello&nbsp;<b>there</b></p><p>Bye &amp; thanks<br>now</p></body></html>": "Hello there\nBye & thanks\nnow",
		"a &lt; b": "a < b",
	} {
		if got := plain(in); got != out {
			t.Errorf("plain(%q) = %q, want %q", in, got, out)
		}
	}
}

func TestEveryWindowsZoneIsAZoneTheBinaryKnows(t *testing.T) {
	for windows, iana := range windowsZones {
		if _, err := time.LoadLocation(iana); err != nil {
			t.Errorf("%s -> %s: %v", windows, iana, err)
		}
	}
	for in, out := range map[string]string{
		"W. Europe Standard Time": "Europe/Berlin", "Europe/Zurich": "Europe/Zurich", "UTC": "UTC",
		"tzone://Microsoft/Utc": "UTC", "Customized Time Zone": "", "": "", "Not/AZone": "",
	} {
		if got := ianaZone(in); got != out {
			t.Errorf("ianaZone(%q) = %q, want %q", in, got, out)
		}
	}
}
