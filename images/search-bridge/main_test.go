// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// engine is a search service that answers three results, one of them with
// no web address, and records what it was asked.
func engine(t *testing.T, asked *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*asked = r.URL.RawQuery
		if r.Header.Get("Authorization") != "" {
			t.Errorf("the caller's credential was passed on to the search service")
		}
		_, _ = w.Write([]byte(`{"results":[
			{"title":"Gentian  flowers","url":"https://example.org/gentian","content":"Blue\n alpine   flowers."},
			{"title":"A file","url":"file:///etc/passwd","content":"x"},
			{"title":"Second","url":"http://example.com/2","content":"` + strings.Repeat("a", 900) + `"}]}`))
	}))
}

func post(t *testing.T, s *server, body string, auth bool) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Accept", "application/json, text/event-stream")
	if auth {
		req.Header.Set("Authorization", "Bearer person-token")
	}
	rec := httptest.NewRecorder()
	s.mcp(rec, req)
	out := map[string]any{}
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("answer is no JSON: %s", rec.Body.String())
		}
	}
	return rec.Code, out
}

// The tools are listed without a handshake and without a credential, under
// the name a caller splits into the tool and its version.
func TestTheToolIsListedWithoutHandshakeOrCredential(t *testing.T) {
	s := &server{}
	code, out := post(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, false)
	if code != http.StatusOK {
		t.Fatalf("tools/list = %d", code)
	}
	tools := out["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "search-web.v1" {
		t.Fatalf("tools = %v", tools)
	}
	if !strings.Contains(tools[0].(map[string]any)["description"].(string), "leave the workspace") {
		t.Fatal("the tool does not say that a query leaves the workspace")
	}
}

// A call searches, leaves out what has no web address, cuts excerpts short
// and answers both as text and as an object. The caller's credential stays
// here.
func TestACallSearchesAndAnswersTextAndAnObject(t *testing.T) {
	asked := ""
	e := engine(t, &asked)
	defer e.Close()
	s := &server{searchURL: e.URL + "/search", client: e.Client()}
	code, out := post(t, s, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"search-web.v1","arguments":{"query":" gentian ","language":"de-CH","time_range":"year"}}}`, true)
	if code != http.StatusOK || out["error"] != nil {
		t.Fatalf("call = %d %v", code, out)
	}
	for _, want := range []string{"q=gentian", "format=json", "language=de-CH", "time_range=year"} {
		if !strings.Contains(asked, want) {
			t.Errorf("the search service was asked %q, without %s", asked, want)
		}
	}
	result := out["result"].(map[string]any)
	if result["isError"] == true {
		t.Fatalf("the call failed: %v", result)
	}
	hits := result["structuredContent"].(map[string]any)["results"].([]any)
	if len(hits) != 2 {
		t.Fatalf("results = %v", hits)
	}
	first := hits[0].(map[string]any)
	if first["title"] != "Gentian flowers" || first["url"] != "https://example.org/gentian" || first["snippet"] != "Blue alpine flowers." {
		t.Fatalf("first = %v", first)
	}
	if n := len([]rune(hits[1].(map[string]any)["snippet"].(string))); n != maxSnippet {
		t.Fatalf("an excerpt of %d characters", n)
	}
	text := result["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "1. Gentian flowers") || strings.Contains(text, "/etc/passwd") {
		t.Fatalf("text = %s", text)
	}
}

// count limits the results.
func TestCountLimitsTheResults(t *testing.T) {
	asked := ""
	e := engine(t, &asked)
	defer e.Close()
	s := &server{searchURL: e.URL + "/search", client: e.Client()}
	_, out := post(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search-web.v1","arguments":{"query":"x","count":1}}}`, true)
	if hits := out["result"].(map[string]any)["structuredContent"].(map[string]any)["results"].([]any); len(hits) != 1 {
		t.Fatalf("results = %v", hits)
	}
}

// What the schema refuses is refused here, as the tool's own answer, and
// the search service is not asked.
func TestArgumentsAreHeldToTheSchema(t *testing.T) {
	asked := ""
	e := engine(t, &asked)
	defer e.Close()
	s := &server{searchURL: e.URL + "/search", client: e.Client()}
	for name, args := range map[string]string{
		"no query":         `{}`,
		"an empty query":   `{"query":"  "}`,
		"a long query":     `{"query":"` + strings.Repeat("a", maxQuery+1) + `"}`,
		"too many":         `{"query":"x","count":11}`,
		"none":             `{"query":"x","count":0}`,
		"a language":       `{"query":"x","language":"english"}`,
		"a time range":     `{"query":"x","time_range":"week"}`,
		"an unknown field": `{"query":"x","engines":"google"}`,
	} {
		_, out := post(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search-web.v1","arguments":`+args+`}}`, true)
		result, _ := out["result"].(map[string]any)
		if result == nil || result["isError"] != true {
			t.Errorf("%s was not refused: %v", name, out)
		}
	}
	if asked != "" {
		t.Fatalf("the search service was asked %q for a refused call", asked)
	}
}

// A call without a credential, a call of another tool and an unknown method
// are protocol errors; a notification is accepted and not answered; a GET is
// refused.
func TestWhatIsNoCallOfTheToolIsRefused(t *testing.T) {
	s := &server{}
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search-web.v1","arguments":{"query":"x"}}}`
	if _, out := post(t, s, call, false); out["error"] == nil {
		t.Fatalf("a call without a credential was answered: %v", out)
	}
	if _, out := post(t, s, strings.Replace(call, "search-web.v1", "fetch-page.v1", 1), true); out["error"] == nil {
		t.Fatalf("another tool was called: %v", out)
	}
	if _, out := post(t, s, `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, true); out["error"] == nil {
		t.Fatalf("an unknown method was answered: %v", out)
	}
	if code, out := post(t, s, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, false); code != http.StatusAccepted || len(out) != 0 {
		t.Fatalf("a notification = %d %v", code, out)
	}
	if _, out := post(t, s, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`, false); out["result"] == nil {
		t.Fatalf("initialize = %v", out)
	}
	rec := httptest.NewRecorder()
	s.mcp(rec, httptest.NewRequest(http.MethodGet, "/mcp", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", rec.Code)
	}
}

// A search service that fails is the tool's answer, marked as an error.
func TestAFailedSearchIsTheToolsAnswer(t *testing.T) {
	e := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer e.Close()
	s := &server{searchURL: e.URL + "/search", client: e.Client()}
	_, out := post(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search-web.v1","arguments":{"query":"x"}}}`, true)
	result, _ := out["result"].(map[string]any)
	if result == nil || result["isError"] != true {
		t.Fatalf("a failed search = %v", out)
	}
}
