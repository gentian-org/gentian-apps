// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// The liaison keeps each person's sign-in at the outside service. The bridge
// asks it for the credential of the moment, and tells it after each round
// how the round went, which is what the person sees.

// ErrNotConnected is the liaison's answer for a person whose sign-in at the
// outside service is not there (anymore).
var ErrNotConnected = errors.New("the person is not connected to the outside service")

// Liaison is the bridge's connection at the liaison.
type Liaison struct {
	URL        string // LIAISON_URL
	Key        string // RIGHTS_CHECK_KEY
	Connection string // CONNECTION
	Client     *http.Client
}

// Credential is a person's access to the outside service for now.
type Credential struct {
	Token   string
	Expires time.Time // zero where the liaison names no end
	Scopes  []string
	// Both are the kinds the workspace set to go both ways: what changes
	// in the home is written back to the outside service too.
	Both []Kind
	// Held is what the person answered to deletions a round held back, by
	// kind (brake.go).
	Held map[Kind]HeldAnswer
}

// both reports whether the workspace set a kind to go both ways.
func (c Credential) both(kind Kind) bool {
	for _, k := range c.Both {
		if k == kind {
			return true
		}
	}
	return false
}

// KindReport is how one kind went for one person in one round.
type KindReport struct {
	Name   string `json:"name"`
	At     int64  `json:"at"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
	Items  int    `json:"items"`
	// Held is set where the round held deletions back: how many, and the
	// token the person's answer names them by.
	Held *Held `json:"held,omitempty"`
}

func (l *Liaison) post(ctx context.Context, path string, body any) (*http.Response, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(l.URL, "/")+path, bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+l.Key)
	req.Header.Set("Content-Type", "application/json")
	client := l.Client
	if client == nil {
		client = http.DefaultClient
	}
	return client.Do(req)
}

// Credential asks for the person's credential.
func (l *Liaison) Credential(ctx context.Context, person string) (Credential, error) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	resp, err := l.post(ctx, "/api/v1/internal/credential", map[string]string{"person": person, "connection": l.Connection})
	if err != nil {
		return Credential{}, fmt.Errorf("the liaison could not be asked: %w", err)
	}
	defer drain(resp)
	if resp.StatusCode == http.StatusConflict {
		return Credential{}, ErrNotConnected
	}
	if resp.StatusCode != http.StatusOK {
		return Credential{}, fmt.Errorf("the liaison answered %d", resp.StatusCode)
	}
	var answer struct {
		Credential string   `json:"credential"`
		ExpiresAt  int64    `json:"expires_at"`
		Scopes     []string `json:"scopes"`
		Both       []string `json:"both"`
		Held       map[string]struct {
			Token  string `json:"token"`
			Answer string `json:"answer"`
		} `json:"held"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&answer); err != nil || answer.Credential == "" {
		return Credential{}, errors.New("the liaison answered with no credential")
	}
	c := Credential{Token: answer.Credential}
	if answer.ExpiresAt > 0 {
		c.Expires = time.Unix(answer.ExpiresAt, 0)
	}
	// One scope a value, or several in one separated by spaces as a sign-in
	// answers them: both are taken.
	for _, s := range answer.Scopes {
		c.Scopes = append(c.Scopes, strings.Fields(s)...)
	}
	for _, k := range answer.Both {
		switch kind := Kind(strings.ToLower(strings.TrimSpace(k))); kind {
		case Files, Calendars, Contacts:
			c.Both = append(c.Both, kind)
		}
	}
	// An answer that names no token, or is neither of the two, is none.
	for k, a := range answer.Held {
		kind := Kind(strings.ToLower(strings.TrimSpace(k)))
		if kind != Files && kind != Calendars && kind != Contacts {
			continue
		}
		if a.Token == "" || (a.Answer != answerRelease && a.Answer != answerRestore) {
			continue
		}
		if c.Held == nil {
			c.Held = map[Kind]HeldAnswer{}
		}
		c.Held[kind] = HeldAnswer{Token: a.Token, Answer: a.Answer}
	}
	return c, nil
}

// Report tells the liaison how the person's round went.
func (l *Liaison) Report(ctx context.Context, person string, kinds []KindReport) error {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	resp, err := l.post(ctx, "/api/v1/internal/report", map[string]any{
		"person": person, "connection": l.Connection, "kinds": kinds,
	})
	if err != nil {
		return err
	}
	defer drain(resp)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("the liaison answered %d", resp.StatusCode)
	}
	return nil
}
