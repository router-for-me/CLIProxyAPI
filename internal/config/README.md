# Config file lifecycle

`server.server-id` identifies a deployment and is not emitted by `Config` JSON.
An explicit value must be a nonzero hyphenated UUID; startup trims whitespace
and persists lowercase. Missing, null, and blank values produce a random UUIDv4
on the first valid load. Adding the ID alone does not migrate a legacy file. If
startup can read but not write the file, it uses a process-local ID for that
file and reuses it on subsequent loads. If the same file becomes writable, the
next load persists that ID. Set an explicit value when a read-only deployment
needs a stable ID across process restarts.

The first YAML document supplies runtime configuration. The whole YAML stream
must decode, and rewrites keep subsequent documents byte-for-byte. Optional
startup treats missing files, directories, and YAML decoding failures (including
empty/null documents and malformed credential weights) as standby, without an
ID or source hash. Runtime validation errors such as a management secret longer
than bcrypt's 72-byte limit still fail startup.

## File operations

- `ReadConfigFile(path string) ([]byte, error)` reads raw bytes under a shared lock.
- `ReadConfigFileSnapshot(path string) (*ConfigFileSnapshot, error)` also captures
  the original file identity. Use `snapshot.Bytes()` to get an editable copy and
  `snapshot.SourceHash()` for an ETag or watcher comparison.
- `WriteConfigFileCAS(path string, expected *ConfigFileSnapshot, replacement []byte) (*ConfigFileSnapshot, error)`
  compares file identity and the **complete** original bytes under an exclusive
  lock. The destination must already exist. On `ErrConfigFileChanged`, discard
  the prepared change or re-evaluate it against a fresh read; do not blindly retry
  the same replacement. The result describes the committed bytes, so there is no
  need to reopen the file to compute an ETag. Callers own general validation of the replacement.
- `CreateConfigFile(path string, data []byte) error` publishes complete bytes at
  a missing path. It returns `ErrConfigFileChanged` if another writer created it.
- `RemoveConfigFileCAS(path string, expected *ConfigFileSnapshot) error` removes
  a file only while it still matches the snapshot's identity and bytes.
- `EnsureServerIDInConfigBytesWithOptional(data []byte, optional bool) ([]byte, string, error)`
  applies startup validation and sets only the first document's ID. The strict
  `EnsureServerIDInConfigBytes` variant omits the optional argument. This is a
  pure byte transformation, not a persistence or upload operation. Preserve an
  existing configured ID in a replacement document if the workflow requires the
  deployment to retain that identity. Optional standby returns `(nil, "", nil)`.
- `PrepareConfigFileForUploadWithOptional(path string, optional bool) ([]byte, error)`
  performs startup rewrites and validates the snapshot for upload.
  Only `management.secret-key` and `remote-management.secret-key` are checked
  for plaintext in every document, including shadowed merge definitions.
  Other fields and comments may contain identical text and are uploaded as
  written. Keep sensitive values out of these locations.
  Upload exactly the returned bytes; do not re-read the file after verification.
  `(nil, nil)` is optional standby and must not be uploaded. A required rewrite
  on a read-only file is an error.

- `PrepareConfigBytesForUploadWithOptional(data []byte, optional bool) ([]byte, error)`
  performs the same preparation on remote or template bytes without writing a
  speculative change to the mirror. `VerifyConfigBytesForUpload(data []byte) error`
  validates an immutable artifact, such as a Git commit blob, without changing it.
- `ParsePreparedConfigBytes(data []byte) (*Config, error)` loads the prepared
  snapshot without reopening its backing file and records its source hash. It
  returns the standby configuration if the prepared snapshot is nil.

`ComputeSourceHash(data []byte) string` is lowercase hex SHA-256 of the exact
bytes, including any separator, trailing document, BOM, or newline. A successful
`LoadConfigOptional` records the committed snapshot's hash (the original hash if
read-only), not the hash from before a successful startup rewrite.

