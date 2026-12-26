// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
)

// fakeHome is a home in memory: enough of WebDAV, CalDAV and CardDAV to
// mirror into, with a person's token being "home-<person>".
type fakeHome struct {
	mu       sync.Mutex
	nodes    map[string]*homeNode
	accounts map[string]bool
	seq      int
	requests []string       // "METHOD path" of every request, in order
	failing  map[string]int // "METHOD path" -> the status it answers with
	srv      *httptest.Server
}

type homeNode struct {
	dir   bool
	data  []byte
	etag  string
	kind  string // "calendar" or "addressbook" for a collection of that sort
	title string
}

func newFakeHome(t *testing.T, people ...string) *fakeHome {
	t.Helper()
	h := &fakeHome{nodes: map[string]*homeNode{}, accounts: map[string]bool{}, failing: map[string]int{}}
	for _, p := range people {
		h.addAccount(p)
	}
	h.srv = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *fakeHome) addAccount(person string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.accounts[person] = true
	for _, p := range []string{"/dav/files/" + person, "/dav/calendars/" + person, "/dav/addressbooks/users/" + person} {
		h.nodes[p] = &homeNode{dir: true}
	}
}

func (h *fakeHome) root() string { return h.srv.URL + "/dav/" }

func (h *fakeHome) next() string {
	h.seq++
	return fmt.Sprintf("e%d", h.seq)
}

// file is a file's content in a person's files; ok is false where there is
// none.
func (h *fakeHome) file(person, rel string) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := h.nodes["/dav/files/"+person+"/"+rel]
	if n == nil || n.dir {
		return "", false
	}
	return string(n.data), true
}

func (h *fakeHome) has(path string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.nodes[path] != nil
}

// write is somebody changing or adding a file at the home.
func (h *fakeHome) write(person, rel, data string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nodes["/dav/files/"+person+"/"+rel] = &homeNode{data: []byte(data), etag: h.next()}
}

// tree lists the paths under a prefix, sorted.
func (h *fakeHome) tree(prefix string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for p := range h.nodes {
		if strings.HasPrefix(p, prefix+"/") {
			out = append(out, strings.TrimPrefix(p, prefix+"/"))
		}
	}
	sort.Strings(out)
	return out
}

// count is how many requests of a method were made.
func (h *fakeHome) count(method string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.requests {
		if strings.HasPrefix(r, method+" ") {
			n++
		}
	}
	return n
}

func (h *fakeHome) forget() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = nil
}

func parentOf(p string) string { return p[:strings.LastIndex(p, "/")] }

