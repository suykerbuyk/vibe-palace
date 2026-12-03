// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package storage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func unregisterReq(label string, complete bool, dry bool, checkouts ...string) RegistryEditRequest {
	return RegistryEditRequest{RegistryEdit: RegistryEdit{Op: RegOpUnregister, Label: label}, DryRun: dry,
		Checkouts: checkouts, CheckoutsComplete: complete}
}

func TestUnregisterRefusesAListedCheckoutSelectingTheEntryAndWritesNothing(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "")
	co := h.checkout(t, "co", "qa", "vault_path = \""+h.quantum+"\"\nvault = \"quantum\"\n")
	local := filepath.Join(co, ".vibe-palace", "local.toml")
	before := bindRead(t, h.cfg)
	for _, dry := range []bool{true, false} {
		rep, err := ApplyRegistryEdit(unregisterReq("quantum", true, dry, co))
		if err == nil {
			t.Fatalf("dry=%v: must refuse", dry)
		}
		for _, want := range []string{local, "vp config revert-labels"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("dry=%v: %q lacks %q", dry, err, want)
			}
		}
		if !strings.Contains(rep.CheckoutScope, "complete by operator attestation") || len(rep.Checkouts) != 1 {
			t.Errorf("the scope is reported on a refusal: %+v", rep)
		}
		if bindRead(t, h.cfg) != before {
			t.Fatalf("a refusal wrote the host config")
		}
	}
}

func TestUnregisterSucceedsOnceTheListedCheckoutIsReverted(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "")
	co := h.checkout(t, "co", "qa", "vault_path = \""+h.quantum+"\"\nvault = \"quantum\"\n")
	if _, err := ApplyRegistryEdit(unregisterReq("quantum", false, false, co)); err == nil {
		t.Fatal("must refuse before the revert")
	}
	if _, err := RevertLabels(RevertLabelsRequest{Checkouts: []string{co}, CheckoutsComplete: true}); err != nil {
		t.Fatal(err)
	}
	rep, err := ApplyRegistryEdit(unregisterReq("quantum", false, false, co))
	if err != nil {
		t.Fatalf("unregister: %v", err)
	}
	if !rep.Changed || !strings.Contains(rep.CheckoutScope, "only the listed checkouts") {
		t.Errorf("%+v", rep)
	}
}

func TestUnregisterCheckoutsThatDoNotBlock(t *testing.T) {
	for _, c := range []struct{ name, local string }{
		{"another label", "vault_path = \"/x\"\nvault = \"other\"\n"},
		{"vault_path only, resolving to the entry", "vault_path = \"QUANTUM\"\n"},
		{"case differs", "vault = \"Quantum\"\n"},
		{"whitespace differs", "vault = \" quantum\"\n"},
		{"no local.toml", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLabelHost(t)
			h.write(t, "")
			local := c.local
			if c.name == "vault_path only, resolving to the entry" {
				local = "vault_path = \"" + h.quantum + "\"\n"
			}
			co := h.checkout(t, "co", "qa", local)
			rep, err := ApplyRegistryEdit(unregisterReq("quantum", false, true, co))
			if err != nil {
				t.Fatalf("must not block: %v", err)
			}
			if len(rep.Checkouts) != 1 || !strings.Contains(rep.Checkouts[0], "clear") {
				t.Errorf("%v", rep.Checkouts)
			}
		})
	}
}

func TestUnregisterAMirrorIsBlockedByAListedCheckoutNamingIt(t *testing.T) {
	h := newLabelHost(t)
	mirror := rebindVault(t, filepath.Join(h.home, "mirror-vault"), "qa")
	h.write(t, "", lentry("quantum-mirror", mirror, h.qid, "mirror"))
	co := h.checkout(t, "co", "qa", "vault_path = \""+h.quantum+"\"\nvault = \"quantum-mirror\"\n")
	if _, err := ApplyRegistryEdit(unregisterReq("quantum-mirror", true, true, co)); err == nil ||
		!strings.Contains(err.Error(), "vp config revert-labels") {
		t.Fatalf("a mirror label must block: %v", err)
	}
}

