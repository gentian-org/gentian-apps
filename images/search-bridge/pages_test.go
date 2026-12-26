// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// site is a web site, and reader a server that reads pages and reaches the
// site whatever host an address names. Its client keeps the rule for
// redirects; the rule for addresses is tested on its own, since the site is
// on this machine.
func site(t *testing.T, h http.HandlerFunc) (*server, *int) {
	t.Helper()
	asked := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Referer") != "" {
			t.Errorf("the site was sent a cookie, a credential or where the reader came from")
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	p := newPages()
	p.client = &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: checkRedirect,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
			},
		},
	}
	return &server{pages: p, client: &http.Client{}}, &asked
}

const article = `<!doctype html><html><head><title> A  page </title><style>p{color:red}</style>
<script>var secret = "program"</script></head><body>
<nav><a href="/x">Navigation</a></nav>
<h1>Gentians</h1><p>Blue <b>alpine</b> flowers,   <a href="https://elsewhere.example/q">read more</a>.</p>
<p hidden>Hidden words</p><div style="display: none">Unseen words</div><span aria-hidden="true">Unheard</span>
<ul><li>One</li><li>Two</li></ul><footer>Footer words</footer></body></html>`

// An address is remembered and fetched in one form.
func TestAnAddressHasOneForm(t *testing.T) {
	same := []string{"https://Example.org/a?b=1#top", "http://example.org/a?b=1", "https://example.org:443/a?b=1", "https://example.org./a?b=1"}
	for _, raw := range same {
		if key, err := pageKey(raw); err != nil || key != "https://example.org/a?b=1" {
			t.Errorf("%s is %q, %v", raw, key, err)
		}
	}
	if key, _ := pageKey("https://example.org"); key != "https://example.org/" {
		t.Errorf("an address without a path is %q", key)
	}
	for _, raw := range []string{"ftp://example.org/a", "file:///etc/passwd", "https://user:pw@example.org/", "https://example.org:8443/", "http://example.org:8080/", "/a", "example.org", ""} {
		if key, err := pageKey(raw); err == nil {
			t.Errorf("%q is taken for the address %q", raw, key)
		}
	}
}

// What is not a host on the public internet is told by its number.
func TestOnlyPublicAddressesAreReached(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "0.0.0.0", "224.0.0.1", "255.255.255.255", "198.18.0.1", "::1", "fe80::1", "fd00::1", "2001:db8::1", "::ffff:10.0.0.1"} {
		if public(netip.MustParseAddr(a)) {
			t.Errorf("%s is taken for a public address", a)
		}
	}
	for _, a := range []string{"1.1.1.1", "93.184.216.34", "::ffff:1.1.1.1"} {
		if !public(netip.MustParseAddr(a)) {
			t.Errorf("%s is refused", a)
		}
	}
	for address, ok := range map[string]bool{"1.1.1.1:443": true, "1.1.1.1:80": false, "1.1.1.1:8443": false, "10.0.0.1:443": false, "127.0.0.1:443": false, "nonsense": false} {
		if err := guard("tcp4", address, nil); (err == nil) != ok {
			t.Errorf("a connection to %s: %v", address, err)
		}
	}
}

// The client pages are fetched with refuses a name that resolves to this
// machine, when it connects.
func TestANameThatResolvesInsideIsNotReached(t *testing.T) {
	p := newPages()
	p.seen.add("https://localhost/")
	_, err := p.read(context.Background(), "https://localhost/")
	if err == nil || !strings.Contains(err.Error(), "not on the public internet") {
		t.Fatalf("localhost: %v", err)
	}
}

// An address no search returned is refused before anything is asked.
func TestAnAddressNoSearchReturnedIsNotRead(t *testing.T) {
	s, asked := site(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("x")) })
	s.pages.seen.add("https://example.org/gentian")
	for _, raw := range []string{"https://example.org/gentian?leak=secret", "https://example.org/other", "https://evil.example/gentian", "https://example.org/gentian/"} {
		_, err := s.pages.read(context.Background(), raw)
		if err == nil || !strings.Contains(err.Error(), "did not come from a web search") {
			t.Errorf("%s: %v", raw, err)
		}
	}
	if *asked != 0 {
		t.Errorf("the site was asked %d times", *asked)
	}
}

// A remembered address is forgotten after a while.
func TestAnAddressIsForgotten(t *testing.T) {
	m := newSeen()
	now := time.Unix(1000, 0)
	m.now = func() time.Time { return now }
	m.add("https://example.org/a")
	if !m.has("https://example.org/a") {
		t.Fatal("an address just returned is not remembered")
	}
	now = now.Add(seenFor + time.Second)
	if m.has("https://example.org/a") {
		t.Fatal("an address is remembered for ever")
	}
}

