# Host vault registry, R3: registry writers (release notes draft)

Applies to the release that ships task `vault-register-and-explicit-registry-writes`. The release number is fixed when
the epic `host-vault-registry` is sequenced.

- **New commands**: `vp vault register`, `vp vault unregister`, `vp vault default`. They write the host config's
  `[vaults.<label>]` registry; they write no vault file.
- **Implicit registration**: `vp config bind`, `vp vault clone --bind`, `vp vault migrate-to` and `vp init --vault-path`
  register the vault they use in the same write as their binding when that is unambiguous, and refuse on a shared id,
  a mirror or an identity mismatch.
- **Host config schema 1.3** (additive). The first registry write bumps `[meta].version_minor` to 3. Older vp ignores
  the `[vaults]` table and reads `vault_path`, which is always kept equal to the default entry. Rollback is deleting
  the `[vaults.*]` tables.
- **No surface bump.** R3 writes no vault: `MCPSurfaceVersion` and `RequiredDataFormat` are unchanged.
- **Known limit**: the config write is compare-then-replace, not atomic; see `doc/VAULT-LIFECYCLE.md`.
- **Open-time verification**: a registered vault whose `vault.toml` id differs from the cached id (a swapped mount), a
  registered mirror, an invalid registry, or a `vault_path` that is not the default entry is refused on every resolution
  tier (`ErrVaultBindingRejected`). `vp vault list` and `vp check` keep working on such a host and report the cause.
- **Host surfaces**: `installUserSkills` (Codex), the Claude and Grok surface installs and the hook's fallback open use the
  verifying reader, so a refused default vault populates nothing.
- **Not in this release**: `--adopt-id` (task `vault-register-adopt-id`). A vault that lost its id is refused at open; restore
  `vault.toml` from git history. (`vp vault register <path> --adopt-id` shipped afterwards: see `doc/VAULT-LIFECYCLE.md`.)
