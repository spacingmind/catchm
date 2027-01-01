# Plan: sync two computers with a pairing code

- Status: completed (2027-01-02, v0.9.0)
- Created: 2026-12-31
- Replaces: CatchM Cloud accounts and cloud sync
  (`docs/cloud-sync-architecture.md`,
  `docs/plans/completed/cloud-auth-hardening.md`)

## Why

Accounts bring passwords, recovery codes, 2FA, emails and stored blobs,
for one job: having the same meetings on two computers. The owner decided
(2026-12-31): no account, everything syncs, a code pairs the two
computers at that moment, and **the server never keeps anything**.

## How it works

1. On computer A, open Settings → Sync and choose "Show a code". It shows
   8 characters (`7K3F-9XQM`), good once, for 10 minutes.
2. On computer B, type the code. Both must be open.
3. Everything the other lacks is copied, both ways, recordings included
   (A can leave recordings out).

## Decisions

1. **Relay only.** `catchm-api` gets one WebSocket route,
   `/pair/{room}?role=host|guest`, backed by a Durable Object that passes
   messages between exactly two sockets. It writes nothing to storage and
   only sees ciphertext, sizes and timing.
2. **Short code with a PAKE.** The first 4 characters name the room (the
   server sees them); the last 4 are the secret and never leave the two
   computers. CPace (`filippo.io/cpace`) turns the secret into a strong
   key, so neither the server nor a listener can test guesses offline:
   one guess per code, 1 in about a million. A failed guess ends the code.
3. **Channel.** HKDF gives one key per direction; ChaCha20-Poly1305 with a
   counter nonce, so messages can't be replayed, dropped or reordered.
4. **Whole library.** Meeting files (`meeting.md`, both transcripts),
   `analysis.json` and `audio.*`. Settings and API keys never sync. A
   meeting being recorded, transcribed or summarized on either side is
   skipped until the next sync.
5. **Merging.** Each computer remembers, per peer, the checksums both sides
   had after the last sync, and sends them with its list.
   - A side is ahead when the version it started from is exactly what the
     other side has now: that side wins. Its own history alone isn't
     trusted, because a copied or restored CatchM folder brings along a
     history that isn't its own.
   - Neither is ahead: the newer edit wins; the other version is kept as
     `conflict-*` files in the meeting's folder.
   - `analysis.json` merges by itself, since finding flows changes only
     that. When the meeting itself conflicts, it follows the winner.
   - Deleted on one side since the last sync: neither deleted on the other
     nor brought back, unless the other side changed it. The list names
     deleted meetings with the version that was deleted.
   - Edits and deletions made while a sync runs count: the store's lock
     keeps them apart from incoming versions.
6. **Flow control.** At most 4 MiB unacknowledged, so the relay never
   buffers more than that per direction.
7. **Old versions keep working.** The account endpoints and their data stay
   on the server for installed versions. Nothing is deleted.

## Acceptance criteria

- [x] Two installs with different libraries end up with the same meetings
      and recordings after one code.
- [x] A second run with no changes transfers nothing.
- [x] Edits on one side carry over; edits on both keep both versions.
- [x] A wrong code fails on both sides and the code can't be reused.
- [x] Cancelling or losing the connection leaves no half-written meeting;
      running again continues with what's missing.
- [x] A sync that runs into the start or end of a recording, an edit or a
      deletion loses nothing and copies nothing half-written.
- [x] The relay stores nothing and refuses a third computer.
- [x] No account UI, API, code or text left in the app, README or site.
- [x] UI in English and Vietnamese, checked in a browser.

## Validation (2027-01-02)

- The Windows installer's app and a Mac, over the Internet through the live
  relay: three syncs, each side hosting, with edits on both. All 24 files
  were identical afterwards and the third sync moved nothing.
- An independent review found seven faults (lost or half-copied data around
  recordings, edits and deletions, a copied home folder, a cross-site
  request, a malformed item). All are fixed, each with a test that fails
  without its fix.
- Random edits, deletions and syncs on three simulated computers: 400 runs
  of 200 steps, nothing lost.
- Not checked: a sync while a real microphone is recording.
