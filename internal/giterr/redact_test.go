// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package giterr

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
)

func TestRedactText(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"query and userinfo, comma kept", `https://u:FAKE@host.invalid/r?token=FAKE,`, `https://***@host.invalid/r,`},
		{"double quotes kept", `"https://u:FAKE@host.invalid/r?token=FAKE,"`, `"https://***@host.invalid/r,"`},
		{"git quoting", `'https://h.invalid/r?token=FAKE/': failed`, `'https://h.invalid/r': failed`},
		{"inner quote does not end a URL", `<https://h.invalid/r?t=a'FAKE>`, `<https://h.invalid/r>`},
		{"scheme inside a query", `https://h.invalid/r?next=https://x.invalid&token=FAKE`, `https://h.invalid/r`},
		{"two URLs in one field", `https://a.invalid/r,https://u:FAKE@b.invalid/r`, `https://a.invalid/r,https://***@b.invalid/r`},
		{"fragment", `https://h.invalid/r#FAKE`, `https://h.invalid/r`},
		{"token as http user", `https://FAKE@h.invalid/r`, `https://***@h.invalid/r`},
		{"percent-encoded userinfo", `https://u%3AFAKE%40x@h.invalid/r%3Fa`, `https://***@h.invalid/r%3Fa`},
		{"plain git user kept", `ssh://git@h.invalid/r`, `ssh://git@h.invalid/r`},
		{"ssh stderr", `user:FAKE@h.invalid git-upload-pack`, `***@h.invalid git-upload-pack`},
		{"at in password", `user:p@FAKE@h.invalid:repo`, `***@h.invalid:repo`},
		{"underscore host", `user:FAKE@_buildhost:repo`, `***@_buildhost:repo`},
		{"scp user with path", `john@h.invalid:repo`, `***@h.invalid:repo`},
		{"accepted false positive", `a:b@example.invalid`, `***@example.invalid`},
		{"quoted no-scheme", `'user:FAKE@h.invalid':`, `'***@h.invalid':`},
		{"several lines", "fatal: 'https://u:FAKE@h.invalid/a'\n\tTo ssh://x:FAKE@h.invalid/b  \n", "fatal: 'https://***@h.invalid/a'\n\tTo ssh://***@h.invalid/b  \n"},
		{"at in query, no path", `ssh://john@host.invalid?token=FAKE@tail`, `ssh://***`},
		{"at in query before a path", `https://h.invalid?t=FAKE@x/y`, `https://***`},
		{"raw ? in password", `https://u:p?w@host.invalid/r`, `https://***`},
		{"raw # in password", `https://u:p#w@host.invalid/r`, `https://***`},
		{"slash then at in query", `https://h.invalid?t=FAKE/x@y`, `https://h.invalid`},
		{"ambiguous, punctuation kept", `'ssh://john@host.invalid?token=FAKE@tail':`, `'ssh://***':`},
		{"at in query after a path", `https://h.invalid/r?t=FAKE@tail`, `https://h.invalid/r`},
		{"query after fragment", `https://h.invalid/r#a?t=FAKE`, `https://h.invalid/r`},
		{"already redacted by git", `https://<redacted>@h.invalid/r?t=FAKE`, `https://***@h.invalid/r`},

		{"email", `Alice <alice@example.invalid>`, `Alice <alice@example.invalid>`},
		{"git scp", `git@host.invalid:repo`, `git@host.invalid:repo`},
		{"git scp with at in path", `git@host.invalid:repo@v2`, `git@host.invalid:repo@v2`},
		{"ssh denial", `john@h.invalid: Permission denied`, `john@h.invalid: Permission denied`},
		{"symref", "ref: refs/heads/a@b\tHEAD", "ref: refs/heads/a@b\tHEAD"},
		{"ref line", "0123abc\trefs/heads/a@b", "0123abc\trefs/heads/a@b"},
		// scp branch masks to the last '@' of the head.
		{"decoded user holding @", `user@corp:FAKE@h.invalid`, `***@h.invalid`},
		{"user@host path with @", `john@h.invalid:repo@v2`, `***@v2`},
		{"git read from the whole user", `git@x@h.invalid:r`, `***@h.invalid:r`},
		// A scheme after '#' belongs to the fragment.
		{"scheme inside a fragment", `https://h.invalid/r#n=https://x.invalid/FAKE`, `https://h.invalid/r`},
		{"query mark before the first URL", `?,https://a.invalid/r,https://u:FAKE@b.invalid/r`, `?,https://a.invalid/r,https://***@b.invalid/r`},
		{"digit-first scheme", `9p://h.invalid/r?t=FAKE`, `9p://h.invalid/r`},
		{"digit-only scheme", `9://h.invalid/r?t=FAKE`, `9://h.invalid/r`},
		{"nested helpers", `a::b::https://h.invalid/r?t=FAKE`, `a::b::https://h.invalid/r`},
		{"secret before the first URL", `u:FAKE@h.invalid:r,https://x.invalid/r`, `***@h.invalid:r,https://x.invalid/r`},
		{"plain path", `/srv/git/a@b/repo`, `/srv/git/a@b/repo`},
		{"reflog syntax", `HEAD@{1}: HEAD@{upstream}`, `HEAD@{1}: HEAD@{upstream}`},
		{"empty", ``, ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactText(tc.in)
			if got != tc.want {
				t.Errorf("RedactText(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if again := RedactText(got); again != got {
				t.Errorf("not idempotent: %q then %q", got, again)
			}
		})
	}
}