// A page is read as the text a person would read on it.
func TestAPageIsReadAsItsText(t *testing.T) {
	s, _ := site(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(article))
	})
	s.pages.seen.add("http://example.org/gentian")
	pg, err := s.pages.read(context.Background(), "https://example.org/gentian")
	if err != nil {
		t.Fatal(err)
	}
	if pg.Title != "A page" {
		t.Errorf("title %q", pg.Title)
	}
	want := "# Gentians\n\nBlue alpine flowers, read more.\n\n- One\n- Two"
	if pg.Text != want {
		t.Errorf("text:\n%q\nwant:\n%q", pg.Text, want)
	}
	if said := say(pg); !strings.HasPrefix(said, notice) || !strings.Contains(said, "Address: https://example.org/gentian\n") {
		t.Errorf("what is said: %q", said)
	}
}

// Where a page marks what it is about, the rest is left out.
func TestThePartAPageIsAboutIsItsText(t *testing.T) {
	long := strings.Repeat("What the page is about. ", 30)
	s, _ := site(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/main":
			_, _ = w.Write([]byte("<body><div>Languages and menus</div><main><p>" + long + "</p></main><div>More menus</div></body>"))
		case "/small":
			_, _ = w.Write([]byte("<body><div>The whole of the page</div><main><p>A small part</p></main></body>"))
		}
	})
	s.pages.seen.add("https://example.org/main")
	s.pages.seen.add("https://example.org/small")
	if pg, err := s.pages.read(context.Background(), "https://example.org/main"); err != nil || pg.Text != strings.TrimSpace(long) {
		t.Errorf("a page with a main part: %q, %v", pg.Text, err)
	}
	if pg, err := s.pages.read(context.Background(), "https://example.org/small"); err != nil || pg.Text != "The whole of the page\n\nA small part" {
		t.Errorf("a page with a small main part: %q, %v", pg.Text, err)
	}
}

// A page in another encoding is read as text.
func TestAPageInAnotherEncodingIsRead(t *testing.T) {
	s, _ := site(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=iso-8859-1")
		_, _ = w.Write([]byte("<p>Z\xfcrich</p>"))
	})
	s.pages.seen.add("https://example.org/z")
	pg, err := s.pages.read(context.Background(), "https://example.org/z")
	if err != nil || pg.Text != "Zürich" {
		t.Fatalf("%q, %v", pg.Text, err)
	}
}

// A long page is cut, and says so.
func TestALongPageIsCut(t *testing.T) {
	s, _ := site(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(strings.Repeat("word ", maxPageText)))
	})
	s.pages.seen.add("https://example.org/long")
	pg, err := s.pages.read(context.Background(), "https://example.org/long")
	if err != nil || !strings.HasSuffix(pg.Text, "this is its beginning.]") || len([]rune(pg.Text)) > maxPageText+100 {
		t.Fatalf("%d characters, %v", len([]rune(pg.Text)), err)
	}
}

// What is no page of text, is missing or is empty is answered with why.
func TestWhatCannotBeReadIsSaid(t *testing.T) {
	cases := map[string]struct {
		h    http.HandlerFunc
		want string
	}{
		"/file": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF"))
		}, "holds no page of text (application/pdf)"},
		"/gone": {func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "gone", http.StatusNotFound) }, "the site answered 404"},
		"/empty": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html><body><script>render()</script></body></html>"))
		}, "has no text that can be read"},
	}
	for path, c := range cases {
		s, _ := site(t, c.h)
		s.pages.seen.add("https://example.org" + path)
		_, err := s.pages.read(context.Background(), "https://example.org"+path)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", path, err)
		}
		if err != nil && strings.Contains(err.Error(), path) {
			t.Errorf("%s: the answer repeats the address: %v", path, err)
		}
	}
}

