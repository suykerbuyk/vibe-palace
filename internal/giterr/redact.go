// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package giterr

import (
	"regexp"
	"strings"
)

// Redaction of git remote URLs, for text that is printed, marshalled or logged.
// It never applies to a value git or vp goes on to USE (a URL to fetch, push,
// hash or compare): those stay raw.

// RedactRemoteURL returns a form of a git remote URL that is safe to print: any
// userinfo other than the plain user "git" becomes "***", and a scheme URL's
// query and fragment are dropped. A scheme URL with a '?' or '#' before the
// last '@' of its authority is ambiguous (a query holding '@', or a password
// holding '?' or '#'), so only its scheme is kept. The scp-style form is
// redacted by redactSCPURL. An '@' before "://" makes it that form. Where an
// '@' past the first '/' may be the end of a password holding a '/', nothing
// after the scheme is kept.
func RedactRemoteURL(u string) string {
	i := strings.Index(u, "://")
	if i < 0 || strings.Contains(u[:i], "@") {
		return redactSCPURL(u)
	}
	scheme, rest := u[:i+3], u[i+3:]
	authEnd := len(rest)
	if j := strings.Index(rest, "/"); j >= 0 {
		authEnd = j
	}
	// Either reading of an ambiguous authority would print part of a secret
	// under the other one.
	if q := strings.IndexAny(rest[:authEnd], "?#"); q >= 0 && q < strings.LastIndex(rest[:authEnd], "@") {
		return scheme + "***"
	}
	authority := rest[:authEnd]
	// "/u:pa/ss@host": the '@' is in what reads as the path. A query's '@' on a
	// plain host is dropped with the query below.
	// Only file:// has an empty authority with an '@' that is path text: git
	// reads "https:///u:pw@host" as userinfo and host.
	if past := strings.LastIndex(rest, "@"); (authority != "" || !strings.EqualFold(scheme, "file://")) && past > authEnd {
		if q := strings.IndexAny(rest, "?#"); q < 0 || past < q || strings.Contains(authority, ":") {
			return scheme + "***"
		}
	}
	// "%40" with no '@': git decodes the userinfo's end.
	if !strings.Contains(authority, "@") && strings.Contains(authority, "%40") {
		return scheme + "***"
	}
	userinfo, hostAndPath := "", rest
	if at := strings.LastIndex(rest[:authEnd], "@"); at >= 0 {
		userinfo, hostAndPath = rest[:at], rest[at+1:]
		if userinfo != "git" {
			userinfo = "***"
		}
		userinfo += "@"
	}
	if k := strings.IndexAny(hostAndPath, "?#"); k >= 0 {
		hostAndPath = hostAndPath[:k]
	}
	return scheme + userinfo + hostAndPath
}

// redactSCPURL redacts the scp-style form [userinfo@]host:path: everything up to
// the last '@' before the first '/', where a userinfo cannot hold a slash. Only
// the plain user "git" is kept.
func redactSCPURL(u string) string {
	head := u
	if j := strings.Index(u, "/"); j >= 0 {
		head = u[:j]
	}
	// "u:pa/ss@host:path": a password holding a '/'.
	if user, _, ok := strings.Cut(head, ":"); ok && !strings.Contains(user, "@") && strings.Contains(u[len(head):], "@") {
		return "***"
	}
	at := strings.LastIndex(head, "@")
	if at < 0 || u[:at] == "git" {
		return u
	}
	return "***@" + u[at+1:]
}

// fieldRE is one maximal run without ASCII whitespace.
var fieldRE = regexp.MustCompile(`[^ \t\n\v\f\r]+`)

// schemeRE finds where a scheme URL starts: the scheme is taken as far left as
// its characters go.
var schemeRE = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9+.\-]*://`)

const (
	// trailPunct is peeled from the end of a URL or a token before it is read
	// and re-attached after: git and vp quote, bracket and punctuate URLs.
	trailPunct = "'\"`)]>}:,.;"
	// leadPunct is peeled from the start of a token that is not a scheme URL.
	leadPunct = "'\"`([<{"
)

// RedactText redacts every remote URL found in free text (git output, an error
// message). Each whitespace-separated field is read on its own, and the
// whitespace is copied unchanged, so a URL holding raw whitespace is only
// redacted up to it.
//
// A scheme URL runs to the end of its field and goes through RedactRemoteURL.
// Text without a scheme is redacted when it reads as user:secret@host or as
// user@host:path with a user other than "git". Nothing is percent-decoded.
func RedactText(s string) string {
	if !strings.Contains(s, "@") && !strings.Contains(s, "://") {
		return s
	}
	return fieldRE.ReplaceAllStringFunc(s, redactField)
}

func redactField(f string) string {
	starts := schemeRE.FindAllStringIndex(f, -1)
	if len(starts) == 0 {
		return redactNoScheme(f)
	}
	var b strings.Builder
	cur := starts[0][0]
	b.WriteString(redactNoScheme(f[:cur]))
	for _, st := range starts[1:] {
		// A scheme after a '?' or '#' belongs to the current URL's query and is
		// dropped with it; otherwise it starts another URL.
		if strings.ContainsAny(f[cur:st[0]], "?#") {
			continue
		}
		b.WriteString(redactSchemeURL(f[cur:st[0]]))
		cur = st[0]
	}
	b.WriteString(redactSchemeURL(f[cur:]))
	return b.String()
}

func redactSchemeURL(s string) string {
	core := strings.TrimRight(s, trailPunct)
	return RedactRemoteURL(core) + s[len(core):]
}

func redactNoScheme(f string) string {
	if !strings.Contains(f, "@") {
		return f
	}
	rest := strings.TrimLeft(f, leadPunct)
	lead := f[:len(f)-len(rest)]
	c := strings.TrimRight(rest, trailPunct)
	trail := rest[len(c):]

	head, _, _ := strings.Cut(c, "/")
	at := strings.LastIndex(head, "@")
	if at < 0 || at == len(head)-1 {
		return f
	}
	colon := strings.Index(head, ":")
	if colon >= 0 {
		if userAt := strings.LastIndex(head[:colon], "@"); userAt >= 0 {
			// scp-like user@host:path.
			user := head[:userAt]
			if user == "" || user == "git" || userAt == colon-1 || colon == len(c)-1 {
				return f
			}
			return lead + "***" + c[at:] + trail
		}
		if colon < at {
			// user:secret@host, with or without a path.
			return lead + "***" + c[at:] + trail
		}
	}
	return f
}
