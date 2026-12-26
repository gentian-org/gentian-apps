// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDAVFindsThePersonsPlaces(t *testing.T) {
	h := newFakeHome(t, "ada")
	d := h.davFor("ada")
	ctx := context.Background()
	root, err := d.filesRoot(ctx)
	if err != nil || root != h.root()+"files/ada/" {
		t.Fatalf("files root %q %v", root, err)
	}
	cal, err := d.homeSet(ctx, Calendars)
	if err != nil || cal != h.srv.URL+"/dav/calendars/ada/" {
		t.Fatalf("calendar home %q %v", cal, err)
	}
	book, err := d.homeSet(ctx, Contacts)
	if err != nil || book != h.srv.URL+"/dav/addressbooks/users/ada/" {
		t.Fatalf("address book home %q %v", book, err)
	}
	// Somebody the home does not know.
	stranger := h.davFor("mallory")
	if _, err := stranger.filesRoot(ctx); !errors.Is(err, ErrNoHome) {
		t.Fatalf("a stranger's files: %v", err)
	}
	if _, err := stranger.homeSet(ctx, Calendars); !errors.Is(err, ErrNoHome) {
		t.Fatalf("a stranger's calendars: %v", err)
	}
}

func TestDAVWritesNameTheVersionTheyReplace(t *testing.T) {
	h := newFakeHome(t, "ada")
	d := h.davFor("ada")
	ctx := context.Background()
	target := h.root() + "files/ada/a.txt"
	etag, err := d.put(ctx, target, "text/plain", strings.NewReader("one"), 3, "", true)
	if err != nil || etag == "" {
		t.Fatalf("%q %v", etag, err)
	}
	if _, err := d.put(ctx, target, "text/plain", strings.NewReader("two"), 3, "", true); !errors.Is(err, ErrChanged) {
		t.Fatalf("a new copy over an old one: %v", err)
	}
	if _, err := d.put(ctx, target, "text/plain", strings.NewReader("two"), 3, "stale", false); !errors.Is(err, ErrChanged) {
		t.Fatalf("over another version: %v", err)
	}
	next, err := d.put(ctx, target, "text/plain", strings.NewReader("two"), 3, etag, false)
	if err != nil || next == etag {
		t.Fatalf("%q %v", next, err)
	}
	st, err := d.stat(ctx, target)
	if err != nil || !st.Exists || st.Folder || st.ETag != next || st.Size != 3 {
		t.Fatalf("%+v %v", st, err)
	}
	if _, err := d.put(ctx, h.root()+"files/ada/no/such/a.txt", "text/plain", strings.NewReader("x"), 1, "", true); !errors.Is(err, errNoParent) {
		t.Fatalf("into a folder that is not there: %v", err)
	}
	if err := d.remove(ctx, target, etag); !errors.Is(err, ErrChanged) {
		t.Fatalf("removing another version: %v", err)
	}
	if err := d.remove(ctx, target, next); err != nil {
		t.Fatal(err)
	}
	if err := d.remove(ctx, target, next); err != nil {
		t.Fatalf("what is gone is gone: %v", err)
	}
	if st, _ := d.stat(ctx, target); st.Exists {
		t.Fatal("still there")
	}
	if err := d.move(ctx, target, h.root()+"files/ada/b.txt"); !errors.Is(err, errMissing) {
		t.Fatalf("moving what is not there: %v", err)
	}
}

// A home that names a place at another host is not followed there with the
// person's token, and neither is a redirect.
func TestDAVKeepsTheTokenAtTheHome(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the token left the home")
	}))
	defer elsewhere.Close()
	home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dav/":
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = w.Write([]byte(`<d:multistatus xmlns:d="DAV:"><d:response><d:href>/dav/</d:href><d:propstat><d:prop><d:current-user-principal><d:href>` + elsewhere.URL + `/principals/ada/</d:href></d:current-user-principal></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`))
		default:
			http.Redirect(w, r, elsewhere.URL+"/", http.StatusFound)
		}
	}))
	defer home.Close()
	d := &DAV{Root: home.URL + "/dav/", Client: newHTTPClient(), Token: func(context.Context) (string, error) { return "t", nil }}
	if _, err := d.homeSet(context.Background(), Calendars); err == nil {
		t.Fatal("a principal at another host was asked")
	}
	if _, err := d.stat(context.Background(), home.URL+"/redirecting"); err == nil {
		t.Fatal("a redirect was taken for an answer")
	}
}

func TestTag(t *testing.T) {
	for in, out := range map[string]string{`"abc"`: "abc", `W/"abc"`: "abc", "abc": "abc", "": ""} {
		if got := tag(in); got != out {
			t.Errorf("tag(%q) = %q", in, got)
		}
	}
}
