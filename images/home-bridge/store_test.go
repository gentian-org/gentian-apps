// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"os"
	"reflect"
	"testing"
)

// stores are the Stores under test: the one in memory always, the one in
// Postgres where TEST_DATABASE_URL names a database to try it in.
func stores(t *testing.T) map[string]Store {
	t.Helper()
	out := map[string]Store{"memory": &Memory{}}
	if dsn := os.Getenv("TEST_DATABASE_URL"); dsn != "" {
		pg, err := OpenPostgres(context.Background(), dsn, "microsoft")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pg.Pool.Close)
		// Made twice: the tables are only made where they are not there.
		again, err := OpenPostgres(context.Background(), dsn, "google")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(again.Pool.Close)
		for _, s := range []*Postgres{pg, again} {
			if err := s.Forget(context.Background(), "ada"); err != nil {
				t.Fatal(err)
			}
			if err := s.Forget(context.Background(), "bob"); err != nil {
				t.Fatal(err)
			}
		}
		out["postgres"] = pg
		// Another bridge in the same database sees nothing of this one's.
		t.Cleanup(func() {
			if pairs, err := again.Pairs(context.Background(), "bob", Files); err != nil || len(pairs) != 0 {
				t.Errorf("another driver's rows were seen: %v %v", pairs, err)
			}
		})
	}
	return out
}

func TestStore(t *testing.T) {
	ctx := context.Background()
	for name, s := range stores(t) {
		t.Run(name, func(t *testing.T) {
			file := Pair{Person: "ada", Kind: Files, ID: "f1", Stamp: "s1", Href: "OneDrive/a.txt", ETag: "e1", Parent: "d1", Name: "a.txt"}
			dir := Pair{Person: "ada", Kind: Files, ID: "d1", Href: "OneDrive/Work", Name: "Work", Folder: true}
			event := Pair{Person: "ada", Kind: Calendars, Collection: "m365-abc", ID: "f1", Stamp: "1", Href: "x.ics", ETag: "e"}
			other := Pair{Person: "bob", Kind: Files, ID: "f1", Href: "OneDrive/b.txt"}
			for _, p := range []Pair{file, dir, event, other} {
				if err := s.Save(ctx, p); err != nil {
					t.Fatal(err)
				}
			}
			file.Stamp, file.Href = "s2", "OneDrive/Work/a.txt"
			if err := s.Save(ctx, file); err != nil {
				t.Fatal(err)
			}
			got, err := s.Pairs(ctx, "ada", Files)
			if err != nil || !reflect.DeepEqual(got, []Pair{dir, file}) {
				t.Fatalf("pairs %+v %v", got, err)
			}
			if got, _ := s.Pairs(ctx, "ada", Calendars); !reflect.DeepEqual(got, []Pair{event}) {
				t.Fatalf("calendar pairs %+v", got)
			}
			if err := s.Remove(ctx, dir); err != nil {
				t.Fatal(err)
			}
			if got, _ := s.Pairs(ctx, "ada", Files); len(got) != 1 {
				t.Fatalf("after a removal %+v", got)
			}

			if c, err := s.Cursor(ctx, "ada", Files, ""); err != nil || c != "" {
				t.Fatalf("a cursor never kept: %q %v", c, err)
			}
			for _, c := range []string{"one", "two"} {
				if err := s.SetCursor(ctx, "ada", Files, "", c); err != nil {
					t.Fatal(err)
				}
			}
			_ = s.SetCursor(ctx, "ada", Calendars, "m365-abc", "sync")
			_ = s.SetCursor(ctx, "bob", Files, "", "bobs")
			if c, _ := s.Cursor(ctx, "ada", Files, ""); c != "two" {
				t.Fatalf("cursor %q", c)
			}
			if err := s.SetCursor(ctx, "ada", Calendars, "m365-abc", ""); err != nil {
				t.Fatal(err)
			}
			if c, _ := s.Cursor(ctx, "ada", Calendars, "m365-abc"); c != "" {
				t.Fatalf("an emptied cursor: %q", c)
			}

			// Whether the brake holds, per person and kind; set twice is set.
			if on, err := s.Holding(ctx, "ada", Files); err != nil || on {
				t.Fatalf("holding never kept: %v %v", on, err)
			}
			for _, set := range []struct {
				person string
				kind   Kind
			}{{"ada", Files}, {"ada", Files}, {"ada", Contacts}, {"bob", Files}} {
				if err := s.SetHolding(ctx, set.person, set.kind, true); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.SetHolding(ctx, "ada", Contacts, false); err != nil {
				t.Fatal(err)
			}
			heldFiles, _ := s.Holding(ctx, "ada", Files)
			heldContacts, _ := s.Holding(ctx, "ada", Contacts)
			heldEvents, _ := s.Holding(ctx, "ada", Calendars)
			if !heldFiles || heldContacts || heldEvents {
				t.Fatalf("holding: files %v contacts %v calendars %v", heldFiles, heldContacts, heldEvents)
			}

			if err := s.Forget(ctx, "ada"); err != nil {
				t.Fatal(err)
			}
			if on, _ := s.Holding(ctx, "ada", Files); on {
				t.Fatal("after forgetting, the brake still holds")
			}
			if on, _ := s.Holding(ctx, "bob", Files); !on {
				t.Fatal("somebody else's brake was let go of")
			}
			_ = s.SetHolding(ctx, "bob", Files, false)
			files, _ := s.Pairs(ctx, "ada", Files)
			events, _ := s.Pairs(ctx, "ada", Calendars)
			cursor, _ := s.Cursor(ctx, "ada", Files, "")
			if len(files)+len(events) != 0 || cursor != "" {
				t.Fatalf("after forgetting: %v %v %q", files, events, cursor)
			}
			bobs, _ := s.Pairs(ctx, "bob", Files)
			bobCursor, _ := s.Cursor(ctx, "bob", Files, "")
			if len(bobs) != 1 || bobCursor != "bobs" {
				t.Fatalf("somebody else was forgotten too: %v %q", bobs, bobCursor)
			}
		})
	}
}
