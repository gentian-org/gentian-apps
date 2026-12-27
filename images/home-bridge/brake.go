// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
)

// The brake. Where a kind goes both ways, what somebody removes in the home
// goes to the trash at the outside service. Many removals in one round are as
// likely a mistake (a folder emptied by accident, a client that lost its
// data) as a wish, so a round that would send many holds them back and asks
// the person first.
//
// A round counts, per person and kind, the deletions it would really send
// (after every rule that keeps a deletion from going out) and the pairs the
// mirror held when the round began. Where the deletions are more than
// BRAKE_MIN_ITEMS and more than BRAKE_PERCENT of the pairs, none of them is
// sent: the items stay removed in the home, untouched at the service, and
// paired, so the next round finds the same deletions again. Everything else
// of the round goes on. The round's report names how many are held and a
// token for exactly that set.
//
// The person answers through the liaison, with the token they saw:
//
//   - release: the deletions are sent, to the trash as always;
//   - restore: the items are brought back into the home from the service,
//     and nothing is taken away there.
//
// An answer whose token is not the one of this round's set is for another
// set (something was removed or came back since the person looked): the
// deletions stay held, and the report names the new token.
//
// Once the brake holds for a person and kind, the bridge keeps that it does
// (Store.Holding). While it does, every deletion of the kind is held,
// however few they are by then and however much the mirror grew: what was
// held is only ever sent on the person's word. The brake lets go after a
// release or a restore, and when a round that saw the whole kind finds no
// deletion left to send (the person undid them, or the service's side came
// back). What is held itself is not kept: the pairs and the home say it anew
// every round.

// Held is what a round reports of the deletions the brake holds back.
type Held struct {
	Count int `json:"count"`
	// Token names exactly this set of deletions: the same set gives the same
	// token every round, and another set gives another.
	Token string `json:"token"`
}

// HeldAnswer is the person's answer to deletions that were held back.
type HeldAnswer struct {
	Token  string // the token of the set the person saw
	Answer string // answerRelease or answerRestore
}

const (
	answerRelease = "release"
	answerRestore = "restore"
)

// What becomes of a round's deletions.
const (
	sendThem = iota
	holdThem
	restoreThem
)

// brake decides what becomes of the deletions a round would send for one
// kind. keys name them (one per deletion), pairs is how many pairs of the
// kind the mirror held when the round began, answer is what the person said
// to an earlier report, if anything, and whole says the round saw all of the
// kind (a calendar that could not be read may hide deletions). The token is
// the set's, where the brake holds.
func (e *Engine) brake(ctx context.Context, person string, kind Kind, keys []string, pairs int, answer HeldAnswer, whole bool) (int, string) {
	d := len(keys)
	holding, err := e.Store.Holding(ctx, person, kind)
	if err != nil {
		// Not known: taken for holding, which sends nothing unasked.
		e.Log.Warn("whether the brake holds was not read", "person", person, "kind", string(kind), "error", err.Error())
		holding = true
	}
	letGo := func() {
		if !holding {
			return
		}
		if err := e.Store.SetHolding(ctx, person, kind, false); err != nil {
			e.Log.Warn("the brake was not let go of", "person", person, "kind", string(kind), "error", err.Error())
		}
	}
	if e.BrakePercent <= 0 {
		letGo()
		return sendThem, ""
	}
	if d == 0 {
		if whole {
			letGo()
		}
		return sendThem, ""
	}
	if !holding && (d <= e.BrakeMinItems || d*100 <= e.BrakePercent*pairs) {
		return sendThem, ""
	}
	token := heldToken(person, kind, keys)
	if answer.Token == token {
		switch answer.Answer {
		case answerRelease:
			e.Log.Info("held deletions were released by the person", "person", person, "kind", string(kind), "count", d)
			letGo()
			return sendThem, token
		case answerRestore:
			e.Log.Info("held deletions are brought back on the person's word", "person", person, "kind", string(kind), "count", d)
			letGo()
			return restoreThem, token
		}
	}
	if !holding {
		e.Log.Info("many deletions in one round are held back", "person", person, "kind", string(kind), "count", d, "pairs", pairs)
		if err := e.Store.SetHolding(ctx, person, kind, true); err != nil {
			e.Log.Warn("that the brake holds was not kept", "person", person, "kind", string(kind), "error", err.Error())
		}
	}
	return holdThem, token
}

// heldToken is the token of a set of deletions: a hash over the person, the
// kind and the items' ids at the outside service, sorted. An entry's key is
// its collection and its id, since two calendars may hold an event of one
// id.
func heldToken(person string, kind Kind, keys []string) string {
	sorted := append([]string(nil), keys...)
	sort.Strings(sorted)
	h := sha256.New()
	for _, part := range append([]string{person, string(kind)}, sorted...) {
		// The length first, so that no two sets read as the same bytes.
		_, _ = fmt.Fprintf(h, "%d:%s\n", len(part), part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// heldDetail is what a person reads whose deletions are held back.
func heldDetail(n int) string {
	if n == 1 {
		return "1 deletion is held back: confirm it under Connections, or bring the item back."
	}
	return fmt.Sprintf("%d deletions are held back: confirm them under Connections, or bring the items back.", n)
}