Management v8 validates the full YAML stream before editing the first document
with `DecodeFirstConfigDocument` and `ReplaceFirstConfigDocument`. The read view
uses `ProjectConfigServerID` to include an available ephemeral identity without
writing the file. A persisted identity, or a valid explicit identity accepted on
load, retires the ephemeral entry. Unlike startup, a v8 write uses
`EnsureManagementServerID` to replace an invalid identity before validation and
commit; other configuration errors still reject the write.

## Saving configuration

`SaveConfigPreserveComments` and every other writer edit the file's own text
instead of regenerating it from `Config`:

- The effective config parsed from the current file is compared with the
  caller's config; only the differences are written, at the locations (legacy or
  v8 spelling) the file already uses. Keys the caller did not change, unknown
  keys, comments, blank lines, comment spacing, and absent defaults stay byte for
  byte. A save that changes nothing leaves the bytes identical.
- `renderConfigDocument` (`config_splice.go`) turns the edited node tree into
  byte-range edits: a scalar rewrites its value token, an added entry is
  inserted after the last sibling, a removed entry is deleted with its own
  lines. A construct it cannot express (flow-style parent, multi-line scalar,
  kind change) re-renders only the nearest enclosing entry. Changing an anchor,
  alias, or merge key, or a splice whose result fails verification, re-encodes
  the whole document, which may reformat blank lines. Later YAML documents, BOM,
  CRLF, and UTF-16 files are preserved, also by the re-encode.
- Comment ownership is decided by position in the text, never by the parser's
  guess about which node a comment belongs to. An entry owns the comment lines
  directly above it at its own indentation (no blank line between) and every
  line inside it, including a commented-out field at any indentation. Comment
  lines below its last content line belong to nobody and stay where they are
  when the entry is deleted or moved.
- An entry that moves (a reordered list item, a key moved to another group) is
  copied as its own source text, with only its real changes applied, and
  re-indented. Its comments, blank lines and unknown keys therefore travel with
  it, and each source line is written at most once. A move that cannot be
  carried that way, or a rewrite of an entry that holds comments the rewrite
  would drop, re-encodes the document instead. After every splice the output is
  checked: every comment line of the source that was not removed with its
  owner must appear exactly once, and edits that would overlap are refused
  rather than applied.
- Migrating a legacy layout to v8 restructures most of the file, so it is
  re-encoded once. Comments and unknown keys are kept, blank lines are not.
- Provider credential lists edit entries in place (matched by `api-key`,
  `name`, ...), keeping unknown keys inside entries. A grouped `api-keys.<family>`
  block is rearranged by moving its existing group and key nodes, never by
  regenerating it: reordering keys, deleting or inserting some, and changing one
  key's `base-url`, or a setting an override cannot express (clearing an
  inherited value, changing a connection-pool block the group already sets),
  split the group, and the split-off part is a copy of the group's own fields
  named `<name>-<n>`. When every surviving key of a group moves to the same new
  `base-url`, the group itself is edited instead. Unknown keys, comments and group names survive; only blank
  lines inside a moved item are lost. A family that is not in the file yet is
  created with generated group names. If the family holds credentials the server
  does not load (duplicates, empty keys), the edit is refused instead.
- Whenever a new key is added in front of the first key of a mapping (the
  `config-version` marker of a migration), it is inserted before that key and
  not appended after the last one.
- Unknown keys are never commented out or removed. Migrating a legacy file to
  v8 (`migrateV8`, or a v8 management write to a non-v8 file) moves known paths
  and only warns, once the write succeeded, that unknown keys are ignored. A
  v8 file is never migrated again by a v0 save, and startup only appends
  `server.server-id` (and hashes a plaintext management secret). Conflicting
  legacy keys are shadowed in memory, not deleted, except while preparing an
  upload, with one exception: startup removes a plaintext
  `remote-management.secret-key` that `management.secret-key` overrides. A
  plaintext secret reached only through an alias or merge key cannot be removed
  that way; startup then leaves every secret as written. A v8 *management* write (`/v8/management/config`) additionally
  normalizes the layout of the document it edits: stray legacy spellings of
  known keys move to their canonical path, and a legacy key already shadowed
  by its v8 counterpart is dropped. Unknown keys are untouched.
