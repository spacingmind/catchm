# Plan: TinyASR, transcription inside the app

- Status: in progress
- Created: 2026-12-31
- Branch: `feat/tinyasr`

## Why

Self-host transcription needs the user to install and run a whisper.cpp
server. [TinyASR](https://github.com/dkaraush/tinyasr) (Apache-2.0 since
2026-12-29, GPL-3.0 before) is a small library with INT4 models of
~30–38 MB per language pack that runs in-process: pick it, download a
language, done. Free, private, nothing to keep running.

## Decisions

1. **Native library, not WebAssembly.** The prebuilt `tinyasr.wasm` runs
   under wazero without Rust, but only at 1.1–1.6x real time for live
   audio on an Apple M4: no margin on a slower laptop. The native build
   does 5–25x live and 120–220x for files on the same machine.
2. **Build tag `tinyasr`.** The static library is built from source
   (pinned commit) by `task tinyasr:lib` and needs Rust. Without the tag
   everything still builds; the engine then reports "not included in this
   build". Release builds always have it.
3. **Source at a pinned commit, not crates.io.** The only crates.io
   release (0.1.0) was published under GPL-3.0.
4. **Models are downloaded on demand** from Hugging Face at a pinned
   revision, checked against a SHA-256 in the source, and kept in
   `<CatchM home>/models/tinyasr`. They never sync.
5. **One language per meeting.** TinyASR needs exactly one language per
   session. "Detect automatically" uses its language identifier
   (`tinylid`) among the installed packs. Two-way meetings are refused
   with a reason; another engine handles those.
6. **An option, not the new default.** The Self-host preset stays on
   Whisper until the owner decides otherwise.

## Acceptance criteria

- [x] Settings → Transcription offers TinyASR with per-pack download
      (progress, cancel), and remove.
- [x] Live meeting: final sentences with times; no speaker labels, no
      translation of its own (the configured translator runs).
- [x] Re-transcribe and import use it for WAV files.
- [x] Start meeting says why it can't start (no model for the language,
      two-way) and offers the way out.
- [x] A build without the tag passes all tests and says so in the UI.
- [ ] macOS (done locally, minos 11.0) and Windows (needs CI)
      release builds link it.
