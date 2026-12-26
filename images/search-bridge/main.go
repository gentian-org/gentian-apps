// SPDX-License-Identifier: AGPL-3.0-or-later

// search-bridge is the tool server of the search bridge: it offers a
// tenant's agents one tool, search-web, and answers it by asking the SearXNG
// that runs beside it in the same pod.
//
// It speaks MCP over HTTP without a session: every request is one JSON-RPC
// call answered in JSON, and tools/list and tools/call need no handshake
// first. Its caller is the tenant's component that checks every tool call
// made for a person; the network admits nothing else.
//
// What leaves the pod is SearXNG's business: this server reaches SearXNG and
// nothing else. The words of a search go to the search engines; the token a
// call carries goes nowhere and is never logged.
//
// With PAGES=on it also reads a page a search returned, for the agents and
// for the tenant's apps, and then it does reach the outside itself
// (pages.go).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// toolName is the tool as a caller names it: name, a dot, v and the
	// version, which the bridge's profile lists as search-web, version 1.
	toolName = "search-web.v1"

	protocolVersion = "2025-06-18"

	maxQuery    = 400
	maxResults  = 10
	defaultHits = 5
	maxSnippet  = 500
	maxBody     = 64 << 10
	maxAnswer   = 4 << 20
)

var tool = map[string]any{
	"name":  toolName,
	"title": "Search the web",
	"description": "Searches the web and returns the titles, addresses and short excerpts of the results. " +
		"The words searched for leave the workspace: they are sent to public search engines, without anything that says who asked. " +
		"Do not put personal or confidential data in a query. It returns excerpts only; it does not open the pages.",
	"inputSchema": map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"query"},
		"properties": map[string]any{
			"query":      map[string]any{"type": "string", "minLength": 1, "maxLength": maxQuery, "description": "What to search for."},
			"count":      map[string]any{"type": "integer", "minimum": 1, "maximum": maxResults, "description": fmt.Sprintf("How many results to return; %d where absent.", defaultHits)},
			"language":   map[string]any{"type": "string", "pattern": "^[a-z]{2}(-[A-Z]{2})?$", "description": "Prefer results in this language, such as en or de-CH."},
			"time_range": map[string]any{"type": "string", "enum": []string{"day", "month", "year"}, "description": "Only results from the last day, month or year."},
		},
	},
	"annotations": map[string]any{"readOnlyHint": true, "openWorldHint": true},
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type arguments struct {
	Query     string `json:"query"`
	Count     *int   `json:"count"`
	Language  string `json:"language"`
	TimeRange string `json:"time_range"`
}

type hit struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet,omitempty"`
}

type server struct {
	searchURL string
	client    *http.Client
	// pages is set where the server also reads pages (pages.go).
	pages *pages
}

func main() {
	listen := env("LISTEN", ":8765")
	s := &server{
		searchURL: env("SEARCH_URL", "http://127.0.0.1:8080/search"),
		client:    &http.Client{Timeout: 20 * time.Second},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("/mcp", s.mcp)
	if env("PAGES", "off") == "on" {
		s.pages = newPages()
		mux.HandleFunc("/search", s.appSearch)
		mux.HandleFunc("/pages", s.pages.load)
		log.Printf("search-bridge reads pages a search returned")
	}
	srv := &http.Server{Addr: listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("search-bridge listening on %s, asking %s", listen, s.searchURL)
	log.Fatal(srv.ListenAndServe())
}

func env(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}

func (s *server) mcp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "this server answers POST: one JSON-RPC request, answered in JSON", http.StatusMethodNotAllowed)
		return
	}
	var req request
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil || req.JSONRPC != "2.0" || req.Method == "" {
		write(w, response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "the body is no JSON-RPC 2.0 request"}})
		return
	}
	if len(req.ID) == 0 {
		// A notification: nothing to answer.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	res := response{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		res.Result = map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "search-bridge", "version": env("VERSION", "dev")},
		}
	case "ping":
		res.Result = map[string]any{}
	case "tools/list":
		res.Result = map[string]any{"tools": s.tools()}
	case "tools/call":
		// A call is made for a person, by the component that checks it. One
		// without a credential did not come that way.
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			res.Error = &rpcError{Code: -32001, Message: "a tool call carries the credential of the person it is made for"}
			break
		}
		res.Result, res.Error = s.call(r.Context(), req.Params)
	default:
		res.Error = &rpcError{Code: -32601, Message: "no method " + req.Method}
	}
	write(w, res)
}

// tools are the tools offered: the search, and where pages are read the
// reading of one, with the search saying so.
func (s *server) tools() []any {
	if s.pages == nil {
		return []any{tool}
	}
	search := map[string]any{}
	for k, v := range tool {
		search[k] = v
	}
	search["description"] = strings.Replace(tool["description"].(string),
		"It returns excerpts only; it does not open the pages.",
		"It returns excerpts only; read-page reads a page it returned.", 1)
	return []any{search, readPage}
}

