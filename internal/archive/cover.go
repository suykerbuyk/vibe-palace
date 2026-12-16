// Copyright (c) 2026 John Suykerbuyk and SykeTech LTD
// SPDX-License-Identifier: MIT OR Apache-2.0

package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"

	"github.com/suykerbuyk/vibe-palace/internal/vaultfs"
)

// This file is the ONE proof that an older archive of a session is redundant. It
// is imported by both the audit dimension (internal/vaultaudit, which only
// REPORTS) and the remedy (internal/archive/dedupe, which deletes), so the two
// can never disagree about what is covered.
//
// A victim (a non-newest archive of a session) is redundant only when its bytes
// are PROVEN to be held by the session's newest archive (the survivor): the same
// sha256, or a byte prefix of it. The proof hashes the bytes of both blobs. It
// never trusts a manifest's claim about a blob it has not itself hashed.
//
// BLINDNESS (the reason this does not use ListEntries). ListEntries skips an
// unreadable manifest without a signal, which would let a session drop out of
// the report with no Unknown. ScanTranscripts enumerates the directory itself
// and returns every per-file failure, so the caller can never mistake "could
// not read it" for "nothing there".

// CoverClass is the verdict on one victim.
type CoverClass string

const (
	// CoverDuplicate: the victim's source sha256 equals the survivor's.
	CoverDuplicate CoverClass = "duplicate"
	// CoverSupersededPrefix: the victim's source is a byte prefix of the
	// survivor's, proved by hashing the survivor's first source_bytes bytes.
	CoverSupersededPrefix CoverClass = "superseded-prefix"
	// CoverDistinct: a rewrite or compaction. Kept, never a candidate.
	CoverDistinct CoverClass = "distinct"
	// CoverVictimCorrupt: the victim's blob does not hash to its own manifest.
	CoverVictimCorrupt CoverClass = "victim-corrupt"
	// CoverSigned: the victim carries a .sig. Kept in v1.
	CoverSigned CoverClass = "signed"
	// CoverUnusable: a negative source_bytes, a malformed sha, or a missing blob.
	CoverUnusable CoverClass = "unusable-claim"
)

// Candidate reports whether the class is one a remedy may delete.
func (c CoverClass) Candidate() bool {
	return c == CoverDuplicate || c == CoverSupersededPrefix
}

// SessionBlock names why a whole session has no candidates.
type SessionBlock string

const (
	// BlockNone: the proof ran to the end.
	BlockNone SessionBlock = ""
	// BlockSurvivorUnverified: the survivor's blob does not hash to its own
	// manifest, or is missing. A definite defect: nothing is a candidate.
	BlockSurvivorUnverified SessionBlock = "survivor-unverified"
	// BlockUnproven: the proof could not complete (budget exhausted, an I/O
	// error, a cancelled context). Reported as UNKNOWN, never as a claim.
	BlockUnproven SessionBlock = "unproven"
)

// ErrBudgetExhausted is returned when a proof would decompress more than its
// budget allows. The caller reports the session as Unknown.
var ErrBudgetExhausted = errors.New("archive: decompress budget exhausted")

// Budget bounds the decompressed bytes a run may read. A nil *Budget is
// unlimited (the remedy has no budget: it always proves).
type Budget struct{ remaining int64 }

// NewBudget returns a budget of n decompressed bytes.
func NewBudget(n int64) *Budget { return &Budget{remaining: n} }

func (b *Budget) take(n int64) error {
	if b == nil {
		return nil
	}
	b.remaining -= n
	if b.remaining < 0 {
		return ErrBudgetExhausted
	}
	return nil
}

// proofPassHook is a test seam, nil in production: it is called once per
// decompress pass over a blob (C7 pins one pass per blob).
var proofPassHook func(path string)

// ScanFailure is one manifest the scan could not use.
type ScanFailure struct {
	Path      string // absolute path
	SessionID string // from the file NAME, "" when the name does not carry one
	Reason    string
}

// TranscriptScan is a project's transcripts directory, enumerated by name.
type TranscriptScan struct {
	Dir      string
	Entries  []*Entry
	Failures []ScanFailure
}

