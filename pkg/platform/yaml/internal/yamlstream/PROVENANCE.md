# Provenance: `internal/yamlstream`

## Upstream Source

- **Module:** `gopkg.in/yaml.v3`
- **Version:** `v3.0.1`
- **Repository:** https://github.com/go-yaml/yaml/tree/v3.0.1
- **License:** MIT (Go port of Kirill Simonov's `libyaml`, Copyright (c) 2006-2010 Kirill Simonov, Copyright (c) 2011-2019 Canonical Ltd) and Apache-2.0 (`NOTICE`)
- **Copied files:** `LICENSE`, `NOTICE`, `apic.go`, `parserc.go`, `readerc.go`, `scannerc.go`, `yamlh.go`, `yamlprivateh.go` (`emitterc.go` and `writerc.go` listed in upstream `LICENSE` are intentionally not vendored)

## Local Modifications for Constant-Memory Report Streaming

1. **Pull-event streaming wrapper (`stream.go`):** Exposes `Parser.NextEvent()` over libyaml's internal `yaml_parser_parse` without building a full document `yaml.Node` tree, plus `SetMaxScalarBytes`.
2. **Per-scalar byte cap (`scannerc.go`, `yamlh.go`):** `checkScalarLimit` aborts scanning with `ErrScalarTooLarge` once any single buffered scalar (including its whitespace, leading-break, and trailing-break buffers) exceeds `max_scalar_bytes`.
3. **Bounded metadata tokens and zero-allocation comment skipping (`scannerc.go`):**
   - `yaml_parser_scan_line_comment` and `yaml_parser_scan_comments` advance past comment bytes without buffering comment text into `parser.comments`.
   - `yaml_parser_scan_anchor`, `yaml_parser_scan_tag_handle`, and `yaml_parser_scan_tag_uri` enforce `maxMetaTokenBytes` (64 KiB) via `checkMetaTokenLimit` so arbitrarily large anchor/alias/tag tokens cannot exhaust memory.
4. **Lint cleanups:** Removed unused emitter/comment helpers not reachable by the streaming parser so the package passes `golangci-lint` with 0 issues across all target platforms.
5. **Streaming throughput (`yamlprivateh.go`, `readerc.go`, `scannerc.go`, `apic.go`, `stream.go`):**
   - Raised `input_raw_buffer_size` from `512` to `8192` (`input_buffer_size = 24576`, still below the `64 KiB` pool retention cap in `apic.go` / `stream.go`).
   - Added UTF-8 printable-ASCII / HT / LF / CR bulk-copy fast path in `yaml_parser_update_buffer` (`readerc.go`), falling back byte-by-byte on control characters and multi-byte UTF-8 so error messages and offsets match `libyaml` verbatim.
   - Added contiguous ASCII fast-scan loops in `yaml_parser_scan_block_scalar`, `yaml_parser_scan_flow_scalar`, and `yaml_parser_scan_plain_scalar` (`scannerc.go`), preserving `buffer_pos`, `unread`, `mark.{index,column}`, `checkScalarLimit`, and `parser.newlines = 0` parity with `read()`.
   - Added `ResetBytes` / `ReleaseInput` and `NextEventRaw` for zero-copy per-document parser pooling without retaining input byte slices or oversized buffers.
