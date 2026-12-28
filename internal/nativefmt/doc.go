// Package nativefmt implements pure-Go format drivers for lightweight text
// formats (TXT/MD/LOG, CSV, JSON/JSONL) matching the exact protocol semantics
// and safety invariants of python/plugins/format-{text,csv,json}.
//
// Architecture compliance (AR-01, MD-06):
//   - Core domain packages (preflight, extract, export, validate, jobs, policy,
//     plan) never import nativefmt. They continue to depend only on the generic
//     plugin protocol (*host.Session) and shared kernel types.
//   - nativefmt exposes a pluggable FormatDriver interface and an in-process
//     host.Session adapter (NewSession) that speaks the exact JSON-RPC 2.0
//     format protocol (protocol/schema/v1/format.schema.json) over encrypted
//     store resources, eliminating per-stage Python cold-start overhead while
//     preserving identical schema validation, part accounting, and verification.
package nativefmt
