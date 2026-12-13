CREATE TABLE IF NOT EXISTS {database}.transcript_entries_next
(
    entry_id String CODEC(ZSTD(3)) COMMENT 'v2 occurrence ID: unique provider calls/results anchor to actor, protocol, role, kind and sorted call IDs, other content hashes its parent and semantics. Shared across sessions with identical history: count per-session membership through client request_contexts',
    parent_entry_id String CODEC(ZSTD(3)) COMMENT 'Previous nonempty entry or v2 protocol root at first observation. Call anchors do not depend on this parent',
    depth UInt32 CODEC(ZSTD(3)) COMMENT 'Zero-based semantic position at first observation; empty elements do not advance it',
    actor_key_id String CODEC(ZSTD(3)) COMMENT 'Pseudonymous client key identifier',
    session_id String CODEC(ZSTD(3)) COMMENT 'Session where this occurrence was first observed',
    format LowCardinality(String) CODEC(ZSTD(3)) COMMENT 'Transcript protocol',
    role LowCardinality(String) CODEC(ZSTD(3)) COMMENT 'Conversation role',
    item_type LowCardinality(String) CODEC(ZSTD(3)) COMMENT 'Protocol item type',
    block_types Array(String) CODEC(ZSTD(3)) COMMENT 'Content block types',
    tool_call_ids Array(String) CODEC(ZSTD(3)) COMMENT 'Tool call identifiers; use has for lookup',
    tool_names Array(String) CODEC(ZSTD(3)) COMMENT 'Tool names',
    content_id String CODEC(ZSTD(3)) COMMENT 'Join transcript_content for exact raw element and searchable text',
    semantic_id String CODEC(ZSTD(3)) COMMENT 'Canonical semantic content hash; call anchors keep identity even if earlier content drifts',
    origin LowCardinality(String) CODEC(ZSTD(3)) COMMENT 'Whether first observed in request or response',
    first_observed_at DateTime64(3, 'UTC') CODEC(Delta, ZSTD(3)) COMMENT 'First capture time, even for pre-existing history',
    occurred_at Nullable(DateTime64(3, 'UTC')) CODEC(Delta, ZSTD(3)) COMMENT 'NULL means pre-existing history first seen later; use non-NULL times for occurrence counts',
    first_request_id String CODEC(ZSTD(3)) COMMENT 'Request in which this occurrence was first seen',
    first_attempt_index UInt32 CODEC(ZSTD(3)) COMMENT 'Zero for client view or one-based upstream attempt',
    INDEX entry_id_idx entry_id TYPE bloom_filter(0.001) GRANULARITY 1,
    INDEX content_idx content_id TYPE bloom_filter GRANULARITY 1,
    INDEX tool_idx tool_call_ids TYPE bloom_filter GRANULARITY 1
) ENGINE = ReplacingMergeTree PARTITION BY toYYYYMM(first_observed_at) ORDER BY (session_id, first_observed_at, entry_id)
SETTINGS index_granularity = 8192
COMMENT 'Entries can be shared across sessions. Join client request_contexts and count distinct (session_id, entry_id). Monthly first-membership recipe: /llms/sql.md.';
