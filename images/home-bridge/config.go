// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Kind is one of the three things the bridge keeps in step.
type Kind string

const (
	Files     Kind = "files"
	Calendars Kind = "calendars"
	Contacts  Kind = "contacts"
)

// kinds is the order a round takes them in.
var kinds = []Kind{Files, Calendars, Contacts}

// Home is the tenant's home for one kind: its DAV address inside the tenant
// and the realm scope a person's token for it is asked with.
type Home struct {
	URL   string
	Scope string
}

// on reports whether the way to this home is approved: a kind whose address
// or scope is empty is switched off.
func (h Home) on() bool { return h.URL != "" && h.Scope != "" }

// Config is what the platform tells the service through its environment.
type Config struct {
	Driver     string
	Tenant     string
	Profile    string
	Connection string
	Homes      map[Kind]Home

	VouchingDir  string
	RegistrarURL string
	Key          string // RIGHTS_CHECK_KEY: opens the registrar and the liaison
	LiaisonURL   string
	DatabaseURL  string

	Interval     time.Duration
	Listen       string
	FilesFolder  string
	MaxFileBytes int64

	// The brake on many deletions in one round (brake.go): it takes hold
	// where a round would send more than BrakeMinItems deletions of a kind
	// and more than BrakePercent of the pairs of that kind. 0 percent
	// switches it off.
	BrakePercent  int
	BrakeMinItems int
}

const (
	defaultMaxFileBytes  = int64(2) << 30
	defaultBrakePercent  = 25
	defaultBrakeMinItems = 10
)

// readConfig reads the environment. What the service cannot run without is
// an error; a kind without a home is not.
func readConfig(getenv func(string) string) (Config, error) {
	var missing []string
	need := func(name string) string {
		v := strings.TrimSpace(getenv(name))
		if v == "" {
			missing = append(missing, name)
		}
		return v
	}
	c := Config{
		Driver:       need("DRIVER"),
		Tenant:       need("TENANT_ID"),
		Profile:      need("PROFILE"),
		Connection:   need("CONNECTION"),
		RegistrarURL: need("REGISTRAR_URL"),
		Key:          need("RIGHTS_CHECK_KEY"),
		DatabaseURL:  need("DATABASE_URL"),
		VouchingDir:  getenv("VOUCHING_DIR"),
		LiaisonURL:   getenv("LIAISON_URL"),
		Listen:       getenv("LISTEN"),
		FilesFolder:  strings.TrimSpace(getenv("FILES_FOLDER")),
		Interval:     15 * time.Minute,
		MaxFileBytes: defaultMaxFileBytes,
		Homes: map[Kind]Home{
			Files:     {URL: strings.TrimSpace(getenv("HOME_FILES_URL")), Scope: strings.TrimSpace(getenv("HOME_FILES_SCOPE"))},
			Calendars: {URL: strings.TrimSpace(getenv("HOME_CALENDARS_URL")), Scope: strings.TrimSpace(getenv("HOME_CALENDARS_SCOPE"))},
			Contacts:  {URL: strings.TrimSpace(getenv("HOME_CONTACTS_URL")), Scope: strings.TrimSpace(getenv("HOME_CONTACTS_SCOPE"))},
		},
	}
	c.BrakePercent, c.BrakeMinItems = defaultBrakePercent, defaultBrakeMinItems
	if len(missing) > 0 {
		return Config{}, errors.New(strings.Join(missing, ", ") + " not set")
	}
	if c.Driver != "microsoft" && c.Driver != "google" {
		return Config{}, fmt.Errorf("DRIVER is %q; it is microsoft or google", c.Driver)
	}
	if c.VouchingDir == "" {
		c.VouchingDir = "/var/run/gentian/vouching"
	}
	if c.LiaisonURL == "" {
		c.LiaisonURL = "http://liaison:8000"
	}
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if v := getenv("INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Minute {
			return Config{}, errors.New("INTERVAL is a duration of at least 1m")
		}
		c.Interval = d
	}
	if v := getenv("MAX_FILE_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return Config{}, errors.New("MAX_FILE_BYTES is a number of bytes above zero")
		}
		c.MaxFileBytes = n
	}
	if v := strings.TrimSpace(getenv("BRAKE_PERCENT")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 100 {
			return Config{}, errors.New("BRAKE_PERCENT is a number from 0 to 100; 0 switches the brake off")
		}
		c.BrakePercent = n
	}
	if v := strings.TrimSpace(getenv("BRAKE_MIN_ITEMS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return Config{}, errors.New("BRAKE_MIN_ITEMS is a number of items, zero or more")
		}
		c.BrakeMinItems = n
	}
	// The database's address as the platform writes it for Python services
	// names a driver, which pgx does not know.
	for _, prefix := range []string{"postgresql+psycopg://", "postgresql+psycopg2://"} {
		if strings.HasPrefix(c.DatabaseURL, prefix) {
			c.DatabaseURL = "postgresql://" + strings.TrimPrefix(c.DatabaseURL, prefix)
		}
	}
	return c, nil
}
