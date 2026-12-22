// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package gitcred

import (
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/suykerbuyk/vibe-palace/internal/giterr"
)

// Every secret is a fake holding "FAKE" or "MARK"; hosts are .invalid.

func TestMayCarry(t *testing.T) {
	for url, want := range map[string]bool{
		// Clean.
		"john@h.invalid:repo":          false,
		"git@h.invalid:repo@v2":        false,
		"u@h.invalid:repo@host:x":      false,
		"git@[::1]:repo":               true, // '[' in the user part: over-flag
		"[::1]:repo":                   false,
		"ssh://john@h.invalid/r":       false,
		"ssh://git@h.invalid:22/r":     false,
		"/srv/git/a?b":                 false,
		"/srv/git/a@b":                 false,
		"file:///srv/a@b/r.git":        false,
		"https://h.invalid/r":          false,
		"https://h.invalid/r#fragment": false,
		"":                             false,
		// Passwords.
		"u:FAKE@h.invalid:repo":                  true,
		"u:FA KE@h.invalid:repo":                 true,
		"u:FA/KE@h.invalid:r":                    true,
		"ssh://u:FAKE@h.invalid/r":               true,
		"ssh://u@x:FAKE@h.invalid/r":             true,
		"ssh://u%zz:FAKE@h.invalid/r":            true,
		"ssh://u%3AFAKE@h.invalid/r":             true,
		"ssh://u:FAKE%40h.invalid/x":             true, // no literal '@'
		"ssh://u:FAKE%40h.invalid/x%zz":          true, // a bad escape elsewhere
		"ssh://u:FA/KE@h.invalid/r":              true,
		"ssh://u:FA KE@h.invalid/r":              true,
		"ssh://us er@h.invalid/r":                true,
		"helper::ssh://u:FAKE@h.invalid/r":       true,
		"helper::https://h.invalid/r?token=FAKE": true,
		// git percent-decodes a helper's inner URL too.
		"helper::ssh://u%3AFAKE@h.invalid/r": true,
		// http(s) userinfo.
		"https://FAKE@h.invalid/r": true,
		"HTTP://git@h.invalid/r":   true,
		// Query strings.
		"https://h.invalid/r?token=FAKE":          true,
		"ssh://john@h.invalid/r?x=FAKE":           true,
		"file:///srv/r.git?token=FAKE":            true,
		"ssh://john@host.invalid?token=FAKE@tail": true,
		"https://h.invalid?t=FAKE@x/y":            true,
		"https://h.invalid/r#a?t=FAKE":            true,
		"9p://h.invalid/r?t=FAKE":                 true,
		"a::b::https://h.invalid/r?t=FAKE":        true,
		// A ':' past the first '/' is part of a path.
		"/srv/a:b@c/r": false,
		// Accepted over-flags.
		"https://h.invalid/a@b": true,
		"host.invalid:dir@x":    true,
	} {
		if got := MayCarry(url); got != want {
			t.Errorf("MayCarry(%q) = %v, want %v", url, got, want)
		}
	}
}

func TestDisplay(t *testing.T) {
	for in, want := range map[string]string{
		"a@b":                          "a@b",
		"origin":                       "origin",
		"git@h.invalid:r":              "git@h.invalid:r",
		"https://u:FAKE@h.invalid/r":   "https://***@h.invalid/r",
		"https://h.invalid/r?t=FAKE":   "https://h.invalid/r",
		"ssh://u:FAKE%40h.invalid/x":   "ssh://***",
		"https://git@h.invalid/r":      "https://***",
		"https://h.invalid/r%3Ft=FAKE": "https://***",
		"u:FA/KE@h.invalid:r":          "***",
		"https://u:FA/KE@h.invalid/r":  "https://***",
		"u%3AFAKE%40h.invalid:r":       "***",
	} {
		if got := Display(in); got != want {
			t.Errorf("Display(%q) = %q, want %q", in, got, want)
		}
	}
}

// A URL with a password, a query value or http(s) userinfo is always flagged,
// and its display form never holds the secret. The generator follows the one
// the review fuzzed with; the forms named as residuals are not generated.
func TestMayCarryProperty(t *testing.T) {
	var (
		schemes = []string{"https", "http", "ssh", "git", "file", "HTTPS", "Ssh", "git+ssh", "ftp"}
		users   = []string{"u", "git", "", "john", "u%40corp", "a.b", "<x>"}
		hosts   = []string{"h.invalid", "127.0.0.1", "[::1]", "_h", "xn--h"}
		ports   = []string{"", ":1", ":22"}
		paths   = []string{"", "/", "/r.git", "/a@b/r", "/a:b", "/~u/r", "/r%3Fx", "/a//b"}
		frags   = []string{"", "#f", "#a@b", "#a?b"}
		spec    = []string{"@", ":", "?", "#", "%40", "%3A", "%2F", "%3F", "'", "\"", "<", ">", ",", ";", "]", "[", "(", ")", "=", "&", "*", "\\", "+", ".", "`", "{", "}", "é", "/", " "}
	)
	seed := int64(1797955642583165089)
	r := rand.New(rand.NewSource(seed))
	pick := func(a []string) string { return a[r.Intn(len(a))] }
	secret := func() string {
		s := "MARK"
		for i, n := 0, r.Intn(4); i < n; i++ {
			s += pick(spec)
			if r.Intn(2) == 0 {
				s += "MARK"
			}
		}
		if r.Intn(4) == 0 {
			s = pick(spec) + s
		}
		return s
	}
	failures := 0
	for n, end := 0, time.Now().Add(2*time.Second); n < 200000 && time.Now().Before(end) && failures < 10; n++ {
		var u string
		if r.Intn(3) == 0 { // scp user:secret@host:path, or bare user:secret@host
			u = pick(users) + ":" + secret() + "@" + pick(hosts)
			if r.Intn(3) > 0 {
				u += ":" + pick([]string{"", "a/", "a@b/", "a://", "a?b/"}) + "r"
			}
		} else {
			scheme, user := pick(schemes), pick(users)
			ui, q := "", ""
			kind := r.Intn(3) // 0 password, 1 query, 2 both
			if kind != 1 {
				ui = user + ":" + secret() + "@"
			} else if user != "" {
				ui = user + "@"
			}
			if kind != 0 {
				q = "?" + pick([]string{"t", "next=https://x.invalid&t", "a@b"}) + "=" + secret()
			}
			u = scheme + "://" + ui + pick(hosts) + pick(ports) + pick(paths) + q + pick(frags)
		}
		if !MayCarry(u) {
			t.Errorf("seed %d: MayCarry(%q) = false", seed, u)
			failures++
			continue
		}
		if d := Display(u); strings.Contains(d, "MARK") {
			t.Errorf("seed %d: Display(%q) = %q", seed, u, d)
			failures++
		}
	}
}

// The notice is printed, and later redaction passes must leave it alone.
func TestNoticeSurvivesRedaction(t *testing.T) {
	for _, v := range []Verdict{
		{notice: carriesNotice(`remote "origin"`, "https://***", "push", "/tmp/v")},
		{notice: lookupNotice("timed out", "fetch", "")},
	} {
		if got := giterr.RedactText(v.notice); got != v.notice || strings.Contains(v.notice, "\n") {
			t.Errorf("RedactText changed the notice:\n%s\n%s", v.notice, got)
		}
		if got := giterr.DetailLine(v.notice); got != v.notice {
			t.Errorf("DetailLine() = %q", got)
		}
	}
}