func hrefOf(p string, dir bool) string {
	parts := strings.Split(p, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	out := strings.Join(parts, "/")
	if dir {
		out += "/"
	}
	return out
}

var displayName = regexp.MustCompile(`<d:displayname>([^<]*)</d:displayname>`)

func (h *fakeHome) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := strings.TrimSuffix(r.URL.Path, "/")
	h.requests = append(h.requests, r.Method+" "+p)
	person := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer home-")
	if !h.accounts[person] {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if code := h.failing[r.Method+" "+p]; code != 0 {
		w.WriteHeader(code)
		return
	}
	body, _ := io.ReadAll(r.Body)
	match := func() bool {
		n := h.nodes[p]
		if r.Header.Get("If-None-Match") == "*" && n != nil {
			return false
		}
		if im := r.Header.Get("If-Match"); im != "" && (n == nil || `"`+n.etag+`"` != im) {
			return false
		}
		return true
	}
	switch r.Method {
	case "PROPFIND":
		var b strings.Builder
		b.WriteString(`<?xml version="1.0"?><d:multistatus xmlns:d="DAV:" xmlns:cal="urn:ietf:params:xml:ns:caldav" xmlns:card="urn:ietf:params:xml:ns:carddav">`)
		switch {
		case p == "/dav":
			b.WriteString(`<d:response><d:href>/dav/</d:href><d:propstat><d:prop><d:current-user-principal><d:href>/dav/principals/users/` + person + `/</d:href></d:current-user-principal></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
		case p == "/dav/principals/users/"+person:
			b.WriteString(`<d:response><d:href>` + p + `/</d:href><d:propstat><d:prop>` +
				`<cal:calendar-home-set><d:href>/dav/calendars/` + person + `/</d:href></cal:calendar-home-set>` +
				`<card:addressbook-home-set><d:href>/dav/addressbooks/users/` + person + `/</d:href></card:addressbook-home-set>` +
				`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
		default:
			n := h.nodes[p]
			if n == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			paths := []string{p}
			if r.Header.Get("Depth") == "1" {
				for q := range h.nodes {
					if parentOf(q) == p {
						paths = append(paths, q)
					}
				}
			}
			sort.Strings(paths)
			for _, q := range paths {
				n := h.nodes[q]
				b.WriteString(`<d:response><d:href>` + hrefOf(q, n.dir) + `</d:href><d:propstat><d:prop>`)
				if n.dir {
					b.WriteString(`<d:resourcetype><d:collection/></d:resourcetype>`)
				} else {
					fmt.Fprintf(&b, `<d:resourcetype/><d:getetag>&quot;%s&quot;</d:getetag><d:getcontentlength>%d</d:getcontentlength>`, n.etag, len(n.data))
				}
				b.WriteString(`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
			}
		}
		b.WriteString(`</d:multistatus>`)
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, b.String())
	case http.MethodGet:
		n := h.nodes[p]
		if n == nil || n.dir {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("ETag", `"`+n.etag+`"`)
		_, _ = w.Write(n.data)
	case "MKCOL", "MKCALENDAR":
		if h.nodes[p] != nil {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if h.nodes[parentOf(p)] == nil {
			w.WriteHeader(http.StatusConflict)
			return
		}
		n := &homeNode{dir: true}
		if r.Method == "MKCALENDAR" {
			n.kind = "calendar"
		} else if strings.Contains(string(body), "addressbook") {
			n.kind = "addressbook"
		}
		if m := displayName.FindSubmatch(body); m != nil {
			n.title = string(m[1])
		}
		h.nodes[p] = n
		w.WriteHeader(http.StatusCreated)
	case http.MethodPut:
		if parent := h.nodes[parentOf(p)]; parent == nil || !parent.dir {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if !match() {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		status := http.StatusNoContent
		if h.nodes[p] == nil {
			status = http.StatusCreated
		}
		n := &homeNode{data: body, etag: h.next()}
		h.nodes[p] = n
		w.Header().Set("ETag", `"`+n.etag+`"`)
		w.WriteHeader(status)
	case http.MethodDelete:
		if h.nodes[p] == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if !match() {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		for q := range h.nodes {
			if q == p || strings.HasPrefix(q, p+"/") {
				delete(h.nodes, q)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	case "MOVE":
		dest, err := url.Parse(r.Header.Get("Destination"))
		if err != nil || dest.Host != r.Host {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		to := strings.TrimSuffix(dest.Path, "/")
		switch {
		case h.nodes[p] == nil:
			w.WriteHeader(http.StatusNotFound)
			return
		case h.nodes[parentOf(to)] == nil:
			w.WriteHeader(http.StatusConflict)
			return
		case h.nodes[to] != nil:
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		moved := map[string]*homeNode{}
		for q, n := range h.nodes {
			if q == p || strings.HasPrefix(q, p+"/") {
				moved[to+strings.TrimPrefix(q, p)] = n
				delete(h.nodes, q)
			}
		}
		for q, n := range moved {
			h.nodes[q] = n
		}
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// davFor is the home's side as a person.
func (h *fakeHome) davFor(person string) *DAV {
	return &DAV{
		Root:   h.root(),
		Client: newHTTPClient(),
		Token:  func(context.Context) (string, error) { return "home-" + person, nil },
	}
}
