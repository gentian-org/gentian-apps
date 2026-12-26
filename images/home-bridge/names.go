// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"net/url"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxName is the longest a name at the home is, in bytes: under what file
// systems take, with room for what the bridge may add to one.
const maxName = 200

// safeName makes a name of the outside service one the home takes, always
// the same way: separators and control characters become underscores, spaces
// at either end and dots at the end go, a leading dot becomes an underscore
// (the home hides such files), and a name that is nothing after that, or one
// of the two that mean a folder, is an underscore. The result is one path
// segment and never leads out of its folder.
func safeName(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r == '/' || r == '\\' || r == utf8.RuneError || unicode.IsControl(r) || r == '\u2028' || r == '\u2029':
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	s := strings.TrimSpace(b.String())
	s = strings.TrimRight(s, ". \t")
	if strings.HasPrefix(s, ".") {
		s = "_" + strings.TrimLeft(s, ".")
	}
	s = strings.TrimSpace(s)
	// What the home keeps for uploads under way.
	if ext := strings.ToLower(path.Ext(s)); ext == ".part" || ext == ".filepart" {
		s += "_"
	}
	if len(s) > maxName {
		stem, ext := splitExt(s)
		if len(ext) > 20 {
			stem, ext = s, ""
		}
		stem = stem[:maxName-len(ext)]
		for !utf8.ValidString(stem) {
			stem = stem[:len(stem)-1]
		}
		s = strings.TrimRight(stem, " ") + ext
	}
	if s == "" || s == "." || s == ".." {
		return "_"
	}
	return s
}

// splitExt parts a name into what comes before its extension and the
// extension with its dot. A name that is all extension has none.
func splitExt(name string) (string, string) {
	ext := path.Ext(name)
	if ext == name || ext == "." {
		return name, ""
	}
	return strings.TrimSuffix(name, ext), ext
}

// withSuffix adds to a name before its extension.
func withSuffix(name, suffix string) string {
	stem, ext := splitExt(name)
	return stem + suffix + ext
}

// safeFolder makes the installation's folder for the files a path of safe
// names; "" where nothing is left of it.
func safeFolder(folder string) string {
	var parts []string
	for _, part := range strings.Split(folder, "/") {
		if strings.TrimSpace(part) == "" {
			continue
		}
		parts = append(parts, safeName(part))
	}
	return strings.Join(parts, "/")
}

// fileURL is the address of a path under the person's files. Every segment
// is escaped, so nothing in a name is read as part of the address.
func fileURL(root, rel string) string {
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return root + strings.Join(parts, "/")
}

// under reports whether a path is inside a folder (and not the folder
// itself).
func under(p, folder string) bool {
	return strings.HasPrefix(p, folder+"/")
}
