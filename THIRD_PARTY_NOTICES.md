# Third-party notices

CatchM's own code is under the MIT licence in [LICENSE](LICENSE). Its
dependencies keep their own licences (see `go.mod`, `web/package.json` and
`site/package.json`). This file credits work CatchM adapted directly.

## Understand-Anything

The meeting-analysis schema and its tolerant reply sanitizer
(`internal/summarize/analysis.go`, `internal/summarize/sanitize.go`), and the
"deterministic base graph + LLM enrichment" split behind the mind map, are
adapted from Understand-Anything by Yuxiang Lin:
<https://github.com/Egonex-AI/Understand-Anything> (originally
`Lum1104/Understand-Anything`).

```
MIT License

Copyright (c) 2026 Yuxiang Lin
Copyright (c) 2026 Infinite Universe, Inc.

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

## TinyASR

The desktop app's "TinyASR" transcription engine links the TinyASR library,
© its authors (<https://github.com/dkaraush/tinyasr>), built unmodified from
the commit in `scripts/build-tinyasr.sh` under the Apache License 2.0: see
[internal/tinyasr/LICENSE.tinyasr](internal/tinyasr/LICENSE.tinyasr).

Models are not part of CatchM. They are downloaded when the user asks, from
<https://huggingface.co/TelegramMessenger/TinyASR>: the TinyASR speech and
language-identification models, and Silero VAD
(<https://github.com/snakers4/silero-vad>, MIT License).