func TestRedactRemoteURLWithAtInQuery(t *testing.T) {
	for in, want := range map[string]string{
		"ssh://john@host.invalid?token=FAKE@tail": "ssh://***",
		"https://h.invalid?t=FAKE@x/y":            "https://***",
		"https://u:p?w@host.invalid/r":            "https://***",
		"https://u:p#w@host.invalid/r":            "https://***",
		"https://h.invalid?t=FAKE/x@y":            "https://h.invalid",
		"https://h.invalid/r?t=FAKE@tail":         "https://h.invalid/r",
		"https://h.invalid/r#a?t=FAKE":            "https://h.invalid/r",
	} {
		got := RedactRemoteURL(in)
		if got != want {
			t.Errorf("RedactRemoteURL(%q) = %q, want %q", in, got, want)
		}
		if again := RedactRemoteURL(got); again != got {
			t.Errorf("not idempotent: %q then %q", got, again)
		}
	}
}

// Forms whose '@' is not where the authority ends are masked whole.
func TestRedactRemoteURLForms(t *testing.T) {
	for in, want := range map[string]string{
		"u:FAKE@h.invalid:r/a://b":           "***@h.invalid:r/a://b",
		"https://u:FA/KE@h.invalid/r":        "https://***",
		"https://u:FA?K/E@host.invalid":      "https://***",
		"u:FA/KE@h.invalid:r":                "***",
		"u:p@x/FAKE@h.invalid:r":             "***",
		"ssh://u:FAKE%40h.invalid/x":         "ssh://***",
		"https://h.invalid:8443/r?e=a@b":     "https://***",
		"https://h.invalid/r?t=FAKE@tail":    "https://h.invalid/r",
		"file:///srv/a%40b":                  "file:///srv/a%40b",
		"helper::https://u:FAKE@h.invalid/r": "helper::https://***@h.invalid/r",
		"/srv/git/a@b/repo":                  "/srv/git/a@b/repo",
		// Only file:// may have an empty authority and an '@' in its path.
		"https:///u:FAKE@h.invalid/r":      "https://***",
		"http:///FAKE@h.invalid/r":         "http://***",
		"file:///srv/a@b/r.git":            "file:///srv/a@b/r.git",
		"https://TO/FAKE@h.invalid/r?x=1":  "https://***",
		"u:FAKE@h.invalid:r/a://b@c":       "***",
		"git@h.invalid:team/a@b":           "git@h.invalid:team/a@b",
		"9p://h.invalid/r?t=FAKE":          "9p://h.invalid/r",
		"a::b::https://h.invalid/r?t=FAKE": "a::b::https://h.invalid/r",
		"git@h.invalid:org/repo":           "git@h.invalid:org/repo",
	} {
		got := RedactRemoteURL(in)
		if got != want {
			t.Errorf("RedactRemoteURL(%q) = %q, want %q", in, got, want)
		}
		if again := RedactRemoteURL(got); again != got {
			t.Errorf("not idempotent: %q then %q", got, again)
		}
	}
}

func TestDetailLineRedactsTheSelectedLine(t *testing.T) {
	in := "note https://u:FAKE@h.invalid/x\nfatal: unable to access 'https://h.invalid/r?token=FAKE/': no\n"
	want := "fatal: unable to access 'https://h.invalid/r': no"
	if got := DetailLine(in); got != want {
		t.Errorf("DetailLine() = %q, want %q", got, want)
	}
}

func TestWrapRedactsCapturedStderr(t *testing.T) {
	cmd := exec.Command("sh", "-c", `echo "fatal: unable to access 'https://h.invalid/r?token=FAKE/'" >&2; exit 128`)
	_, err := cmd.Output()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("fixture: %v", err)
	}
	msg := Wrap(err).Error()
	if strings.Contains(msg, "FAKE") || !strings.Contains(msg, "h.invalid/r") {
		t.Errorf("Wrap() = %q", msg)
	}
}
