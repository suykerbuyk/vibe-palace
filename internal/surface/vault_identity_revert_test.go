package surface

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRevertOwnedWrite(t *testing.T) {
	written := []byte("written\n")
	prior := []byte("prior\n")

	t.Run("created is removed", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "f")
		rec := recordTarget(p)
		if err := os.WriteFile(p, written, 0o644); err != nil {
			t.Fatal(err)
		}
		revertOwnedWrite(rec, written)
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("a created file must be removed, err=%v", err)
		}
	})
	t.Run("replaced is restored", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "f")
		if err := os.WriteFile(p, prior, 0o640); err != nil {
			t.Fatal(err)
		}
		rec := recordTarget(p)
		tmp := p + ".new"
		if err := os.WriteFile(tmp, written, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, p); err != nil {
			t.Fatal(err)
		}
		revertOwnedWrite(rec, written)
		got, _ := os.ReadFile(p)
		st, _ := os.Stat(p)
		if string(got) != string(prior) || st.Mode().Perm() != 0o640 {
			t.Fatalf("got %q mode %v", got, st.Mode().Perm())
		}
	})
	t.Run("no-op write is left alone", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "f")
		if err := os.WriteFile(p, written, 0o644); err != nil {
			t.Fatal(err)
		}
		rec := recordTarget(p)
		note := revertOwnedWrite(rec, written)
		if got, _ := os.ReadFile(p); string(got) != string(written) {
			t.Fatalf("a file this run did not change was altered: %q (%s)", got, note)
		}
	})
	t.Run("foreign content is left alone", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "f")
		rec := recordTarget(p)
		if err := os.WriteFile(p, []byte("someone else\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		revertOwnedWrite(rec, written)
		if got, _ := os.ReadFile(p); string(got) != "someone else\n" {
			t.Fatalf("foreign content was touched: %q", got)
		}
	})
	t.Run("resolved path changed is left alone", func(t *testing.T) {
		base := t.TempDir()
		a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
		for _, d := range []string{a, b} {
			if err := os.Mkdir(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		link := filepath.Join(base, "link")
		if err := os.Symlink(a, link); err != nil {
			t.Fatal(err)
		}
		rec := recordTarget(filepath.Join(link, "f"))
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(b, link); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(b, "f"), written, 0o644); err != nil {
			t.Fatal(err)
		}
		note := revertOwnedWrite(rec, written)
		if _, err := os.Stat(filepath.Join(b, "f")); err != nil || !strings.Contains(note, "no longer resolves") {
			t.Fatalf("file at a re-pointed path must be untouched: err=%v note=%s", err, note)
		}
	})
}