func TestUnregisterFailsClosedOnAnUnreadableListedCheckout(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "")
	noMarker := filepath.Join(h.home, "bare")
	if err := os.MkdirAll(noMarker, 0o755); err != nil {
		t.Fatal(err)
	}
	unreadable := h.checkout(t, "unreadable", "qa", "vault = \"other\"\n")
	if err := os.Remove(filepath.Join(unreadable, ".vibe-palace", "local.toml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(unreadable, ".vibe-palace", "local.toml"), 0o755); err != nil { // a directory cannot be read as a file
		t.Fatal(err)
	}
	for name, co := range map[string]string{
		"missing":    filepath.Join(h.home, "nowhere"),
		"no marker":  noMarker,
		"unreadable": unreadable,
		"malformed":  h.checkout(t, "malformed", "qa", "vault = \n[[["),
		"relative":   "relative/dir",
	} {
		t.Run(name, func(t *testing.T) {
			before := bindRead(t, h.cfg)
			rep, err := ApplyRegistryEdit(unregisterReq("quantum", true, false, co))
			if err == nil {
				t.Fatalf("must refuse")
			}
			if len(rep.Checkouts) != 1 || !strings.Contains(rep.Checkouts[0], "REFUSED") {
				t.Errorf("%v", rep.Checkouts)
			}
			if bindRead(t, h.cfg) != before {
				t.Fatalf("wrote the host config")
			}
		})
	}
}

func TestUnregisterWithoutCheckoutsReportsZeroInspected(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "")
	rep, err := ApplyRegistryEdit(unregisterReq("quantum", false, true))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rep.CheckoutScope, "zero checkouts inspected; scope incomplete") {
		t.Errorf("%q", rep.CheckoutScope)
	}
	rep, err = ApplyRegistryEdit(unregisterReq("quantum", true, true))
	if err != nil || !strings.Contains(rep.CheckoutScope, "complete by operator attestation") {
		t.Errorf("%q, %v", rep.CheckoutScope, err)
	}
}

func TestUnregisterRegistryRefusalsTakePrecedenceOverCheckoutDiagnostics(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "")
	co := h.checkout(t, "co", "qa", "vault = \"personal\"\n")
	_, err := ApplyRegistryEdit(unregisterReq("personal", true, true, co))
	if err == nil || !strings.Contains(err.Error(), "default vault") {
		t.Fatalf("the default refusal stays authoritative: %v", err)
	}
}

// MUTATION CONTRACT: check only the first listed checkout and this goes RED.
func TestUnregisterNamesTheSecondListedCheckoutWhenTheFirstIsClear(t *testing.T) {
	h := newLabelHost(t)
	h.write(t, "")
	clear := h.checkout(t, "clear", "qa", "vault = \"other\"\n")
	selecting := h.checkout(t, "selecting", "qb", "vault_path = \""+h.quantum+"\"\nvault = \"quantum\"\n")
	before := bindRead(t, h.cfg)
	rep, err := ApplyRegistryEdit(unregisterReq("quantum", true, false, clear, selecting))
	if err == nil {
		t.Fatal("the second checkout selects the entry and must refuse")
	}
	if !strings.Contains(err.Error(), filepath.Join(selecting, ".vibe-palace", "local.toml")) || strings.Contains(err.Error(), filepath.Join(clear, ".vibe-palace")) {
		t.Errorf("the refusal must name the second checkout only: %v", err)
	}
	if len(rep.Checkouts) != 2 {
		t.Errorf("both listings are reported: %v", rep.Checkouts)
	}
	if bindRead(t, h.cfg) != before {
		t.Fatal("a refusal wrote the host config")
	}
	if _, err := os.Stat(h.cfg + ".bak"); err == nil {
		t.Error("a .bak was written")
	}
}
