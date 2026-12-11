# Discord adapter contract

Isolation rule: imports of discordgo, disgo, godave and snowflake, including their
Gateway/REST/voice/DAVE types, belong only in Discord adapter packages. Today
`internal/bot`, `internal/botui`, `internal/discordvoice` are that migration
boundary. Queue/retry/permission mutation policy belongs to session.
No new core package may import these SDKs.

Core consumes operation values, immutable snapshots and audio delivery, not an
SDK-shaped facade. An interaction is validated as a guild member operation;
mutations carry verified voice membership; configuration carries Manage Guild.
Responses always suppress allowed mentions. User-visible acceptance is distinct
from first frame and completion.

The implemented `command.AccessSource` returns current `session.Access` values
(voice channel and Manage Guild capability). `Session.ApplyAs` serializes the
authorization check with mutations; `AddResolved` also checks the generation
captured before metadata lookup. Stop/disconnect and voice-move lookup races
have deterministic tests. The production runtime now maps Discord interactions
and Gateway voice state to these values.
`bot.MapInteraction` now maps every existing slash command and music button to
core operations. Tests feed fake SDK interactions through the mapper into a real
session to verify permission enforcement. Wrong types, missing/duplicate options,
integer overflow/NaN and malformed subcommands are rejected before SDK helpers
can panic. The production event handler uses this mapper.

Audio delivery is stereo Opus at 48 kHz in 20 ms packets. Caller owns bytes;
Send may read them only until it returns. Adapter owns pacing, RTP/encryption,
DAVE and connection state. A successful Send means transport acceptance, not
audibility. Send must honor cancellation and bounded write deadlines. Close
must unblock pending writes and join owned workers; repeated Close is safe.
Reconnect never advances the core queue; the session chooses its finite retry.

Replacement checklist:

1. Implement only consumed interaction, gateway and voice capabilities in the
   separate library; keep its general-purpose work out of this repository.
2. Map values at this boundary; do not export SDK errors or session types.
3. Run command/permission/mention and malformed-interaction contract tests.
4. Run fake delivery tests for packet ownership, pacing, stalled consumers,
   cancellation, disconnect, reconnect and shutdown.
5. Verify real Discord login, registration, DAVE handshake, audible playback,
   reconnect and graceful close in an authorized test guild.
6. Replace adapter/composition imports, remove the old SDK, rerun Docker/race
   gates. A fake delivery test does not satisfy step 5.

## Implemented v2 packet adapter