// ScanTranscripts enumerates dir for *.manifest.json itself (never through
// ListEntries) and reads each. A missing directory is an empty scan; any other
// ReadDir error is returned. A manifest that cannot be read, or whose recorded
// session id disagrees with a day-stem file name, is a ScanFailure attributed by
// file name, never silently dropped.
func ScanTranscripts(dir string) (*TranscriptScan, error) {
	return scanTranscripts("", dir)
}

// ScanTranscriptsChecked is ScanTranscripts that also refuses to READ a manifest
// reached through a symlink: each manifest passes vaultfs.CheckDirectPath first,
// and one that does not is a ScanFailure naming the reason, never read.
func ScanTranscriptsChecked(vaultRoot, dir string) (*TranscriptScan, error) {
	return scanTranscripts(vaultRoot, dir)
}

func scanTranscripts(vaultRoot, dir string) (*TranscriptScan, error) {
	dirents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return &TranscriptScan{Dir: dir}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read transcripts dir %s: %w", dir, err)
	}
	scan := &TranscriptScan{Dir: dir}
	for _, de := range dirents {
		name := de.Name()
		if !strings.HasSuffix(name, manifestSuffix) {
			continue
		}
		mp := filepath.Join(dir, name)
		sid := sessionIDFromManifestName(name)
		if vaultRoot != "" {
			if cerr := vaultfs.CheckDirectPath(vaultRoot, VaultRelPath(vaultRoot, mp)); cerr != nil && errors.Is(cerr, vaultfs.ErrIndirectPath) {
				scan.Failures = append(scan.Failures, ScanFailure{Path: mp, SessionID: sid, Reason: "not read: " + cerr.Error()})
				continue
			}
		}
		m, rerr := ReadManifest(mp)
		if rerr != nil {
			scan.Failures = append(scan.Failures, ScanFailure{Path: mp, SessionID: sid, Reason: rerr.Error()})
			continue
		}
		if sid != "" && m.SessionID != sid {
			scan.Failures = append(scan.Failures, ScanFailure{Path: mp, SessionID: sid,
				Reason: fmt.Sprintf("named for session %q but records session %q", sid, m.SessionID)})
			continue
		}
		scan.Entries = append(scan.Entries, &Entry{
			ManifestPath: mp,
			ArchivePath:  strings.TrimSuffix(mp, manifestSuffix) + ".jsonl.zst",
			Manifest:     m,
		})
	}
	sort.Slice(scan.Entries, func(i, j int) bool { return scan.Entries[i].ManifestPath < scan.Entries[j].ManifestPath })
	return scan, nil
}

// sessionIDFromManifestName returns the session id of an exact
// "YYYY-MM-DD-<id>.manifest.json" name, or "".
func sessionIDFromManifestName(name string) string {
	stem := strings.TrimSuffix(name, manifestSuffix)
	if len(stem) <= dayStemLen || !isDayStem(stem[:dayStemLen-1]) || stem[dayStemLen-1] != '-' {
		return ""
	}
	return stem[dayStemLen:]
}

// SessionGroup is every readable manifest of one (adapter, session) in one
// directory, oldest first. The last is the survivor, by the ResolveEntry rule:
// newest captured_at, ties broken by the later path.
type SessionGroup struct {
	Adapter   string
	SessionID string
	Entries   []*Entry
}

// Survivor is the newest entry.
func (g *SessionGroup) Survivor() *Entry { return g.Entries[len(g.Entries)-1] }

// Victims is every entry but the survivor.
func (g *SessionGroup) Victims() []*Entry { return g.Entries[:len(g.Entries)-1] }

