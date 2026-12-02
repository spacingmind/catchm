# refs/

Read-only clones of other projects, for pattern lookup. Gitignored (except
this file): never edit, build or commit anything else here, and don't run code from these clones.

| Directory | Look here for |
|---|---|
| `my-translator` | Audio capture per platform, PCM batching, pluggable translation engines. |
| `minutes` | MCP tool surface, frontmatter schema, cursor-based JSONL live reads. |
| `meetily` | Local STT pipeline, chunking, diarization. |
| `modelcontextprotocol-go-sdk` | External MCP server. |
| `natively` | Overlay window (always-on-top, click-through, non-activating panel), native system-audio capture, meeting auto-detection, speaker naming, local STT and RAG. |

## Licences

- `natively` is under the Natively Personal Use Source License v1.0:
  source-available, **no commercial use and no derivative works** outside
  that licence. Read it to learn the technique, then write our own
  implementation. Don't copy code, prompts or assets into CatchM.
- Check each other clone's licence before borrowing anything from it.

## Adding a clone

Clone into a new directory here (`git clone --depth 1 <url> <name>`), add a
row above, and note its licence.
