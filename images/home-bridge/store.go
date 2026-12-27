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
	"sort"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Pair is an item at the outside service and the home's copy it is kept
// equal to, as both were when they last agreed: which is what tells a change
// from a deletion, and a copy somebody changed in the home from one nobody
// touched.
type Pair struct {
	Person string
	Kind   Kind
	// Collection is the home's collection the copy is in: a calendar's or an
	// address book's name; empty for files.
	Collection string
	ID         string // the item's id at the outside service
	Stamp      string // the item's version there when they last agreed
	// Href is where the copy is: for a file its path under the person's
	// files, for an entry its name in the collection.
	Href string
	ETag string // the copy's version when they last agreed
	// What a file's path is made of, kept so that the path of an item whose
	// folder is not in a round's changes is known: the folder it is in at
	// the outside service ("" is the top), its name there, and whether it is
	// a folder itself.
	// For an entry the home made, Name is the UID it has there, which it
	// keeps when the outside service's version is written over it.
	Parent string
	Name   string
	Folder bool
	// OneWay marks an item that is never written back to the outside
	// service: a document converted on the way, an event with attendees.
	OneWay bool
}

// Store keeps the pairs, per person the place the outside service was last
// read up to (a cursor per kind and scope), and per person and kind whether
// the brake is holding deletions back (brake.go).
type Store interface {
	Pairs(ctx context.Context, person string, kind Kind) ([]Pair, error)
	Save(ctx context.Context, p Pair) error
	Remove(ctx context.Context, p Pair) error
	Cursor(ctx context.Context, person string, kind Kind, scope string) (string, error)
	// SetCursor keeps a cursor; an empty one is forgotten.
	SetCursor(ctx context.Context, person string, kind Kind, scope, cursor string) error
	// Holding reports whether the brake is holding a person's deletions of a
	// kind back.
	Holding(ctx context.Context, person string, kind Kind) (bool, error)
	// SetHolding keeps that the brake is holding, or that it is not anymore.
	SetHolding(ctx context.Context, person string, kind Kind, holding bool) error
	// Forget drops everything kept about a person.
	Forget(ctx context.Context, person string) error
}

// Memory is a Store in the process, for tests.
type Memory struct {
	mu      sync.Mutex
	pairs   map[[4]string]Pair
	cursors map[[3]string]string
	holding map[[2]string]bool
}

func memKey(p Pair) [4]string { return [4]string{p.Person, string(p.Kind), p.Collection, p.ID} }

func (m *Memory) Pairs(_ context.Context, person string, kind Kind) ([]Pair, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Pair
	for _, p := range m.pairs {
		if p.Person == person && p.Kind == kind {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Collection != out[j].Collection {
			return out[i].Collection < out[j].Collection
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (m *Memory) Save(_ context.Context, p Pair) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pairs == nil {
		m.pairs = map[[4]string]Pair{}
	}
	m.pairs[memKey(p)] = p
	return nil
}

func (m *Memory) Remove(_ context.Context, p Pair) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.pairs, memKey(p))
	return nil
}

func (m *Memory) Cursor(_ context.Context, person string, kind Kind, scope string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cursors[[3]string{person, string(kind), scope}], nil
}

func (m *Memory) SetCursor(_ context.Context, person string, kind Kind, scope, cursor string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cursors == nil {
		m.cursors = map[[3]string]string{}
	}
	if cursor == "" {
		delete(m.cursors, [3]string{person, string(kind), scope})
		return nil
	}
	m.cursors[[3]string{person, string(kind), scope}] = cursor
	return nil
}

func (m *Memory) Holding(_ context.Context, person string, kind Kind) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.holding[[2]string{person, string(kind)}], nil
}

func (m *Memory) SetHolding(_ context.Context, person string, kind Kind, holding bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !holding {
		delete(m.holding, [2]string{person, string(kind)})
		return nil
	}
	if m.holding == nil {
		m.holding = map[[2]string]bool{}
	}
	m.holding[[2]string{person, string(kind)}] = true
	return nil
}

func (m *Memory) Forget(_ context.Context, person string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.holding {
		if k[0] == person {
			delete(m.holding, k)
		}
	}
	for k := range m.pairs {
		if k[0] == person {
			delete(m.pairs, k)
		}
	}
	for k := range m.cursors {
		if k[0] == person {
			delete(m.cursors, k)
		}
	}
	return nil
}

// Postgres is the Store in the service's database. Every row names the
// driver, so that two bridges given one database keep apart.
type Postgres struct {
	Pool   *pgxpool.Pool
	Driver string
}