// GroupSessions groups the scan's readable entries by (adapter, session id),
// sorted deterministically.
func GroupSessions(scan *TranscriptScan) []*SessionGroup {
	byKey := map[[2]string]*SessionGroup{}
	for _, e := range scan.Entries {
		k := [2]string{e.Manifest.Adapter, e.Manifest.SessionID}
		g := byKey[k]
		if g == nil {
			g = &SessionGroup{Adapter: k[0], SessionID: k[1]}
			byKey[k] = g
		}
		g.Entries = append(g.Entries, e)
	}
	out := make([]*SessionGroup, 0, len(byKey))
	for _, g := range byKey {
		sort.Slice(g.Entries, func(i, j int) bool {
			a, b := g.Entries[i], g.Entries[j]
			if a.Manifest.CapturedAt != b.Manifest.CapturedAt {
				return a.Manifest.CapturedAt < b.Manifest.CapturedAt
			}
			return a.ManifestPath < b.ManifestPath
		})
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Adapter != out[j].Adapter {
			return out[i].Adapter < out[j].Adapter
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out
}

// Claim is a (length, sha256) assertion about a source.
type Claim struct {
	Bytes int64
	SHA   string
}

// ClaimOf is a manifest's claim.
func ClaimOf(m *Manifest) Claim { return Claim{Bytes: m.SourceBytes, SHA: m.SourceSHA256} }

// Usable reports whether a claim can take part in the proof: a negative length
// or a malformed digest cannot (the usablePrior rule).
func (c Claim) Usable() bool { return c.Bytes >= 0 && wellFormedSHA(c.SHA) }

// VictimProof is the verdict on one victim.
type VictimProof struct {
	Entry *Entry
	Class CoverClass
	// Reason is the human reason for a non-candidate class.
	Reason string
	// BlobBytes is the victim blob's size on disk (0 when it is missing).
	BlobBytes int64
}

// SessionProof is the verdict on one session.
type SessionProof struct {
	Group    *SessionGroup
	Victims  []VictimProof
	Block    SessionBlock
	BlockWhy string
	// ExtraCovered answers the extra claims passed to ProveSession.
	ExtraCovered map[Claim]bool
}

// ProveSession proves every victim of g against its survivor.
//
// The survivor's blob is decompressed ONCE: that single pass yields its full
// sha256 and size (checked against its own manifest) and the sha256 of every
// requested prefix (each victim's source_bytes, plus the extra claims). Each
// victim blob is decompressed once to check it against its own manifest. A nil
// budget is unlimited.
func ProveSession(ctx context.Context, g *SessionGroup, extra []Claim, budget *Budget) *SessionProof {
	if ctx == nil {
		ctx = context.Background()
	}
	p := &SessionProof{Group: g, ExtraCovered: map[Claim]bool{}}
	surv := g.Survivor()
	victims := g.Victims()
	p.Victims = make([]VictimProof, len(victims))
	for i, v := range victims {
		p.Victims[i] = VictimProof{Entry: v}
	}
	if len(victims) == 0 && len(extra) == 0 {
		return p
	}

	// Survivor pass.
	sc := ClaimOf(surv.Manifest)
	if !sc.Usable() {
		p.Block, p.BlockWhy = BlockSurvivorUnverified, "survivor manifest has an unusable source claim"
		return p
	}
	var offsets []int64
	for _, v := range victims {
		if c := ClaimOf(v.Manifest); c.Usable() {
			offsets = append(offsets, c.Bytes)
		}
	}
	for _, c := range extra {
		if c.Usable() {
			offsets = append(offsets, c.Bytes)
		}
	}
	full, size, prefixes, err := hashBlobCheckpoints(ctx, surv.ArchivePath, offsets, budget)
	if err != nil {
		p.setBlock(err, "survivor")
		return p
	}
	if full != sc.SHA || size != sc.Bytes {
		p.Block = BlockSurvivorUnverified
		p.BlockWhy = fmt.Sprintf("survivor blob hashes to %s (%d bytes), its manifest claims %s (%d bytes)", full, size, sc.SHA, sc.Bytes)
		return p
	}
	covers := func(c Claim) bool {
		if !c.Usable() {
			return false
		}
		if c.SHA == sc.SHA && c.Bytes == sc.Bytes {
			return true
		}
		if c.Bytes > size {
			return false
		}
		return prefixes[c.Bytes] == c.SHA
	}
	for _, c := range extra {
		p.ExtraCovered[c] = covers(c)
	}

	for i, v := range victims {
		vp := &p.Victims[i]
		if st, serr := os.Stat(v.ArchivePath); serr == nil {
			vp.BlobBytes = st.Size()
		}
		if _, serr := os.Lstat(SignaturePath(v.ManifestPath)); serr == nil {
			vp.Class, vp.Reason = CoverSigned, "carries a signature; v1 never deletes a signed archive"
			continue
		}
		vc := ClaimOf(v.Manifest)
		if !vc.Usable() {
			vp.Class, vp.Reason = CoverUnusable, "source claim is negative or malformed"
			continue
		}
		if _, serr := os.Lstat(v.ArchivePath); errors.Is(serr, os.ErrNotExist) {
			vp.Class, vp.Reason = CoverUnusable, "blob is missing"
			continue
		}
		vfull, vsize, _, verr := hashBlobCheckpoints(ctx, v.ArchivePath, nil, budget)
		if verr != nil {
			var corrupt *blobCorruptError
			if errors.As(verr, &corrupt) {
				vp.Class, vp.Reason = CoverVictimCorrupt, verr.Error()
				continue
			}
			p.setBlock(verr, "victim "+filepath.Base(v.ManifestPath))
			return p
		}
		if vfull != vc.SHA || vsize != vc.Bytes {
			vp.Class = CoverVictimCorrupt
			vp.Reason = fmt.Sprintf("blob hashes to %s (%d bytes), its manifest claims %s (%d bytes)", vfull, vsize, vc.SHA, vc.Bytes)
			continue
		}
		switch {
		case vc.SHA == sc.SHA && vc.Bytes == sc.Bytes:
			vp.Class = CoverDuplicate
		case covers(vc):
			vp.Class = CoverSupersededPrefix
		default:
			vp.Class, vp.Reason = CoverDistinct, "not a prefix of the survivor (a rewrite or compaction)"
		}
	}
	return p
}

func (p *SessionProof) setBlock(err error, what string) {
	var corrupt *blobCorruptError
	switch {
	case errors.As(err, &corrupt):
		p.Block, p.BlockWhy = BlockSurvivorUnverified, what+" blob is unreadable as zstd: "+err.Error()
	default:
		p.Block, p.BlockWhy = BlockUnproven, what+": "+err.Error()
	}
}

// blobCorruptError marks a blob that opened and read but did not decode: bad
// bytes, as opposed to an I/O failure.
type blobCorruptError struct{ err error }

func (e *blobCorruptError) Error() string { return "blob does not decompress: " + e.err.Error() }
func (e *blobCorruptError) Unwrap() error { return e.err }

// ioTrackReader remembers a non-EOF error the FILE returned, so a decode
// failure caused by the disk is not reported as a corrupt blob.
type ioTrackReader struct {
	r   io.Reader
	err error
}

func (t *ioTrackReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && err != io.EOF {
		t.err = err
	}
	return n, err
}

// hashBlobCheckpoints decompresses the blob at path in ONE pass and returns the
// sha256 and size of the whole stream plus the sha256 of the first n bytes for
// every n in offsets (an offset beyond the stream is absent from the map).
func hashBlobCheckpoints(ctx context.Context, path string, offsets []int64, budget *Budget) (full string, size int64, prefixes map[int64]string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, nil, fmt.Errorf("open blob: %w", err)
	}
	defer f.Close()
	if proofPassHook != nil {
		proofPassHook(path)
	}
	track := &ioTrackReader{r: f}
	dec, err := zstd.NewReader(track)
	if err != nil {
		return "", 0, nil, fmt.Errorf("init zstd reader: %w", err)
	}
	defer dec.Close()

	cps := append([]int64(nil), offsets...)
	sort.Slice(cps, func(i, j int) bool { return cps[i] < cps[j] })
	uniq := cps[:0]
	for i, o := range cps {
		if i == 0 || o != cps[i-1] {
			uniq = append(uniq, o)
		}
	}
	cps = uniq
	prefixes = map[int64]string{}
	next := 0
	h := sha256.New()
	// An offset of 0 is the digest of the empty stream.
	for next < len(cps) && cps[next] == 0 {
		prefixes[0] = hex.EncodeToString(h.Sum(nil))
		next++
	}
	buf := make([]byte, 128*1024)
	var n int64
	for {
		if cerr := ctx.Err(); cerr != nil {
			return "", n, nil, cerr
		}
		read, rerr := dec.Read(buf)
		if read > 0 {
			if berr := budget.take(int64(read)); berr != nil {
				return "", n, nil, berr
			}
			chunk := buf[:read]
			for len(chunk) > 0 {
				take := int64(len(chunk))
				if next < len(cps) && cps[next]-n < take {
					take = cps[next] - n
				}
				h.Write(chunk[:take])
				n += take
				chunk = chunk[take:]
				for next < len(cps) && cps[next] == n {
					prefixes[n] = hex.EncodeToString(h.Sum(nil))
					next++
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			if track.err != nil {
				return "", n, nil, fmt.Errorf("read blob: %w", track.err)
			}
			return "", n, nil, &blobCorruptError{err: rerr}
		}
	}
	return hex.EncodeToString(h.Sum(nil)), n, prefixes, nil
}

// SurvivorStamp identifies a survivor manifest as it was planned.
type SurvivorStamp struct {
	FileSHA256 string // sha256 of the manifest file's bytes
	CapturedAt string
}

// ReadSurvivorStamp reads the survivor manifest under its per-manifest lock and
// returns its stamp. The lock is released before it returns: it is the pre-commit
// early-exit check, and is deliberately not held across the vault commit
// (ADR-003 forbids a per-path holder waiting on the root key).
func ReadSurvivorStamp(vaultRoot, manifestPath string) (SurvivorStamp, error) {
	release, err := lockManifest(vaultRoot, manifestPath, LockBlocking)
	if err != nil {
		return SurvivorStamp{}, err
	}
	defer func() { _ = release() }()
	b, err := os.ReadFile(manifestPath)
	if err != nil {
		return SurvivorStamp{}, fmt.Errorf("read survivor manifest: %w", err)
	}
	m, err := ReadManifest(manifestPath)
	if err != nil {
		return SurvivorStamp{}, err
	}
	sum := sha256.Sum256(b)
	return SurvivorStamp{FileSHA256: hex.EncodeToString(sum[:]), CapturedAt: m.CapturedAt}, nil
}

// StampOf computes a stamp from a manifest file already read: the planner's
// reference point.
func StampOf(manifestPath string) (SurvivorStamp, error) {
	b, err := os.ReadFile(manifestPath)
	if err != nil {
		return SurvivorStamp{}, err
	}
	m, err := ReadManifest(manifestPath)
	if err != nil {
		return SurvivorStamp{}, err
	}
	sum := sha256.Sum256(b)
	return SurvivorStamp{FileSHA256: hex.EncodeToString(sum[:]), CapturedAt: m.CapturedAt}, nil
}

// CoverCheck is the result of a post-commit re-prove.
type CoverCheck struct {
	Covered bool
	// Missing lists the victim claims the survivor no longer holds.
	Missing []Claim
	// Why explains a failure to re-prove (the survivor does not verify, or could
	// not be read). Empty when Covered.
	Why string
}

// ReproveCoverage re-proves, UNDER the survivor's per-manifest lock, that the
// survivor at manifestPath still verifies against its own claim and still holds
// every victim claim (equal or a byte prefix). A capture serializes on this same
// lock, so while it is held no Create can replace the survivor; anything that
// landed before is seen. It is read-only. A survivor it cannot verify or read is
// NOT covered (fail closed): the victims' bytes then live only in git history.
func ReproveCoverage(ctx context.Context, vaultRoot, manifestPath string, victims []Claim) (CoverCheck, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	release, err := lockManifest(vaultRoot, manifestPath, LockBlocking)
	if err != nil {
		return CoverCheck{}, err
	}
	defer func() { _ = release() }()

	m, err := ReadManifest(manifestPath)
	if err != nil {
		return CoverCheck{Why: "survivor manifest cannot be read: " + err.Error()}, nil
	}
	sc := ClaimOf(m)
	if !sc.Usable() {
		return CoverCheck{Why: "survivor manifest has an unusable source claim"}, nil
	}
	blob := strings.TrimSuffix(manifestPath, manifestSuffix) + ".jsonl.zst"
	var offsets []int64
	for _, c := range victims {
		if c.Usable() {
			offsets = append(offsets, c.Bytes)
		}
	}
	full, size, prefixes, err := hashBlobCheckpoints(ctx, blob, offsets, nil)
	if err != nil {
		return CoverCheck{Why: "survivor blob cannot be verified: " + err.Error()}, nil
	}
	if full != sc.SHA || size != sc.Bytes {
		return CoverCheck{Why: fmt.Sprintf("survivor blob hashes to %s (%d bytes), its manifest claims %s (%d bytes)", full, size, sc.SHA, sc.Bytes)}, nil
	}
	var missing []Claim
	for _, c := range victims {
		switch {
		case !c.Usable():
			missing = append(missing, c)
		case c.SHA == sc.SHA && c.Bytes == sc.Bytes:
		case c.Bytes <= size && prefixes[c.Bytes] == c.SHA:
		default:
			missing = append(missing, c)
		}
	}
	return CoverCheck{Covered: len(missing) == 0, Missing: missing}, nil
}

// BakClass classifies a .bak file. The detector only REPORTS these: nothing in
// vp deletes a .bak.
type BakClass string

const (
	// BakTruthful: a preserved blob whose bytes hash to its name, or a manifest
	// backup whose claim is held by the live manifest or a preserved blob.
	BakTruthful BakClass = "bak-truthful"
	// BakCovered: a manifest backup whose claim is not held by a preserved blob
	// but is equal to, or a proven prefix of, the verified survivor.
	BakCovered BakClass = "bak-covered"
	// BakVanished: a manifest backup whose claim is held by nothing.
	BakVanished BakClass = "bak-vanished"
)

// BakReport is one .bak file's classification.
type BakReport struct {
	Path    string // absolute
	Rel     string // vault-relative
	Kind    string // "manifest" or "blob"
	Class   BakClass
	Bytes   int64
	Session string
	Detail  string
}

// BakScan is the result of classifying a transcripts directory's .bak files.
type BakScan struct {
	Reports  []BakReport
	Unknowns []string
}

// ClassifyBaks classifies every *.manifest.json.*.bak and *.jsonl.zst.*.bak in
// scan.Dir. REPORT-ONLY. Every file is read only after vaultfs.CheckDirectPath
// passes; an indirect file is an Unknowns line, never read through the link.
// proofs, when non-nil, supplies a session's survivor proof (keyed
// "adapter/session") so a covered claim is not re-proved.
func ClassifyBaks(ctx context.Context, vaultRoot string, scan *TranscriptScan, budget *Budget) BakScan {
	var out BakScan
	dirents, err := os.ReadDir(scan.Dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			out.Unknowns = append(out.Unknowns, fmt.Sprintf("%s: cannot list .bak files: %v", scan.Dir, err))
		}
		return out
	}
	groups := map[string]*SessionGroup{} // session id -> group (all adapters)
	for _, g := range GroupSessions(scan) {
		groups[g.SessionID] = g
	}
	type bakFile struct {
		name, kind, session string
	}
	var baks []bakFile
	for _, de := range dirents {
		name := de.Name()
		if !strings.HasSuffix(name, ".bak") {
			continue
		}
		switch {
		case strings.Contains(name, manifestSuffix+"."):
			baks = append(baks, bakFile{name, "manifest", sessionIDFromManifestName(name[:strings.Index(name, manifestSuffix)+len(manifestSuffix)])})
		case strings.Contains(name, ".jsonl.zst."):
			stem := name[:strings.Index(name, ".jsonl.zst.")] + manifestSuffix
			baks = append(baks, bakFile{name, "blob", sessionIDFromManifestName(stem)})
		}
	}
	sort.Slice(baks, func(i, j int) bool { return baks[i].name < baks[j].name })

	rel := func(name string) string {
		r, rerr := filepath.Rel(vaultRoot, filepath.Join(scan.Dir, name))
		if rerr != nil {
			return name
		}
		return filepath.ToSlash(r)
	}

	// Pass 1: blob backups, which tell which source digests are preserved.
	preserved := map[string]map[string]bool{} // session -> decompressed sha set
	checked := map[string]bool{}              // name -> direct-path ok and read
	for _, b := range baks {
		if b.kind != "blob" {
			continue
		}
		r := rel(b.name)
		if cerr := vaultfs.CheckDirectPath(vaultRoot, r); cerr != nil {
			out.Unknowns = append(out.Unknowns, fmt.Sprintf("%s: not read (%v)", r, cerr))
			continue
		}
		path := filepath.Join(scan.Dir, b.name)
		own, size, herr := hashFileOwn(ctx, path)
		if herr != nil {
			out.Unknowns = append(out.Unknowns, fmt.Sprintf("%s: cannot read: %v", r, herr))
			continue
		}
		checked[b.name] = true
		tag := b.name[strings.LastIndex(b.name[:len(b.name)-len(".bak")], ".")+1 : len(b.name)-len(".bak")]
		rep := BakReport{Path: path, Rel: r, Kind: "blob", Bytes: size, Session: b.session}
		if tag != "" && strings.HasPrefix(own, tag) && (len(tag) == 12 || len(tag) == 64) {
			rep.Class = BakTruthful
			rep.Detail = "blob bytes hash to the name"
			// Which source does it hold? Decompress to learn (budgeted).
			if full, _, _, derr := hashBlobCheckpoints(ctx, path, nil, budget); derr == nil {
				if preserved[b.session] == nil {
					preserved[b.session] = map[string]bool{}
				}
				preserved[b.session][full] = true
			} else if errors.Is(derr, ErrBudgetExhausted) {
				out.Unknowns = append(out.Unknowns, fmt.Sprintf("%s: unproven (budget)", r))
			}
		} else {
			rep.Class = BakVanished
			rep.Detail = "blob bytes do not hash to the name"
		}
		out.Reports = append(out.Reports, rep)
	}

	// Pass 2: manifest backups.
	var claimsBySession = map[string][]Claim{}
	type pendingBak struct {
		rep   BakReport
		claim Claim
	}
	var pending []pendingBak
	for _, b := range baks {
		if b.kind != "manifest" {
			continue
		}
		r := rel(b.name)
		if cerr := vaultfs.CheckDirectPath(vaultRoot, r); cerr != nil {
			out.Unknowns = append(out.Unknowns, fmt.Sprintf("%s: not read (%v)", r, cerr))
			continue
		}
		path := filepath.Join(scan.Dir, b.name)
		m, merr := ReadManifest(path)
		if merr != nil {
			out.Unknowns = append(out.Unknowns, fmt.Sprintf("%s: cannot read: %v", r, merr))
			continue
		}
		var size int64
		if st, serr := os.Stat(path); serr == nil {
			size = st.Size()
		}
		c := ClaimOf(m)
		pending = append(pending, pendingBak{BakReport{Path: path, Rel: r, Kind: "manifest", Bytes: size, Session: b.session}, c})
		claimsBySession[b.session] = append(claimsBySession[b.session], c)
	}
	covered := map[string]map[Claim]bool{}
	for sid, claims := range claimsBySession {
		g := groups[sid]
		if g == nil {
			continue
		}
		proof := ProveSession(ctx, g, claims, budget)
		if proof.Block == BlockUnproven {
			out.Unknowns = append(out.Unknowns, fmt.Sprintf("session %s: .bak claims unproven: %s", sid, proof.BlockWhy))
			continue
		}
		if proof.Block == BlockNone {
			covered[sid] = proof.ExtraCovered
		}
	}
	for _, pb := range pending {
		rep := pb.rep
		g := groups[rep.Session]
		held := false
		if g != nil {
			for _, e := range g.Entries {
				if e.Manifest.SourceSHA256 == pb.claim.SHA {
					held = true
				}
			}
		}
		switch {
		case held || preserved[rep.Session][pb.claim.SHA]:
			rep.Class, rep.Detail = BakTruthful, "claim is held by a live manifest or a preserved blob"
		case covered[rep.Session][pb.claim]:
			rep.Class, rep.Detail = BakCovered, "claim is a proven prefix of the verified survivor"
		default:
			rep.Class, rep.Detail = BakVanished, "claim is held by nothing the detector can prove"
		}
		out.Reports = append(out.Reports, rep)
	}
	_ = checked
	sort.Slice(out.Reports, func(i, j int) bool { return out.Reports[i].Rel < out.Reports[j].Rel })
	return out
}

func hashFileOwn(ctx context.Context, path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, contextReader{ctx: ctx, r: f})
	if err != nil {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// HashArchiveBlob decompresses the blob at path once and returns the sha256 and
// size of its source bytes. A nil budget is unlimited.
func HashArchiveBlob(ctx context.Context, path string, budget *Budget) (sha string, size int64, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sha, size, _, err = hashBlobCheckpoints(ctx, path, nil, budget)
	return sha, size, err
}