`discordvoice.Connection.Output` exposes a playback Output after a successful
voice join. It serializes writes, paces 20 ms packets, rejects empty/over-1,400-byte
packets, rejects short writes and joins a pending send during Close. Deadline
support was checked against the pinned
[disgo v0.19.6 UDP implementation](https://github.com/disgoorg/disgo/blob/v0.19.6/voice/udp_conn.go).
Network writes have a 250 ms maximum deadline (or the caller's sooner deadline).
Cancellation during pacing is immediate; cancellation during an SDK write is
bounded by that deadline. Native encryption cannot be preempted by this adapter.

The media clock keeps its 20 ms phase through ordinary scheduler lateness, with
a 10 ms minimum scheduled interval. Longer stalls reset the clock to a full
interval; overdue packets are never sent in a catch-up burst. This avoids
accumulating each timer wakeup's lateness into sustained playback drift.
The capacity workload uses this actual adapter over a discard packet writer.

Deterministic tests cover pacing, copied packet ownership, stalled writes,
short writes, deadlines, close joining and repeated close. The connection owner
must still manage speaking state and close the SDK connection after closing
Output. The production runtime now uses this interface and core-owned recovery.
Real DAVE delivery was exercised by the user-confirmed live playback runs;
voice reconnect and shutdown during active audio remain external test gates.

## Current protocol compatibility review

The consumed path was checked against Discord's
[current Voice Gateway documentation](https://docs.discord.com/developers/topics/voice-connections)
on 2026-10-26. The pinned disgo fork at `7a61d29e5989` selects Voice Gateway v8,
includes `seq_ack` in v8 heartbeats, advertises its supported DAVE version, and
handles the DAVE transition messages. Its transport selector prefers
`aead_aes256_gcm_rtpsize` and supports the required
`aead_xchacha20_poly1305_rtpsize` fallback. GoBard sends the Speaking opcode
before returning usable audio output and supplies 48 kHz stereo Opus packets.

This is a source/configuration compatibility check, not a substitute for a live
handshake. GoBard disables SDK automatic voice reconnect and creates a fresh
core-owned connection through its finite recovery policy; SDK buffered-resume is
not part of the consumed recovery path. Real reconnect, current DAVE negotiation,
and audible delivery still require the authorized live acceptance gates below.

## Runtime ownership and temporary SDK limitations

`internal/app` composes the source, engine, sessions and Discord runtime.
Interaction callbacks are synchronous admission only: 32 active handlers, a
separate configurable play cap, and a 16-entry rejection queue with two workers.
Per-guild UI observers coalesce shared-card state and failure updates. All GoBard work enters
a shutdown barrier; callbacks cannot create resources after shutdown begins.

The SDK REST rate-limit sleeps ignore context. Consumed endpoints use a
small adapter-local HTTP implementation (respond, edit, ephemeral follow-up,
channel message, command
overwrite), with 8-second requests, no redirects, 64 KiB response projection and no
hidden retry. Registration owns a three-attempt budget. SDK automatic Gateway
reconnect is disabled; GoBard owns reconnecting and retries until shutdown with
jittered exponential backoff from 1 second to a 1-minute cap, so an outage of any
length recovers once the network returns. Readiness returns only on READY or
RESUMED; a socket lost before then restarts recovery. Opening-handshake close
codes that forbid reconnecting (4004, 4010–4014) end recovery with
`recovery=declined` and leave `/ready` failing (the pinned SDK's `Disconnect`
event omits close codes from established sockets, so terminal codes are
detected on the opening handshake). Gateway sockets
close on root cancellation and writes have five-second deadlines.

All slash commands defer privately. The bot creates or edits one shared card,
then returns a compact receipt with a message link. Rejected component mutations
use ephemeral follow-ups after acknowledging the button, leaving the shared
player message intact. Queue/Player/Refresh buttons
map to read-only inspection. The session snapshot's pending transition supports
truthful UI labels without moving queue policy into the adapter. See
[the interface contract](discord-interface.md) for rendering and refresh behavior.

SDK `VoiceStateUpdate` can dereference a nil connection; the adapter uses its
synchronized `GatewayWriteStruct` capability. The SDK itself holds its socket
lock across I/O; the adapter bounds that I/O and holds no GoBard registry lock
around it. SDK `VoiceState` iterates mutable state without a read lock; GoBard
retains its own bounded channel observations instead.

The October 16 dependency pins add terminal Shutdown operations for Gateway and
voice, canceled opening/backoff, worker joins, readiness fixes and explicit native
DAVE cleanup. GoBard calls OpenContext and terminal Shutdown; it uses the fixed
SDK manager cleanup instead of the old map-snapshot workaround. Automatic SDK
reconnect remains disabled because the session owns recovery. Both WebSocket
transports retain owned cancellation and bounded write deadlines.

These focused fixes are published in separate repositories, not copied into
GoBard. Native DAVE calls remain cooperative; optional unconsumed SDK audio
helpers are outside the guarantee. Real DAVE reconnect and active shutdown still
require acceptance before strict completion can be cleared. Exact revisions,
regression evidence and the historical blocker are in
[the SDK lifecycle review](rewrite/sdk-lifecycle-review.md).
Gateway state caching is disabled in the SDK. The adapter retains only bounded
guild IDs and user-to-voice-channel observations: 1,024 guilds, 1,024 voices per
guild, 16,384 voices globally. Oversized snapshots fail authorization closed;
ordinary leaves release their slots. Guild removal has a bounded cleanup queue.
Tests cover saturation, external-payload mutation and concurrent membership moves.