const schema = `
CREATE TABLE IF NOT EXISTS home_bridge_pairs (
	driver     text NOT NULL,
	person     text NOT NULL,
	kind       text NOT NULL,
	collection text NOT NULL,
	item_id    text NOT NULL,
	stamp      text NOT NULL,
	href       text NOT NULL,
	etag       text NOT NULL,
	parent     text NOT NULL,
	name       text NOT NULL,
	folder     boolean NOT NULL,
	PRIMARY KEY (driver, person, kind, collection, item_id)
);
ALTER TABLE home_bridge_pairs ADD COLUMN IF NOT EXISTS one_way boolean NOT NULL DEFAULT false;
CREATE TABLE IF NOT EXISTS home_bridge_cursors (
	driver text NOT NULL,
	person text NOT NULL,
	kind   text NOT NULL,
	scope  text NOT NULL,
	token  text NOT NULL,
	PRIMARY KEY (driver, person, kind, scope)
);
CREATE TABLE IF NOT EXISTS home_bridge_holding (
	driver text NOT NULL,
	person text NOT NULL,
	kind   text NOT NULL,
	PRIMARY KEY (driver, person, kind)
)`

// OpenPostgres connects and makes the tables where they are not there.
func OpenPostgres(ctx context.Context, dsn, driver string) (*Postgres, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, err
	}
	if _, err := pool.Exec(ctx, schema); err != nil {
		pool.Close()
		return nil, err
	}
	return &Postgres{Pool: pool, Driver: driver}, nil
}

func (s *Postgres) Pairs(ctx context.Context, person string, kind Kind) ([]Pair, error) {
	rows, err := s.Pool.Query(ctx, `SELECT collection, item_id, stamp, href, etag, parent, name, folder, one_way
		FROM home_bridge_pairs WHERE driver = $1 AND person = $2 AND kind = $3
		ORDER BY collection, item_id`, s.Driver, person, string(kind))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Pair
	for rows.Next() {
		p := Pair{Person: person, Kind: kind}
		if err := rows.Scan(&p.Collection, &p.ID, &p.Stamp, &p.Href, &p.ETag, &p.Parent, &p.Name, &p.Folder, &p.OneWay); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Postgres) Save(ctx context.Context, p Pair) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO home_bridge_pairs
		(driver, person, kind, collection, item_id, stamp, href, etag, parent, name, folder, one_way)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (driver, person, kind, collection, item_id) DO UPDATE
		SET stamp = $6, href = $7, etag = $8, parent = $9, name = $10, folder = $11, one_way = $12`,
		s.Driver, p.Person, string(p.Kind), p.Collection, p.ID, p.Stamp, p.Href, p.ETag, p.Parent, p.Name, p.Folder, p.OneWay)
	return err
}

func (s *Postgres) Remove(ctx context.Context, p Pair) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM home_bridge_pairs
		WHERE driver = $1 AND person = $2 AND kind = $3 AND collection = $4 AND item_id = $5`,
		s.Driver, p.Person, string(p.Kind), p.Collection, p.ID)
	return err
}

func (s *Postgres) Cursor(ctx context.Context, person string, kind Kind, scope string) (string, error) {
	var cursor string
	err := s.Pool.QueryRow(ctx, `SELECT token FROM home_bridge_cursors
		WHERE driver = $1 AND person = $2 AND kind = $3 AND scope = $4`,
		s.Driver, person, string(kind), scope).Scan(&cursor)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	return cursor, err
}

func (s *Postgres) SetCursor(ctx context.Context, person string, kind Kind, scope, cursor string) error {
	if cursor == "" {
		_, err := s.Pool.Exec(ctx, `DELETE FROM home_bridge_cursors
			WHERE driver = $1 AND person = $2 AND kind = $3 AND scope = $4`,
			s.Driver, person, string(kind), scope)
		return err
	}
	_, err := s.Pool.Exec(ctx, `INSERT INTO home_bridge_cursors (driver, person, kind, scope, token)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (driver, person, kind, scope) DO UPDATE SET token = $5`,
		s.Driver, person, string(kind), scope, cursor)
	return err
}

func (s *Postgres) Holding(ctx context.Context, person string, kind Kind) (bool, error) {
	var holding bool
	err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM home_bridge_holding
		WHERE driver = $1 AND person = $2 AND kind = $3)`, s.Driver, person, string(kind)).Scan(&holding)
	return holding, err
}

func (s *Postgres) SetHolding(ctx context.Context, person string, kind Kind, holding bool) error {
	if !holding {
		_, err := s.Pool.Exec(ctx, `DELETE FROM home_bridge_holding
			WHERE driver = $1 AND person = $2 AND kind = $3`, s.Driver, person, string(kind))
		return err
	}
	_, err := s.Pool.Exec(ctx, `INSERT INTO home_bridge_holding (driver, person, kind)
		VALUES ($1, $2, $3) ON CONFLICT (driver, person, kind) DO NOTHING`, s.Driver, person, string(kind))
	return err
}

func (s *Postgres) Forget(ctx context.Context, person string) error {
	if _, err := s.Pool.Exec(ctx, `DELETE FROM home_bridge_holding WHERE driver = $1 AND person = $2`, s.Driver, person); err != nil {
		return err
	}
	if _, err := s.Pool.Exec(ctx, `DELETE FROM home_bridge_pairs WHERE driver = $1 AND person = $2`, s.Driver, person); err != nil {
		return err
	}
	_, err := s.Pool.Exec(ctx, `DELETE FROM home_bridge_cursors WHERE driver = $1 AND person = $2`, s.Driver, person)
	return err
}
