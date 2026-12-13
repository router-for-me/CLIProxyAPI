-- Storage v2: deduplicated binary blobs, typed header maps, response payload references,
-- derived upstream responses, and tighter compression for request contexts.
-- All statements are metadata-only and idempotent.
CREATE TABLE IF NOT EXISTS {database}.transcript_blobs
(
    blob_id String CODEC(ZSTD(3)) COMMENT '128-bit truncated SHA-256 hex digest of the original encoded string',
    encoding Enum8('std' = 1, 'std_raw' = 2, 'url' = 3, 'url_raw' = 4) CODEC(ZSTD(3)) COMMENT 'Original base64 alphabet and padding variant used to restore exact text',
    data String CODEC(ZSTD(3)) COMMENT 'Decoded raw bytes of the base64 payload',
    bytes UInt64 CODEC(ZSTD(3)) COMMENT 'Decoded byte count of data',
    first_observed_at DateTime64(3, 'UTC') CODEC(Delta, ZSTD(3)) COMMENT 'First capture time for this blob'
) ENGINE = ReplacingMergeTree PARTITION BY toYYYYMM(first_observed_at) ORDER BY blob_id
COMMENT 'Content-addressed decoded binary blobs spliced out of transcript_content and response bodies.';

ALTER TABLE {database}.transcript_content
    ADD COLUMN IF NOT EXISTS session_id String DEFAULT '' CODEC(ZSTD(3)) COMMENT 'First session where this content was observed',
    ADD COLUMN IF NOT EXISTS blob_ids Array(String) CODEC(ZSTD(3)) COMMENT 'Ordered blob_id references spliced out of raw, parallel to blob_offsets',
    ADD COLUMN IF NOT EXISTS blob_offsets Array(UInt32) CODEC(ZSTD(3)) COMMENT 'Byte offsets of $cpa_blob_v1 placeholders in raw, parallel to blob_ids',
    COMMENT COLUMN raw 'JSON bytes for reconstruction; may contain $cpa_blob_v1 placeholders resolved via blob_ids and blob_offsets',
    COMMENT COLUMN bytes 'Uncompressed original raw byte count before blob splicing';

ALTER TABLE {database}.requests
    ADD COLUMN IF NOT EXISTS request_header_map Map(LowCardinality(String), Array(String)) CODEC(ZSTD(6)) COMMENT 'Masked client request headers map (populated in storage_version >= 1)',
    ADD COLUMN IF NOT EXISTS response_header_map Map(LowCardinality(String), Array(String)) CODEC(ZSTD(6)) COMMENT 'Masked client response headers map (populated in storage_version >= 1)',
    ADD COLUMN IF NOT EXISTS response_body_bytes UInt64 DEFAULT length(response_body) CODEC(ZSTD(3)) COMMENT 'Uncompressed original client response body byte count before splicing',
    ADD COLUMN IF NOT EXISTS response_ref_ids Array(String) CODEC(ZSTD(3)) COMMENT 'Ordered blob or tools content IDs spliced out of response_body, parallel to response_ref_offsets',
    ADD COLUMN IF NOT EXISTS response_ref_offsets Array(UInt32) CODEC(ZSTD(3)) COMMENT 'Byte offsets of splice placeholders in response_body, parallel to response_ref_ids',
    ADD COLUMN IF NOT EXISTS storage_version UInt8 DEFAULT 0 CODEC(ZSTD(3)) COMMENT 'Row encoding version: 0 for legacy, 1 for storage v2',
    COMMENT COLUMN request_headers 'Legacy JSON object of masked client request headers; v2 rows use request_header_map when non-empty and keep null or {} sentinels here',
    COMMENT COLUMN response_headers 'Legacy JSON object of masked client response headers; v2 rows use response_header_map when non-empty and keep null or {} sentinels here';

ALTER TABLE {database}.attempts
    ADD COLUMN IF NOT EXISTS request_header_map Map(LowCardinality(String), Array(String)) CODEC(ZSTD(6)) COMMENT 'Masked upstream request headers map (populated in storage_version >= 1)',
    ADD COLUMN IF NOT EXISTS response_header_map Map(LowCardinality(String), Array(String)) CODEC(ZSTD(6)) COMMENT 'Masked upstream response headers map (populated in storage_version >= 1)',
    ADD COLUMN IF NOT EXISTS response_body_bytes UInt64 DEFAULT length(response_body) CODEC(ZSTD(3)) COMMENT 'Uncompressed original upstream response body byte count before splicing or derivation',
    ADD COLUMN IF NOT EXISTS response_ref_ids Array(String) CODEC(ZSTD(3)) COMMENT 'Ordered blob or tools content IDs spliced out of response_body, parallel to response_ref_offsets',
    ADD COLUMN IF NOT EXISTS response_ref_offsets Array(UInt32) CODEC(ZSTD(3)) COMMENT 'Byte offsets of splice placeholders in response_body, parallel to response_ref_ids',
    ADD COLUMN IF NOT EXISTS response_base Enum8('inline' = 0, 'request' = 1, 'request_without_lf' = 2) DEFAULT 'inline' CODEC(ZSTD(3)) COMMENT 'Base used to reconstruct upstream response_body: inline, request, or request_without_lf',
    ADD COLUMN IF NOT EXISTS response_base_prefix UInt32 DEFAULT 0 CODEC(ZSTD(3)) COMMENT 'Common prefix byte count copied from response_base',
    ADD COLUMN IF NOT EXISTS response_base_suffix UInt32 DEFAULT 0 CODEC(ZSTD(3)) COMMENT 'Common suffix byte count copied from response_base',
    ADD COLUMN IF NOT EXISTS storage_version UInt8 DEFAULT 0 CODEC(ZSTD(3)) COMMENT 'Row encoding version: 0 for legacy, 1 for storage v2',
    COMMENT COLUMN request_headers 'Legacy JSON object of masked upstream request headers; v2 rows use request_header_map when non-empty and keep null or {} sentinels here',
    COMMENT COLUMN response_headers 'Legacy JSON object of masked upstream response headers; v2 rows use response_header_map when non-empty and keep null or {} sentinels here';

ALTER TABLE {database}.request_contexts
    MODIFY COLUMN entry_ids CODEC(ZSTD(6)),
    MODIFY COLUMN content_ids CODEC(ZSTD(6)),
    MODIFY SETTING min_compress_block_size = 8388608, max_compress_block_size = 8388608;
