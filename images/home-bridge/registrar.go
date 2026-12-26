/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Registrar asks the registrar who is linked to the bridge: the people it
// acts for. It presents the key the operator gave the component, which opens
// the links to this component in its own tenant and nothing else.
type Registrar struct {
	URL     string // REGISTRAR_URL
	Key     string // RIGHTS_CHECK_KEY
	Tenant  string
	Profile string
	Client  *http.Client
}

func (r *Registrar) people() string {
	return strings.TrimSuffix(r.URL, "/") + "/v1/tenants/" + url.PathEscape(r.Tenant) +
		"/vouching/" + url.PathEscape(r.Profile) + "/people"
}

func (r *Registrar) do(ctx context.Context, method, target string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+r.Key)
	client := r.Client
	if client == nil {
		client = http.DefaultClient
	}
	return client.Do(req)
}

// People are the ids of the people linked to the bridge.
func (r *Registrar) People(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	resp, err := r.do(ctx, http.MethodGet, r.people())
	if err != nil {
		return nil, err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the registrar answered %d", resp.StatusCode)
	}
	var answer struct {
		People []string `json:"people"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDocument)).Decode(&answer); err != nil {
		return nil, err
	}
	return answer.People, nil
}

// Unlink ends the link of a person to the bridge. One already ended is
// ended.
func (r *Registrar) Unlink(ctx context.Context, person string) error {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	resp, err := r.do(ctx, http.MethodDelete, r.people()+"/"+url.PathEscape(person))
	if err != nil {
		return err
	}
	defer drain(resp)
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK, http.StatusNotFound:
		return nil
	}
	return fmt.Errorf("the registrar answered %d", resp.StatusCode)
}
