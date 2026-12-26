// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// The engine goes round: for every person linked to the bridge it asks the
// liaison for their credential at the outside service, brings each kind that
// is on and granted into the home, and tells the liaison how it went. It
// works one way, from the outside service into the home: the home's copies
// are a mirror, and what somebody changes in the mirror is set aside or left
// alone, never taken back out.

// Engine is the bridge at work.
type Engine struct {
	Driver Driver
	// Homes are the tenant's homes by kind; one that is not on is left out.
	Homes        map[Kind]Home
	FilesFolder  string
	MaxFileBytes int64

	Registrar interface {
		People(ctx context.Context) ([]string, error)
		Unlink(ctx context.Context, person string) error
	}
	Liaison interface {
		Credential(ctx context.Context, person string) (Credential, error)
		Report(ctx context.Context, person string, kinds []KindReport) error
	}
	Tokens interface {
		For(ctx context.Context, person, scope string) (string, error)
	}
	Store Store
	// Client speaks to the home; it follows no redirect.
	Client *http.Client
	Log    *slog.Logger
	Now    func() time.Time
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// noHomeDetail is what a person reads whose account at the home is not
// there yet.
const noHomeDetail = "Sign in to the workspace's files once, then the next round brings your data."

// result is how one kind went for one person.
type result struct {
	items       int // copies kept in step
	tooLarge    int // files over the limit, left out
	unavailable int // files the outside service does not give out
	failed      int // items that were not brought this round
}

// access is a person's credential at the outside service, asked for again
// when it is about to run out: a round with large files outlasts one.
type access struct {
	e      *Engine
	person string
	cred   Credential
}

func (a *access) token(ctx context.Context) (string, error) {
	if !a.cred.Expires.IsZero() && a.e.now().Add(2*time.Minute).After(a.cred.Expires) {
		cred, err := a.e.Liaison.Credential(ctx, a.person)
		if err != nil {
			return "", err
		}
		a.cred = cred
	}
	return a.cred.Token, nil
}

// Round brings everybody's things once. One person's failure never stops
// the others; the error is one that stopped the round before it began.
func (e *Engine) Round(ctx context.Context) error {
	on := false
	for _, kind := range kinds {
		on = on || e.Homes[kind].on()
	}
	if !on {
		return nil
	}
	people, err := e.Registrar.People(ctx)
	if err != nil {
		return fmt.Errorf("ask who is linked: %w", err)
	}
	for _, person := range people {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		e.person(ctx, person)
	}
	return nil
}

// person brings one person's things.
func (e *Engine) person(ctx context.Context, person string) {
	cred, err := e.Liaison.Credential(ctx, person)
	if errors.Is(err, ErrNotConnected) {
		// The sign-in is gone. The link goes with it, and what was kept
		// about the person; what is in their home stays theirs.
		e.Log.Info("the person is not connected anymore; their link is ended", "person", person)
		if err := e.Registrar.Unlink(ctx, person); err != nil {
			e.Log.Warn("the link was not ended", "person", person, "error", err.Error())
		}
		if err := e.Store.Forget(ctx, person); err != nil {
			e.Log.Warn("what was kept about the person was not dropped", "person", person, "error", err.Error())
		}
		return
	}
	if err != nil {
		e.Log.Warn("no credential", "person", person, "error", err.Error())
		return
	}
	acc := &access{e: e, person: person, cred: cred}
	var reports []KindReport
	for _, kind := range kinds {
		home := e.Homes[kind]
		if !home.on() || ctx.Err() != nil {
			continue
		}
		report := KindReport{Name: string(kind)}
		if !e.Driver.Granted(kind, cred.Scopes) {
			report.Detail = fmt.Sprintf("Sign in to %s again and allow access to your %s.", e.Driver.Label(), kind)
		} else {
			dav := &DAV{
				Root:   home.URL,
				Client: e.Client,
				Token: func(ctx context.Context) (string, error) {
					return e.Tokens.For(ctx, person, home.Scope)
				},
			}
			var res *result
			switch kind {
			case Files:
				res, err = e.syncFiles(ctx, person, acc, dav)
			case Calendars:
				res, err = e.syncCalendars(ctx, person, acc, dav)
			case Contacts:
				res, err = e.syncContacts(ctx, person, acc, dav)
			}
			if res != nil {
				report.Items = res.items
			}
			report.OK, report.Detail = e.verdict(kind, res, err)
			if err != nil {
				e.Log.Warn("a kind was not brought", "person", person, "kind", string(kind), "error", err.Error())
			}
		}
		report.At = e.now().Unix()
		reports = append(reports, report)
	}
	if len(reports) == 0 {
		return
	}
	if err := e.Liaison.Report(ctx, person, reports); err != nil {
		e.Log.Warn("the round was not reported", "person", person, "error", err.Error())
	}
}

// verdict is whether a kind went well, and one short sentence for the
// person where there is something to say.
func (e *Engine) verdict(kind Kind, res *result, err error) (bool, string) {
	switch {
	case errors.Is(err, ErrNoHome):
		return false, noHomeDetail
	case errors.Is(err, ErrRefused):
		return false, fmt.Sprintf("The workspace gave no access to your %s.", kind)
	case statusOf(err) == http.StatusUnauthorized || statusOf(err) == http.StatusForbidden:
		return false, fmt.Sprintf("%s refused access to your %s; sign in to it again.", e.Driver.Label(), kind)
	case err != nil || res == nil:
		return false, "This round did not finish; the next one tries again."
	case res.failed > 0:
		return false, fmt.Sprintf("%s not brought over this round; the next one tries again.", count(res.failed, itemWord(kind), "was", "were"))
	}
	var notes []string
	if res.tooLarge > 0 {
		notes = append(notes, fmt.Sprintf("%s larger than the limit and left out.", count(res.tooLarge, "file", "is", "are")))
	}
	if res.unavailable > 0 {
		notes = append(notes, fmt.Sprintf("%s not given out by %s.", count(res.unavailable, "file", "is", "are"), e.Driver.Label()))
	}
	return true, strings.Join(notes, " ")
}

func itemWord(kind Kind) string {
	switch kind {
	case Calendars:
		return "event"
	case Contacts:
		return "contact"
	}
	return "file"
}

// count is "1 file was" or "3 files were".
func count(n int, word, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s %s", word, one)
	}
	return fmt.Sprintf("%d %ss %s", n, word, many)
}
