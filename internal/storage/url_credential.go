// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"fmt"
	"strings"

	"github.com/suykerbuyk/vibe-palace/internal/gitcred"
)

// Which operator-typed remote URLs vp refuses. copy, delete and init publish
// the URL, so they refuse whatever gitcred.MayCarry flags; clone writes it only
// on this host and uses cloneURLMayCarry. A plain ssh username is not a
// credential, so a token used as the whole username is not detected.

// credentialURLReason follows the name of the refused value. It repeats no part
// of the URL: no redaction of it is certain to be complete.
const credentialURLReason = "may carry a credential (a password, http(s) userinfo or a query string), and vp records or prints it, " +
	"so it is not repeated here; use an ssh key or a credential helper, or, if an '@' is only path text, " +
	"write the URL as git@host:path (a local path as file:///...)"

// RefuseCredentialCopySource is copy's refusal of its --from.
func RefuseCredentialCopySource(from string) error {
	if gitcred.MayCarry(from) {
		return copyRefuse("--from %s", credentialURLReason)
	}
	return nil
}

// refuseCredentialInitRemote is init's credential rule for checkRemoteURL.
func refuseCredentialInitRemote(r RecordedRemote) error {
	if gitcred.MayCarry(r.URL) {
		return fmt.Errorf("%w: remote %s's URL %s", ErrInitRemoteBad, r.Name, credentialURLReason)
	}
	return nil
}

// refuseCredentialRecordedRemote is clone's credential rule for checkRemoteURL,
// over the entries of a vault's remotes.toml.
func refuseCredentialRecordedRemote(r RecordedRemote) error {
	if cloneURLMayCarry(r.URL) {
		return fmt.Errorf("%w: remote %s's URL %s", ErrCloneCredentials, r.Name, credentialURLReason)
	}
	return nil
}

// cloneURLMayCarry is gitcred.MayCarry with the query of a URL's path left out:
// clone publishes nothing and accepts a query string. A '?' followed by an '@'
// is kept, since it may be inside a password that holds a '/'.
func cloneURLMayCarry(u string) bool {
	if i := strings.Index(u, "://"); i >= 0 {
		if slash := strings.Index(u[i+3:], "/"); slash >= 0 {
			if q := strings.Index(u[i+3+slash:], "?"); q >= 0 {
				if at := i + 3 + slash + q; !strings.Contains(u[at:], "@") {
					u = u[:at]
				}
			}
		}
	}
	return gitcred.MayCarry(u)
}