func write(w http.ResponseWriter, res response) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

// call answers tools/call. A request that names another tool or is no call
// is a protocol error; a search that fails is the tool's own answer, marked
// as an error, so that the agent reads why.
func (s *server) call(ctx context.Context, params json.RawMessage) (any, *rpcError) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &rpcError{Code: -32602, Message: "params name a tool and its arguments"}
	}
	if p.Name == readTool && s.pages != nil {
		return s.pages.callRead(ctx, p.Arguments), nil
	}
	if p.Name != toolName {
		return nil, &rpcError{Code: -32602, Message: "no tool " + p.Name}
	}
	args, err := parse(p.Arguments)
	if err != nil {
		return failed(err.Error()), nil
	}
	hits, err := s.search(ctx, args)
	if err != nil {
		log.Printf("search failed: %v", err)
		return failed("The search could not be made: " + err.Error()), nil
	}
	if s.pages != nil {
		for _, h := range hits {
			s.pages.seen.add(h.URL)
		}
	}
	return map[string]any{
		"content":           []any{map[string]any{"type": "text", "text": text(args.Query, hits)}},
		"structuredContent": map[string]any{"query": args.Query, "results": hits},
	}, nil
}

func failed(why string) any {
	return map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": why}}}
}

// parse reads the arguments and holds them to the tool's schema: nobody
// before this server checks them.
func parse(raw json.RawMessage) (arguments, error) {
	var a arguments
	if len(raw) == 0 {
		return a, errors.New("query is required: what to search for")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return a, errors.New("the arguments are query, and optionally count, language and time_range")
	}
	a.Query = strings.TrimSpace(a.Query)
	switch {
	case a.Query == "":
		return a, errors.New("query is required: what to search for")
	case utf8.RuneCountInString(a.Query) > maxQuery:
		return a, fmt.Errorf("query is longer than %d characters", maxQuery)
	case a.Count != nil && (*a.Count < 1 || *a.Count > maxResults):
		return a, fmt.Errorf("count is between 1 and %d", maxResults)
	case a.Language != "" && !language(a.Language):
		return a, errors.New("language is a code such as en or de-CH")
	case a.TimeRange != "" && a.TimeRange != "day" && a.TimeRange != "month" && a.TimeRange != "year":
		return a, errors.New("time_range is day, month or year")
	}
	return a, nil
}

func language(v string) bool {
	lower := func(s string) bool { return len(s) == 2 && s[0] >= 'a' && s[0] <= 'z' && s[1] >= 'a' && s[1] <= 'z' }
	upper := func(s string) bool { return len(s) == 2 && s[0] >= 'A' && s[0] <= 'Z' && s[1] >= 'A' && s[1] <= 'Z' }
	lang, region, has := strings.Cut(v, "-")
	return lower(lang) && (!has || upper(region))
}

// search asks SearXNG and keeps what an agent reads: for each result its
// title, its address and a short excerpt. Results without an http(s)
// address are left out.
func (s *server) search(ctx context.Context, a arguments) ([]hit, error) {
	q := url.Values{"q": {a.Query}, "format": {"json"}}
	if a.Language != "" {
		q.Set("language", a.Language)
	}
	if a.TimeRange != "" {
		q.Set("time_range", a.TimeRange)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.searchURL+"?"+q.Encode(), nil)
	if err != nil {
		return nil, errors.New("the search service's address is not usable")
	}
	res, err := s.client.Do(req)
	if err != nil {
		return nil, errors.New("the search service did not answer")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the search service answered %d", res.StatusCode)
	}
	var body struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxAnswer)).Decode(&body); err != nil {
		return nil, errors.New("the search service's answer could not be read")
	}
	want := defaultHits
	if a.Count != nil {
		want = *a.Count
	}
	hits := []hit{}
	for _, r := range body.Results {
		if len(hits) == want {
			break
		}
		if u, err := url.Parse(r.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			continue
		}
		hits = append(hits, hit{Title: clip(r.Title, 200), URL: r.URL, Snippet: clip(r.Content, maxSnippet)})
	}
	return hits, nil
}

// clip is s on one line, at most n characters.
func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

func text(query string, hits []hit) string {
	if len(hits) == 0 {
		return fmt.Sprintf("No results for %q. The search engines may have refused the query; try other words.", query)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Results for %q:\n", query)
	for i, h := range hits {
		fmt.Fprintf(&b, "\n%d. %s\n   %s\n", i+1, h.Title, h.URL)
		if h.Snippet != "" {
			fmt.Fprintf(&b, "   %s\n", h.Snippet)
		}
	}
	return b.String()
}