- A setting may be written in several spellings (v8, historical alias, legacy).
  An edit goes to the one the loader reads, in its order of precedence, and a
  map setting is read from one spelling as a whole. Removing a setting removes
  every spelling, so an older value cannot come back. Writing
  `disable-private-remote-ips` removes its inverse `allow-private-remote-ips`.
- Inside a payload rule's `params`, `match`, `not-match` and `headers`, `false`,
  zero, empty and null are values the user set and are written as given.
- Lists of mappings are edited entry by entry. A wanted entry is paired with
  the entry the file produced before the change (equal value, then identifying
  field, then position within the stretch between two matched neighbours). If
  the file holds entries the server does not load, or lists them in another
  order, the edit is refused with an error and the file is untouched. When one
  save both edits an entry's identifying field and removes another entry, the
  edited entry cannot be told apart from the removed one and is rewritten
  without its own unknown keys; keys and comments never move to another entry.
  Entries that load identically are paired in list order, so deleting one of
  several separated copies keeps the right one; of two adjacent identical
  entries nothing says which was deleted, and the first stays.
- v8 management writes validate with `ValidateV8ConfigChange`: unknown keys the
  previous document already carried stay valid; keys the request introduces are
  rejected.
- The edited text is re-parsed before it is returned; if it does not parse or
  load, the save fails and the file is untouched. For every credential list the
  caller changed, the reloaded list must also equal the list that was saved
  (after the loader's own trimming and deduplication); otherwise the save is
  refused, so a setting can never be silently dropped.
- An optional setting (a pointer in Go) is unset while nil, so any value it
  holds is written as given, including zero, `false` and an empty block such as
  `cloak: {}` or `connection-pool: {}`.
- A hand-built `Config` (SDK embedders) is compared with what the file loads as,
  so a field left at its zero value is saved as zero, which for a setting the
  loader defaults to non-zero (for example `ws-auth`) switches it off. Start from
  `LoadConfig` and change fields. Credential lists are saved as the loader reads
  them back: trimmed, deduplicated, without entries it drops.

Known limits of comment handling:

- A JSON PUT or PATCH of a section of a legacy (non-v8) file migrates the file
  and loses the comments of that section, as it always did.
- A comment below an entry's last line (a "foot" comment) stays when the entry
  is deleted or moved; a split-off copy of a group carries no comments, the
  original group keeps them.
- A comment on a rewritten line is kept only when it is the entry's first
  line; an entry rewritten with comments on other lines is re-encoded.
- Moving a mapping key to another mapping (not a list item) re-encodes the
  document when the entry holds comments.

Existing files are updated in place through an `O_RDWR` descriptor without
replacing the inode. Writers check path identity before and after the write,
sync, and attempt to restore the original snapshot on failure. Process-local and
OS locks are cooperative; callers must use these helpers rather than truncating,
renaming, or independently reading the file mid-transaction. This matters on
AIX and Solaris in particular, where closing another descriptor for that same
inode in the process can release its `fcntl` lock. No lock protects against an
editor or another program that ignores the locking protocol.

## Remote mirrors

PostgreSQL and S3 seed missing configs conditionally. Each instance uses the
exact body (PostgreSQL) or the strong response ETag (S3) from its last successful
sync or publish to guard the next save. The S3 endpoint must return a strong
ETag on GET and successful PUT responses. If another instance has changed the
remote config, a stale save reports a conflict instead of overwriting it. Keep a
copy of the local edits, resynchronize, and reapply the edits before saving again.

Startup reloads the winner after a rejected conditional write. If another
instance already wrote the exact winning bytes to a shared mirror, startup
accepts it without rewriting. If a concurrent local edit differs from the winner,
even in a trailing YAML document, startup reports the conflict and leaves the
file untouched.

PostgreSQL keeps the config column as `TEXT`. It accepts only UTF-8 YAML without
NUL bytes and rejects incompatible bytes before publishing. Convert UTF-16 YAML
to UTF-8 before using it with the PostgreSQL store. The store does not transcode
files because the published config and its source hash identify exact bytes.

Git performs startup rewrites only after synchronizing and verifies the actual
candidate commit blob before publishing. A rejected startup candidate never
touches the working config. The runtime config's source hash identifies the
exact winning bytes, not a re-read of a potentially edited file.
