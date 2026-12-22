// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import "unicode"

// firstSentence returns the first sentence of a command description, including
// its closing period (or all of s when it has no sentence end). A period ends
// the sentence only when whitespace or the end of the text follows it, so a
// period INSIDE a name (CLAUDE.md, ~/.config, v1.2) does not cut the summary
// short. The abbreviations "e.g." and "i.e." never end a sentence.
func firstSentence(s string) string {
	rs := []rune(s)
	for i, r := range rs {
		if r != '.' {
			continue
		}
		if i+1 < len(rs) && !unicode.IsSpace(rs[i+1]) {
			continue
		}
		if endsWithAbbrev(rs[:i]) {
			continue
		}
		return string(rs[:i+1])
	}
	return s
}

// endsWithAbbrev reports whether the text before a period ends in e.g or i.e.
func endsWithAbbrev(before []rune) bool {
	for _, ab := range []string{"e.g", "i.e"} {
		n := len([]rune(ab))
		if len(before) >= n && string(before[len(before)-n:]) == ab &&
			(len(before) == n || !unicode.IsLetter(before[len(before)-n-1])) {
			return true
		}
	}
	return false
}
