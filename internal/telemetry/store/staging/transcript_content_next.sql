CREATE TABLE IF NOT EXISTS {database}.transcript_content_next
(
    content_id String CODEC(ZSTD(3)) COMMENT 'Content hash; count distinct content_id to account for replacing merges',
    kind LowCardinality(String) CODEC(ZSTD(3)) COMMENT 'Element, request envelope, or tools array. Tools are referenced by request_contexts and are not conversation entries',
    raw String CODEC(ZSTD(6)) COMMENT 'JSON bytes for reconstruction; may contain $cpa_blob_v1 placeholders resolved via blob_ids and blob_offsets',
    text String CODEC(ZSTD(6)) COMMENT 'Searchable text. Join entries and client request_contexts for distinct (session_id, entry_id) counts',
    bytes UInt64 CODEC(ZSTD(3)) COMMENT 'Uncompressed original raw byte count before blob splicing',
    first_observed_at DateTime64(3, 'UTC') CODEC(Delta, ZSTD(3)) COMMENT 'First capture time for this content',
    session_id String DEFAULT '' CODEC(ZSTD(3)) COMMENT 'First session where this content was observed',
    blob_ids Array(String) CODEC(ZSTD(3)) COMMENT 'Ordered blob_id references spliced out of raw, parallel to blob_offsets',
    blob_offsets Array(UInt32) CODEC(ZSTD(3)) COMMENT 'Byte offsets of $cpa_blob_v1 placeholders in raw, parallel to blob_ids',
    INDEX content_id_idx content_id TYPE bloom_filter(0.001) GRANULARITY 1,
    INDEX text_idx text TYPE ngrambf_v1(3, 10000, 3, 7) GRANULARITY 1
) ENGINE = ReplacingMergeTree PARTITION BY toYYYYMM(first_observed_at) ORDER BY (kind, session_id, first_observed_at, content_id)
SETTINGS index_granularity = 8192, min_compress_block_size = 8388608, max_compress_block_size = 8388608
COMMENT 'Content-addressed elements and envelopes. For per-session counts join entries and client request_contexts, see /llms/sql.md.';