// A page that has moved is followed to another https address, and to
// nothing else.
func TestARedirectIsHeldToTheRule(t *testing.T) {
	s, _ := site(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/moved":
			http.Redirect(w, r, "https://www.example.org/there", http.StatusFound)
		case "/there":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("arrived at " + r.Host))
		case "/down":
			http.Redirect(w, r, "http://example.org/there", http.StatusFound)
		case "/port":
			http.Redirect(w, r, "https://example.org:8443/there", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		}
	})
	for _, path := range []string{"/moved", "/down", "/port", "/loop"} {
		s.pages.seen.add("https://example.org" + path)
	}
	pg, err := s.pages.read(context.Background(), "https://example.org/moved")
	if err != nil || pg.Text != "arrived at www.example.org" {
		t.Fatalf("a moved page: %q, %v", pg.Text, err)
	}
	for _, path := range []string{"/down", "/port", "/loop"} {
		if _, err := s.pages.read(context.Background(), "https://example.org"+path); err == nil || !strings.Contains(err.Error(), "redirects") {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// An app's loader is answered one text per address, in order, and a page
// that is not read with why in its place.
func TestALoaderIsAnsweredInOrderAndNeverWithNothing(t *testing.T) {
	s, _ := site(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("page " + r.URL.Path))
	})
	s.pages.seen.add("https://example.org/a")
	s.pages.seen.add("https://example.org/b")
	req := httptest.NewRequest(http.MethodPost, "/pages", strings.NewReader(`{"urls":["https://example.org/a","https://unknown.example/x","https://example.org/b"]}`))
	req.Header.Set("Authorization", "Bearer anything")
	rec := httptest.NewRecorder()
	s.pages.load(rec, req)
	var out []struct {
		Content  string            `json:"page_content"`
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out) != 3 {
		t.Fatalf("%d: %s", rec.Code, rec.Body.String())
	}
	if !strings.HasSuffix(out[0].Content, "page /a") || !strings.HasSuffix(out[2].Content, "page /b") || out[0].Metadata["source"] != "https://example.org/a" {
		t.Errorf("pages: %+v", out)
	}
	if !strings.Contains(out[1].Content, "did not come from a web search") {
		t.Errorf("a page not read: %q", out[1].Content)
	}
	for _, body := range []string{`{"urls":[]}`, `{}`, `nonsense`, `{"urls":["` + strings.Repeat(`x","`, maxLoad) + `x"]}`} {
		rec := httptest.NewRecorder()
		s.pages.load(rec, httptest.NewRequest(http.MethodPost, "/pages", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%.30s: %d", body, rec.Code)
		}
	}
}

// An app's search is SearXNG's answer handed on, and what it returned can
// then be read; an agent's search likewise, by the tool.
func TestWhatASearchReturnedCanBeRead(t *testing.T) {
	var asked string
	eng := engine(t, &asked)
	defer eng.Close()
	s, _ := site(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("the page " + r.URL.Path))
	})
	s.searchURL = eng.URL

	rec := httptest.NewRecorder()
	s.appSearch(rec, httptest.NewRequest(http.MethodGet, "/search?q=gentian&format=html&language=de", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"url":"https://example.org/gentian"`) {
		t.Fatalf("%d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(asked, "format=json") || !strings.Contains(asked, "q=gentian") || !strings.Contains(asked, "language=de") {
		t.Errorf("the search service was asked %q", asked)
	}
	// The second result came in http and is read in https.
	for _, raw := range []string{"https://example.org/gentian", "http://example.com/2"} {
		if _, err := s.pages.read(context.Background(), raw); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
	if s.pages.seen.has("file:///etc/passwd") {
		t.Error("a result that is no web address is remembered")
	}

	// A new server: nothing is remembered until the tool has searched.
	s2, _ := site(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("read by an agent"))
	})
	s2.searchURL = eng.URL
	read := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read-page.v1","arguments":{"url":"https://example.org/gentian"}}}`
	_, out := post(t, s2, read, true)
	if res := out["result"].(map[string]any); res["isError"] != true {
		t.Fatalf("a page read before any search: %v", res)
	}
	post(t, s2, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search-web.v1","arguments":{"query":"gentian"}}}`, true)
	_, out = post(t, s2, read, true)
	res := out["result"].(map[string]any)
	if res["isError"] == true || res["structuredContent"].(map[string]any)["text"] != "read by an agent" {
		t.Fatalf("a page read after the search: %v", res)
	}
	if _, out := post(t, s2, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read-page.v1","arguments":{"url":"https://example.org/gentian","extra":1}}}`, true); out["result"].(map[string]any)["isError"] != true {
		t.Error("an argument the tool does not have was accepted")
	}
}

// The reading of pages is offered only where it is on.
func TestReadingIsOfferedOnlyWhereItIsOn(t *testing.T) {
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	names := func(s *server) string {
		_, out := post(t, s, list, false)
		var b []string
		for _, tl := range out["result"].(map[string]any)["tools"].([]any) {
			b = append(b, tl.(map[string]any)["name"].(string)+": "+tl.(map[string]any)["description"].(string))
		}
		return strings.Join(b, "\n")
	}
	off := names(&server{client: &http.Client{}})
	if strings.Contains(off, "read-page") || !strings.Contains(off, "it does not open the pages") {
		t.Errorf("without pages: %s", off)
	}
	on := names(&server{client: &http.Client{}, pages: newPages()})
	if !strings.Contains(on, "read-page.v1: ") || strings.Contains(on, "it does not open the pages") || !strings.Contains(on, "read-page reads a page it returned") {
		t.Errorf("with pages: %s", on)
	}
	_, out := post(t, &server{client: &http.Client{}}, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read-page.v1","arguments":{"url":"https://example.org/"}}}`, true)
	if out["error"] == nil {
		t.Errorf("read-page was answered where it is off: %v", out)
	}
}
